package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cbroglie/mustache"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// The fit check builds (or reuses) the environment of every locked agent a
// binding or profile change would serve, so an admin learns at configuration
// time that a resolver package conflicts with an app's lock. It runs within
// the request and is bounded: only the organization's installed app versions
// the change affects, a few builds at a time, and fitCheckTimeout in all, so
// the answer comes within common HTTP timeouts. When time runs out the
// request is answered 504 with the conflicts found so far and nothing is
// saved; builds go on after a timeout, so trying again reuses them.
var (
	fitCheckTimeout  = 60 * time.Second
	fitCheckParallel = 2
)

// DependencyFitConflict is a locked agent environment that can't take the
// resolver packages a change would add.
type DependencyFitConflict struct {
	AppID      string   `json:"app_id"`
	Version    string   `json:"version"`
	Lock       string   `json:"lock"`
	AgentNames []string `json:"agent_names"`
	Resolvers  []string `json:"resolvers"`
	Error      string   `json:"error"`
}

// DependencyFitFailure answers a binding or profile save refused by the fit
// check: 409 with the conflicts, or 504 when the check didn't finish in time
// (TimedOut; the environments keep building, so a retry reuses them).
type DependencyFitFailure struct {
	Detail    string                  `json:"detail"`
	TimedOut  bool                    `json:"timed_out,omitempty"`
	Conflicts []DependencyFitConflict `json:"conflicts"`
}

// fitJob is one environment to build: a lock with the resolver packages its
// agents would get.
type fitJob struct {
	app          protocol.AppRef
	lock         protocol.AgentLock
	requirements []string
	overridden   bool
	agents       []string
}

// replyIfUnfit runs the fit check for a change, described by catalog (the
// organization's profiles and bindings as they would be after it), for the
// agents whose needs resolve to profileID, in appID's installed versions or
// all the organization's apps when appID is empty. It answers the request and
// returns false when the change doesn't fit.
func (s *Server) replyIfUnfit(w http.ResponseWriter, r *http.Request, catalog *dependencies.Catalog, profileID, appID string) bool {
	profile := catalog.Profiles[profileID]
	if profile == nil || (profile.Package == "" && len(profile.Needs) == 0 && len(catalog.UsableVersions(profileID)) == 0) {
		return true // nothing to install
	}
	jobs, unfit, err := s.fitJobs(catalog, profileID, appID, "")
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to plan the fit check: "+err.Error())
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), fitCheckTimeout)
	defer cancel()
	conflicts, timedOut := runFitJobs(ctx, jobs)
	// An app version none of the profile's versions fits is refused as one
	// whose packages don't fit (implementation-version-per-launch.md).
	conflicts = sortConflicts(append(conflicts, unfit...))
	switch {
	case timedOut:
		ReplyJSON(w, http.StatusGatewayTimeout, DependencyFitFailure{
			Detail:    "the fit check didn't finish in time; the environments keep building, so try again shortly",
			TimedOut:  true,
			Conflicts: conflicts,
		})
		return false
	case len(conflicts) > 0:
		ReplyJSON(w, http.StatusConflict, DependencyFitFailure{
			Detail:    fitDetail(profileID, conflicts),
			Conflicts: conflicts,
		})
		return false
	}
	return true
}

func fitDetail(profileID string, conflicts []DependencyFitConflict) string {
	apps := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		label := conflict.AppID + " " + conflict.Version
		if !containsFold(apps, label) {
			apps = append(apps, label)
		}
	}
	return fmt.Sprintf("profile %q's packages don't fit the locked packages of %s", profileID, strings.Join(apps, ", "))
}

