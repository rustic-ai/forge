package api

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// prepareAddedAgent readies an agent the guild manager adds to a running
// guild: it pins the agent to the guild's app version and that version's
// lock for its class, refuses a class the app doesn't define, and binds the
// agent's needs (launch profiles, then app, then organization defaults). Of
// the caller's dependency_map it keeps only the specs of profiles chosen at
// launch (guild.AgentBindingPlan). It returns the profiles bound to the
// agent, which its credentials follow. An agent with an effect its guild's
// owner hasn't agreed to is refused, 422 effect_not_agreed, and so is one
// whose effects can't be checked, 422 effect_check_failed: neither is created
// (effect-consent.md, "Every path reaches it").
func (s *Server) prepareAddedAgent(guildModel *store.GuildModel, agent *protocol.AgentSpec, launchProfiles []string) ([]string, int, error) {
	if status, err := s.pinAddedAgent(guildModel, agent); err != nil {
		return nil, status, err
	}
	guildSpec := store.ToGuildSpec(guildModel)
	plan, err := guild.AgentBindingPlan(agent, guildSpec, s.store, guildModel.OrganizationID, launchProfiles)
	if guild.IsLockUnreadable(err) {
		// A misconfiguration (forge_misconfigured), never another version.
		return nil, http.StatusInternalServerError, err
	}
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	if err := plan.Error(); err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	if err := dependencies.StoreVirtualProfiles(s.store, guildModel.OrganizationID, plan); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	plan.ApplyToAgent(agent, guildSpec.DependencyMap)
	dependencies.AddAgentResolverPackages(agent, plan.PackagesByAgent()[agent.ID])
	bound := plan.ProfilesByAgent()[agent.ID]
	sort.Strings(bound)
	if err := s.checkAddedAgentEffects(guildModel, agent, appendProfiles(launchProfiles, bound)); err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	return bound, http.StatusOK, nil
}

// effectRefusalError refuses an added agent for its effects: those not
// agreed, or a check that couldn't run.
type effectRefusalError struct {
	unmet    []LaunchRequirement
	checkErr error
}

func (e *effectRefusalError) Error() string {
	if e.checkErr != nil {
		return "Forge couldn't check what the agent does outside the chat window: " + e.checkErr.Error()
	}
	return effectRefusalDetail(e.unmet)
}

// checkAddedAgentEffects evaluates an added agent's effects, with the
// guild's map, for the guild's owner from the database. The guild's map
// keeps its bindings, so once its effects are agreed the agent is asked only
// about its own.
func (s *Server) checkAddedAgentEffects(guildModel *store.GuildModel, agent *protocol.AgentSpec, profiles []string) error {
	reg, err := s.agentRegistry()
	if err != nil {
		return &effectRefusalError{checkErr: err}
	}
	guildSpec := store.ToGuildSpec(guildModel)
	guildSpec.Agents = []protocol.AgentSpec{*agent}
	requirements, err := launchEffectRequirements(s.store, reg, s.Deployment(), guildSpec, map[string][]string{agent.ID: profiles},
		[]string{agent.ID}, guildModel.OrganizationID, storedEffectContext(guildModel))
	if err != nil {
		return &effectRefusalError{checkErr: err}
	}
	if unmet := unmetEffects(requirements); len(unmet) > 0 {
		return &effectRefusalError{unmet: unmet}
	}
	return nil
}

func appendProfiles(profiles, more []string) []string {
	out := append([]string(nil), profiles...)
	for _, id := range more {
		out = appendUniqueProfileKey(out, id)
	}
	return out
}

// pinAddedAgent sets an added agent's app and lock from the guild's app
// record, never from the caller: the caller's forge_app and forge_lock are
// refused when they say something else, and its forge_extra_deps are
// dropped. A non-platform class must be one the app version defines.
func (s *Server) pinAddedAgent(guildModel *store.GuildModel, agent *protocol.AgentSpec) (int, error) {
	appRef := guildAppRef(guildModel, agent.ID)
	var lock *protocol.AgentLock
	if appRef != nil && !registry.IsPlatformClass(agent.ClassName) {
		if _, err := s.store.GetAppAgentEntry(appRef.ID, appRef.Version, agent.ClassName); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return http.StatusUnprocessableEntity, fmt.Errorf("agent class %s is not one of app %s %s's agents", agent.ClassName, appRef.ID, appRef.Version)
			}
			return http.StatusInternalServerError, fmt.Errorf("failed to read app %s %s's agents", appRef.ID, appRef.Version)
		}
		if install, err := s.store.GetAppInstall(appRef.ID, appRef.Version); err == nil {
			lock = appLockFor(install, agent.Name, agent.ClassName)
		}
	}
	if agent.ForgeApp != nil && (appRef == nil || !agent.ForgeApp.SameVersion(appRef)) {
		return http.StatusUnprocessableEntity, fmt.Errorf("agent %s names app %s %s, but the guild runs %s", agent.Name, agent.ForgeApp.ID, agent.ForgeApp.Version, describeAppRef(appRef))
	}
	if agent.ForgeLock != nil && !reflect.DeepEqual(withoutResolvers(agent.ForgeLock), withoutResolvers(lock)) {
		return http.StatusUnprocessableEntity, fmt.Errorf("agent %s names a lock its app doesn't give its class; leave forge_lock out, Forge sets it", agent.Name)
	}
	agent.ForgeApp, agent.ForgeLock = nil, lock
	if appRef != nil {
		ref := protocol.AppRef{ID: appRef.ID, Version: appRef.Version}
		agent.ForgeApp = &ref
	}
	// Extra packages are Forge's to add (the agent's resolver packages,
	// from its bindings), never the caller's: they would install code the
	// app's approved access doesn't list.
	agent.ForgeExtraDeps = []string{}
	return http.StatusOK, nil
}

// guildAppRef is the installed app version a guild runs: the version its
// app record pins the agent to, else the record's version.
func guildAppRef(guildModel *store.GuildModel, agentID string) *protocol.AppRef {
	if ref := guild.AppRefForAgent(guildModel.Properties, agentID); ref != nil {
		return ref
	}
	if record := readGuildAppRecord(guildModel.Properties); record != nil {
		return record.ref()
	}
	return nil
}

func describeAppRef(ref *protocol.AppRef) string {
	if ref == nil {
		return "no installed app"
	}
	return ref.ID + " " + ref.Version
}

// withoutResolvers copies a lock without its resolver packages, which Forge
// adds from the agent's bindings.
func withoutResolvers(lock *protocol.AgentLock) *protocol.AgentLock {
	if lock == nil {
		return nil
	}
	copied := *lock
	copied.Resolvers = nil
	return &copied
}