// fitJobs lists the environments a change affects: for each of the
// organization's installed app versions that has locks, the locked agents
// whose needs resolve to profileID under catalog (at implementation version
// onlyVersion, when not empty), each with every resolver package its bindings
// would bring. Agents sharing an environment share a job. unfit lists the app
// versions whose locks none of the profile's versions fits.
func (s *Server) fitJobs(catalog *dependencies.Catalog, profileID, appID, onlyVersion string) ([]fitJob, []DependencyFitConflict, error) {
	installs, err := s.store.ListOrgAppInstalls(catalog.OrgID, appID)
	if err != nil {
		return nil, nil, err
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return nil, nil, err
	}
	byKey := map[string]*fitJob{}
	var order []string
	var unfit []DependencyFitConflict
	for i := range installs {
		jobs, noFit, err := s.installFitJobs(reg, catalog, &installs[i], profileID, onlyVersion)
		if err != nil {
			return nil, nil, fmt.Errorf("%s %s: %w", installs[i].Install.AppID, installs[i].Install.Version, err)
		}
		unfit = append(unfit, noFit...)
		for _, job := range jobs {
			key := lockedenv.Key(&job.lock, job.requirements...)
			if existing, ok := byKey[key]; ok {
				existing.agents = append(existing.agents, job.agents...)
				continue
			}
			copied := job
			byKey[key] = &copied
			order = append(order, key)
		}
	}
	out := make([]fitJob, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out, unfit, nil
}

// installInput reads what an installed app version's needs are resolved
// from, for catalog's organization: its blueprint's agents with their needs,
// typed as launch types them, and each agent's resolved registry entry by
// agent id. An agent whose class the app doesn't define is left out; launch
// reports it, as it refuses a need nothing gives a type (an error here).
func (s *Server) installInput(reg *registry.Registry, catalog *dependencies.Catalog, install *store.OrgAppInstall) (dependencies.Input, *protocol.GuildSpec, map[string]*registry.AgentRegistryEntry, error) {
	appRef := protocol.AppRef{ID: install.Install.AppID, Version: install.Install.Version}
	spec, err := s.blueprintAgents(install.BlueprintID, appRef)
	if err != nil {
		return dependencies.Input{}, nil, nil, err
	}
	appNeeds := guild.LoadAppNeeds(s.store, &appRef)
	input := dependencies.Input{App: &appRef, GuildExplicit: spec.DependencyMap, Preferred: appNeeds.Preferred}
	entries := map[string]*registry.AgentRegistryEntry{}
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		// As the organization's chats of the app run it: with its overrides.
		entry, err := reg.LookupFor(agent.ClassName, agent.AppFor(catalog.OrgID))
		if err != nil {
			continue
		}
		needs, err := guild.AgentNeeds(entry, agent, appNeeds)
		if err != nil {
			return dependencies.Input{}, nil, nil, err
		}
		entries[agent.ID] = entry
		// The versions bound for the agent must fit its lock, read before
		// its needs are resolved (implementation-version-per-launch.md).
		lock, err := installLockPins(install, agent, entry)
		if err != nil {
			return dependencies.Input{}, nil, nil, err
		}
		input.Agents = append(input.Agents, dependencies.AgentInput{
			ID: agent.ID, Name: agent.Name, ClassName: agent.ClassName, Needs: needs,
			Explicit: agent.DependencyMap, LaunchProfiles: map[string]string{}, Lock: lock,
		})
	}
	// Untyped needs get their types as at launch (guild.BindingPlan).
	if err := guild.TypeUntypedNeeds(catalog, &input); err != nil {
		return dependencies.Input{}, nil, nil, err
	}
	return input, spec, entries, nil
}

// installLockPins reads what an installed app version's locked agent's lock
// pins, as launch does (guild.AgentLockPins): nil for an agent without a
// lock.
func installLockPins(install *store.OrgAppInstall, agent *protocol.AgentSpec, entry *registry.AgentRegistryEntry) (*dependencies.LockPins, error) {
	if entry == nil || entry.Runtime != registry.RuntimeUVX || entry.LockDropped {
		return nil, nil
	}
	lock := appLockFor(&install.Install, agent.Name, agent.ClassName)
	if lock == nil {
		return nil, nil
	}
	locked := *agent
	locked.ForgeLock = lock
	return guild.AgentLockPins(&locked, entry)
}

// installFitJobs plans the fit check for one installed app version. A
// version without locks has nothing to check. noFit lists the agents whose
// need bound to profileID has no fitting version.
func (s *Server) installFitJobs(reg *registry.Registry, catalog *dependencies.Catalog, install *store.OrgAppInstall, profileID, onlyVersion string) ([]fitJob, []DependencyFitConflict, error) {
	manifest, ok := installManifest(&install.Install)
	if !ok || manifest.Locks == nil {
		return nil, nil, nil
	}
	input, spec, entries, err := s.installInput(reg, catalog, install)
	if guild.IsLockUnreadable(err) {
		return nil, nil, err
	}
	if err != nil {
		// Launch refuses this version's needs as they are; there is
		// nothing a change could make fit.
		slog.Warn("fit check skipped an installed app", "app", install.Install.AppID, "version", install.Install.Version, "error", err)
		return nil, nil, nil
	}
	plan, err := dependencies.Resolve(catalog, input)
	if err != nil {
		return nil, nil, err
	}
	affected := map[string]bool{}
	for _, bound := range plan.Bound {
		if bound.ProfileID == profileID && (onlyVersion == "" || bound.ImplementationVersion == onlyVersion) {
			affected[bound.AgentID] = true
		}
	}
	var noFit []DependencyFitConflict
	for _, need := range plan.Unbound {
		if need.NoFittingVersion == nil || need.NoFittingVersion.ProfileID != profileID {
			continue
		}
		conflict := DependencyFitConflict{
			AppID: install.Install.AppID, Version: install.Install.Version,
			AgentNames: append([]string{}, need.AgentNames...), Resolvers: []string{}, Error: strings.Join(need.Reasons, "; "),
		}
		for i := range spec.Agents {
			if slices.Contains(need.AgentIDs, spec.Agents[i].ID) {
				if lock := appLockFor(&install.Install, spec.Agents[i].Name, spec.Agents[i].ClassName); lock != nil {
					conflict.Lock = lock.File
					break
				}
			}
		}
		sort.Strings(conflict.AgentNames)
		noFit = append(noFit, conflict)
	}
	packages := plan.PackagesByAgent()
	var jobs []fitJob
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		entry := entries[agent.ID]
		if !affected[agent.ID] || entry == nil || entry.Runtime != registry.RuntimeUVX {
			continue
		}
		lock := appLockFor(&install.Install, agent.Name, agent.ClassName)
		if lock == nil {
			continue
		}
		lock.Resolvers = packages[agent.ID]
		jobs = append(jobs, fitJob{
			app: *input.App, lock: *lock, requirements: registry.AgentRequirements(entry, nil),
			overridden: entry.LockDropped, agents: []string{agent.Name},
		})
	}
	return jobs, noFit, nil
}

// resolverNeedProblems says which needs of profileID's resolver no longer
// bind for the organization's installed apps that use the profile, once
// before becomes after (newlyUnbound, for needs via profileID).
func (s *Server) resolverNeedProblems(before, after *dependencies.Catalog, profileID string) ([]string, error) {
	return s.newlyUnbound(before, after, "", func(need dependencies.UnboundNeed) bool { return need.NeededVia(profileID) })
}

// newlyUnbound resolves the organization's installed app versions (appID's,
// when not empty) under before and after, and says which needs keep is
// given are left unbound under after that weren't under before. A
// resolution that fails outright (a cycle) under after is a problem too. An
// install whose needs can't be read is skipped: launch reports it. A nil
// before reports every need after leaves unbound.
func (s *Server) newlyUnbound(before, after *dependencies.Catalog, appID string, keep func(dependencies.UnboundNeed) bool) ([]string, error) {
	installs, err := s.store.ListOrgAppInstalls(after.OrgID, appID)
	if err != nil {
		return nil, err
	}
	if len(installs) == 0 {
		return nil, nil
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return nil, err
	}
	var problems []string
	for i := range installs {
		install := &installs[i]
		label := install.Install.AppID + " " + install.Install.Version
		input, _, _, err := s.installInput(reg, after, install)
		if err != nil {
			slog.Warn("binding check skipped an installed app", "app", install.Install.AppID, "version", install.Install.Version, "error", err)
			continue
		}
		// A plan that fails to resolve before the change (a cycle) leaves
		// both maps empty: that app was broken already.
		unboundBefore := map[string]bool{}
		boundBefore := map[string]bool{}
		if before == nil {
			// Nothing to compare: every unbound need counts.
		} else if plan, err := dependencies.Resolve(before, input); err == nil {
			for _, need := range plan.Unbound {
				unboundBefore[needKey(need.Need)] = true
			}
			for _, need := range plan.Bound {
				boundBefore[needKey(need.Need)] = true
			}
		}
		plan, err := dependencies.Resolve(after, input)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		// The needs each profile serves after the change, to tell a need a
		// newly bound key brings in from one a rebinding breaks.
		served := map[string][]string{}
		for _, need := range plan.Bound {
			served[need.ProfileID] = append(served[need.ProfileID], needKey(need.Need))
		}
		for _, need := range plan.Unbound {
			// A need left with no fitting version is the fit check's to
			// refuse, with its text.
			if need.NoFittingVersion != nil || (keep != nil && !keep(need)) || unboundBefore[needKey(need.Need)] {
				continue
			}
			// A need only resolvers this change brings in have is new, not
			// newly unbound: binding a router whose resolver needs a model
			// asks for the model next, and breaks nothing that worked.
			if introducedBy(need, served, boundBefore) {
				continue
			}
			problem := fmt.Sprintf("%s: %s (%s), needed by %s, has no binding", label, need.Need.Key, need.Need.Type, strings.Join(need.AgentNames, ", "))
			if len(need.Reasons) > 0 {
				problem += " (" + strings.Join(need.Reasons, "; ") + ")"
			}
			problems = append(problems, problem)
		}
	}
	return problems, nil
}

// introducedBy reports whether a need comes only from the resolvers of
// profiles bound under keys no binding served before the change: a first
// binding of a key, not a rebinding of one that worked, whose new resolver
// needs what the old one didn't. An agent's own need has no Via.
func introducedBy(need dependencies.UnboundNeed, served map[string][]string, boundBefore map[string]bool) bool {
	if len(need.Via) == 0 {
		return false
	}
	for _, profileID := range need.Via {
		keys := served[profileID]
		if len(keys) == 0 {
			return false
		}
		for _, key := range keys {
			if boundBefore[key] {
				return false
			}
		}
	}
	return true
}

// needKey identifies a need by key and type.
func needKey(need registry.Need) string {
	return need.Key + "\x00" + need.Type
}

// blueprintAgents reads the agents of the blueprint an organization launches
// an app version from, enough to resolve their needs: ids, names, classes,
// additional dependencies and dependency maps. Templated values stay as they
// are.
func (s *Server) blueprintAgents(blueprintID string, appRef protocol.AppRef) (*protocol.GuildSpec, error) {
	specs, err := s.installSpecs([]store.OrgAppInstall{{
		Install: store.AppInstall{AppID: appRef.ID, Version: appRef.Version}, BlueprintID: blueprintID,
	}})
	if err != nil {
		return nil, err
	}
	spec, ok := specs[blueprintID]
	if !ok {
		return nil, fmt.Errorf("read blueprint %s: %w", blueprintID, store.ErrNotFound)
	}
	return spec, nil
}

// installSpecs reads the blueprint agents (blueprintAgents) of installed app
// versions, by blueprint id, reading the blueprints not read before in one
// query. An install's blueprint doesn't change, so each is kept. A blueprint
// that doesn't exist is left out. Each caller gets its own copy.
func (s *Server) installSpecs(installs []store.OrgAppInstall) (map[string]*protocol.GuildSpec, error) {
	out := make(map[string]*protocol.GuildSpec, len(installs))
	cacheKey := func(install *store.OrgAppInstall) string {
		return install.BlueprintID + "\x00" + install.Install.AppID + "@" + install.Install.Version
	}
	var missing []string
	for i := range installs {
		if cached, ok := s.blueprintSpecs.Load(cacheKey(&installs[i])); ok {
			out[installs[i].BlueprintID] = copyAgentsSpec(cached.(*protocol.GuildSpec))
		} else if !slices.Contains(missing, installs[i].BlueprintID) {
			missing = append(missing, installs[i].BlueprintID)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	raw, err := s.store.GetBlueprintSpecs(missing)
	if err != nil {
		return nil, fmt.Errorf("read blueprints: %w", err)
	}
	for i := range installs {
		install := &installs[i]
		if _, done := out[install.BlueprintID]; done {
			continue
		}
		bpSpec, ok := raw[install.BlueprintID]
		if !ok {
			continue
		}
		spec := agentsOfBlueprint(bpSpec, protocol.AppRef{ID: install.Install.AppID, Version: install.Install.Version})
		s.blueprintSpecs.Store(cacheKey(install), spec)
		out[install.BlueprintID] = copyAgentsSpec(spec)
	}
	return out, nil
}

// agentsOfBlueprint reads a blueprint spec's agents for blueprintAgents.
func agentsOfBlueprint(bpSpec store.JSONB, appRef protocol.AppRef) *protocol.GuildSpec {
	spec := &protocol.GuildSpec{DependencyMap: dependencyMapOf(bpSpec["dependency_map"])}
	configuration, _ := bpSpec["configuration"].(map[string]interface{})
	rawAgents, _ := bpSpec["agents"].([]interface{})
	for index, raw := range rawAgents {
		agent, _ := raw.(map[string]interface{})
		name, _ := agent["name"].(string)
		className, _ := agent["class_name"].(string)
		id, _ := agent["id"].(string)
		if id == "" {
			id = fmt.Sprintf("agent-%d", index)
		}
		name = blueprintAgentName(name, id, configuration)
		app := appRef
		spec.Agents = append(spec.Agents, protocol.AgentSpec{
			ID: id, Name: name, ClassName: className, ForgeApp: &app,
			AdditionalDependencies: stringValues(agent["additional_dependencies"]),
			DependencyMap:          dependencyMapOf(agent["dependency_map"]),
		})
	}
	return spec
}

// blueprintAgentName is the name an agent is shown by where no launch named
// it: a name the blueprint fills in at launch ({{member_name}}) takes the
// blueprint's own value for it, as a launch that changes nothing would. One
// it can't fill is shown by the agent's id.
func blueprintAgentName(name, id string, configuration map[string]interface{}) string {
	if !strings.Contains(name, "{{") {
		return name
	}
	rendered, err := mustache.RenderRaw(name, true, configuration)
	if err != nil || strings.TrimSpace(rendered) == "" || strings.Contains(rendered, "{{") {
		return id
	}
	return rendered
}

// copyAgentsSpec copies what agentsOfBlueprint fills in, so a caller can't
// change the cached spec.
func copyAgentsSpec(spec *protocol.GuildSpec) *protocol.GuildSpec {
	out := &protocol.GuildSpec{DependencyMap: copyDependencyMap(spec.DependencyMap)}
	for _, agent := range spec.Agents {
		app := *agent.ForgeApp
		agent.ForgeApp = &app
		agent.AdditionalDependencies = append([]string{}, agent.AdditionalDependencies...)
		agent.DependencyMap = copyDependencyMap(agent.DependencyMap)
		out.Agents = append(out.Agents, agent)
	}
	return out
}

func copyDependencyMap(in map[string]protocol.DependencySpec) map[string]protocol.DependencySpec {
	out := make(map[string]protocol.DependencySpec, len(in))
	for key, dep := range in {
		out[key] = dep
	}
	return out
}

func dependencyMapOf(value interface{}) map[string]protocol.DependencySpec {
	out := map[string]protocol.DependencySpec{}
	raw, _ := value.(map[string]interface{})
	for key, dep := range raw {
		fields, _ := dep.(map[string]interface{})
		className, _ := fields["class_name"].(string)
		providedType, _ := fields["provided_type"].(string)
		properties, _ := fields["properties"].(map[string]interface{})
		out[key] = protocol.DependencySpec{ClassName: className, ProvidedType: providedType, Properties: properties}
	}
	return out
}

func stringValues(value interface{}) []string {
	raw, _ := value.([]interface{})
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// runFitJobs builds the jobs' environments, fitCheckParallel at a time, and
// returns those whose resolver packages don't fit. It reports timedOut when
// ctx ended first. A build that fails for another reason (the network, a
// lock the platform no longer fits) is logged, not held against the change:
// launch reports it.
func runFitJobs(ctx context.Context, jobs []fitJob) (conflicts []DependencyFitConflict, timedOut bool) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, fitCheckParallel)
	for _, job := range jobs {
		wg.Add(1)
		go func(job fitJob) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			err := ensureFitJob(ctx, job)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
			case errors.Is(err, lockedenv.ErrResolversDontFit):
				sort.Strings(job.agents)
				conflicts = append(conflicts, DependencyFitConflict{
					AppID: job.app.ID, Version: job.app.Version, Lock: job.lock.File,
					AgentNames: job.agents, Resolvers: append([]string{}, job.lock.Resolvers...), Error: err.Error(),
				})
			case ctx.Err() == nil:
				slog.Warn("fit check could not build an environment", "app", job.app.ID, "version", job.app.Version, "lock", job.lock.File, "error", err)
			}
		}(job)
	}
	wg.Wait()
	return sortConflicts(conflicts), ctx.Err() != nil
}

func sortConflicts(conflicts []DependencyFitConflict) []DependencyFitConflict {
	sort.SliceStable(conflicts, func(i, j int) bool {
		if conflicts[i].AppID != conflicts[j].AppID {
			return conflicts[i].AppID < conflicts[j].AppID
		}
		if conflicts[i].Version != conflicts[j].Version {
			return conflicts[i].Version < conflicts[j].Version
		}
		return conflicts[i].Lock < conflicts[j].Lock
	})
	return conflicts
}

// ensureFitJob builds a job's environment, or reuses it when built.
func ensureFitJob(ctx context.Context, job fitJob) error {
	lock := job.lock
	if job.overridden {
		_, err := lockedenv.EnsureOverridden(ctx, &lock, job.requirements)
		return err
	}
	_, err := lockedenv.Ensure(ctx, &lock, job.requirements)
	return err
}
