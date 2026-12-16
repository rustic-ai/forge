package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// blueprintDetails is a blueprint's details with its launch presets, from
// the manifest of the app it was installed from, and its launch layout.
// With an organization, each dependency field also names the profile it
// takes when left empty (defaultProfileKey).
//
// userID is the caller, whose own defaults the form's defaults read as their
// launch would (agent-and-personal-defaults.md, "Whose defaults a
// resolution reads"); empty, everyone's only.
func blueprintDetails(srv *Server, bp *store.Blueprint, orgID, userID string) BlueprintDetailsResponse {
	s := srv.store
	details := convertBlueprintToDetails(bp)
	install := appInstallForBlueprint(s, bp.ID)
	if manifest, ok := installManifest(install); ok {
		details.LaunchQuestion = manifest.Blueprint.LaunchQuestion
		details.LaunchPresets = manifest.Blueprint.LaunchPresets
	}
	details.LaunchLayout = blueprintLaunchLayout(bp)
	if install != nil {
		details.AppID = install.AppID
	}
	if orgID != "" {
		appID := ""
		if install != nil {
			appID = install.AppID
		}
		if catalog, err := dependencies.LoadCatalog(s, orgID); err == nil {
			if userID != "" {
				if rows, err := s.ListPersonalDefaults(orgID, userID); err == nil {
					catalog = catalog.WithPersonal(rows)
				} else {
					// The form still opens, with everyone's defaults.
					slog.Warn("read a person's own dependency defaults", "org_id", orgID, "user_id", userID, "error", err)
				}
			}
			details.Spec = withDefaultProfiles(details.Spec, catalog, appID, appPreferred(s, install), srv.formResolution(bp, install, catalog))
		}
	}
	return details
}

// defaultProfileKey, in a dependency field's annotation, names the profile
// the field's need takes when the field is left empty, by the steps a launch
// resolves it with (dependency-defaults.md, "Which default applies"). The
// launch form shows it selected and doesn't send it unless changed.
// defaultSourceKey says where it comes from ({"level", "match"}), and
// defaultProfileNameKey names it, for a system default's profile not yet
// stored, which the organization's profile list doesn't hold.
// choiceOrderKey lists the organization's profiles the field may take, in
// the order Forge offers them (dependency-defaults.md, "One answer from
// Forge"); the form shows its options in that order.
const (
	defaultProfileKey     = "default_profile"
	defaultSourceKey      = "default_source"
	defaultProfileNameKey = "default_profile_name"
	choiceOrderKey        = "choice_order"
	// defaultDiffersKey is set on a field whose target agents a launch
	// binds to different profiles: it has no single default
	// (agent-and-personal-defaults.md, "Forge's answer").
	defaultDiffersKey = "default_differs"
	// agentDefaultsKey is set false on a field one of whose target agents
	// has no explicit id in the blueprint, or whose need the chat shares: no
	// agent default serves it, so a choice there can't be remembered as one
	// (agent-and-personal-defaults.md, "Agent defaults (everyone's)").
	agentDefaultsKey = "agent_defaults"
)

// withDefaultProfiles returns a copy of the spec in which every dependency
// field that binds an agent's need names its default profile. The stored
// spec is not changed.
// plan is how a launch that changes no field resolves the app's needs
// (formResolution): a field's default is what it binds the field's target
// agents' need to, when they agree. Without one (no installed app, or needs
// that can't be read), the default is the need's alone (DefaultFor).
func withDefaultProfiles(spec store.JSONB, catalog *dependencies.Catalog, appID string, preferred map[string]string, plan *dependencies.Resolution) store.JSONB {
	explicit := blueprintAgentIDs(spec)
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return spec
	}
	defaults := map[string]*dependencies.Profile{}
	differs := map[string]bool{}
	noAgentDefaults := map[string]bool{}
	sources := map[string]map[string]interface{}{}
	orders := map[string][]interface{}{}
	for field, raw := range properties {
		property, _ := raw.(map[string]interface{})
		annotation, err := decodeDependencyAnnotation(property[dependencyAnnotationKey])
		if err != nil || annotation.Target.DependencyKey == "" {
			continue
		}
		need := registry.Need{
			Key:          annotation.Target.DependencyKey,
			Type:         annotation.RequiredType,
			Capabilities: annotation.Filters.Capabilities,
		}
		var order []interface{}
		for _, choice := range catalog.Choices(need, preferred[need.Key], nil) {
			if choice.Kind == dependencies.ChoiceProfile {
				order = append(order, choice.ProfileID)
			}
		}
		orders[field] = order
		for _, agentID := range annotation.Target.Agents() {
			if !explicit[agentID] {
				noAgentDefaults[field] = true
			}
		}
		// A need the chat shares takes no agent default either.
		if plan != nil && sharedForAgents(plan, annotation.Target.Agents(), need.Key) {
			noAgentDefaults[field] = true
		}
		var profile *dependencies.Profile
		var level, match string
		if plan != nil {
			var differ bool
			profile, level, match, differ = fieldDefault(plan, catalog, annotation.Target.Agents(), need.Key)
			differs[field] = differ
		} else {
			profile, level, match = catalog.DefaultFor(appID, need)
		}
		if profile == nil {
			continue
		}
		// A field limited to some profiles shows no default outside them.
		if len(annotation.Filters.Profiles) > 0 && !containsFold(annotation.Filters.Profiles, profile.ID) {
			continue
		}
		defaults[field] = profile
		sources[field] = map[string]interface{}{"level": level, "match": match}
	}
	if len(defaults) == 0 && len(orders) == 0 && len(differs) == 0 && len(noAgentDefaults) == 0 {
		return spec
	}
	var copied store.JSONB
	raw, err := json.Marshal(spec)
	if err != nil || json.Unmarshal(raw, &copied) != nil {
		return spec
	}
	copiedProperties := copied["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	for field, order := range orders {
		property := copiedProperties[field].(map[string]interface{})
		annotation := property[dependencyAnnotationKey].(map[string]interface{})
		annotation[choiceOrderKey] = append([]interface{}{}, order...)
	}
	for field, differ := range differs {
		if differ {
			property := copiedProperties[field].(map[string]interface{})
			property[dependencyAnnotationKey].(map[string]interface{})[defaultDiffersKey] = true
		}
	}
	for field := range noAgentDefaults {
		property := copiedProperties[field].(map[string]interface{})
		property[dependencyAnnotationKey].(map[string]interface{})[agentDefaultsKey] = false
	}
	for field, profile := range defaults {
		property := copiedProperties[field].(map[string]interface{})
		annotation := property[dependencyAnnotationKey].(map[string]interface{})
		annotation[defaultProfileKey] = profile.ID
		annotation[defaultSourceKey] = sources[field]
		annotation[defaultProfileNameKey] = profile.DisplayName
	}
	return copied
}

// fieldDefault is the profile a launch that leaves a field unchanged binds
// the need of every agent it targets to, with its level and match; nil when
// one of them is unbound or they get different profiles, and differ is set
// in that last case.
func fieldDefault(plan *dependencies.Resolution, catalog *dependencies.Catalog, agentIDs []string, key string) (*dependencies.Profile, string, string, bool) {
	var bound *dependencies.BoundNeed
	differ, missing := false, false
	for _, agentID := range agentIDs {
		var found *dependencies.BoundNeed
		for i := range plan.Bound {
			candidate := &plan.Bound[i]
			if candidate.AgentID == agentID && candidate.Need.Key == key && candidate.Via == "" {
				found = candidate
				break
			}
		}
		switch {
		case found == nil:
			missing = true
		case bound == nil:
			bound = found
		case found.ProfileID != bound.ProfileID:
			differ = true
		}
	}
	if bound == nil || missing || differ {
		return nil, "", "", differ
	}
	profile := catalog.Lookup(bound.ProfileID)
	if profile == nil {
		return nil, "", "", false
	}
	return profile, bound.Level, bound.Match, false
}

// formResolution resolves an installed app's needs as a launch that changes
// no field would: with its agents' locks, shared needs, per-key profiles and
// each field's limits, by the steps the launch takes. nil when the blueprint
// isn't an installed app's or its needs can't be read.
func (s *Server) formResolution(bp *store.Blueprint, install *store.AppInstall, catalog *dependencies.Catalog) *dependencies.Resolution {
	if install == nil {
		return nil
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return nil
	}
	input, _, _, err := s.installInput(reg, catalog, &store.OrgAppInstall{Install: *install, BlueprintID: bp.ID})
	if err != nil {
		return nil
	}
	limits := blueprintFieldLimits(bp.Spec)
	for i := range input.Agents {
		input.Agents[i].Limits = limits[input.Agents[i].ID]
	}
	plan, err := dependencies.Resolve(catalog, input)
	if err != nil {
		return nil
	}
	return plan
}

// blueprintFieldLimits is, by agent id and key, what each dependency field
// allows the need it targets when left unchanged, as a launch records it.
func blueprintFieldLimits(spec store.JSONB) map[string]map[string]dependencies.FieldLimit {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	out := map[string]map[string]dependencies.FieldLimit{}
	for field, raw := range properties {
		property, _ := raw.(map[string]interface{})
		annotation, err := decodeDependencyAnnotation(property[dependencyAnnotationKey])
		if err != nil || annotation.Target.Kind != "agent_dependency" || annotation.Target.DependencyKey == "" {
			continue
		}
		if len(annotation.Filters.Profiles) == 0 && len(annotation.Filters.Capabilities) == 0 {
			continue
		}
		limit := dependencies.FieldLimit{Field: field, Profiles: annotation.Filters.Profiles, Capabilities: annotation.Filters.Capabilities}
		for _, agentID := range annotation.Target.Agents() {
			if out[agentID] == nil {
				out[agentID] = map[string]dependencies.FieldLimit{}
			}
			out[agentID][annotation.Target.DependencyKey] = limit
		}
	}
	return out
}

// appPreferred is the app's preferred implementation for each need key,
// from the install's manifest; none without an install.
func appPreferred(s store.Store, install *store.AppInstall) map[string]string {
	if install == nil {
		return nil
	}
	return guild.LoadAppNeeds(s, &protocol.AppRef{ID: install.AppID, Version: install.Version}).Preferred
}

// blueprintLaunchLayout computes the layout on a copy of the spec with the
// stable agent ids a launch assigns, so dependency targets match.
func blueprintLaunchLayout(bp *store.Blueprint) []LaunchSection {
	data, err := json.Marshal(bp.Spec)
	if err != nil {
		return nil
	}
	spec := map[string]interface{}{}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil
	}
	assignStableBlueprintAgentIDs(bp, spec)
	return launchLayout(spec)
}

// resolveLaunchPreset finds the preset a launch names. Organization presets
// ("org:<id>") are not served yet.
func resolveLaunchPreset(install *store.AppInstall, id string) (*app.LaunchPreset, error) {
	if id == "" {
		return nil, nil
	}
	if strings.HasPrefix(id, "org:") {
		return nil, fmt.Errorf("launch preset %q: organization presets are not available", id)
	}
	manifest, ok := installManifest(install)
	if !ok {
		return nil, fmt.Errorf("launch preset %q: this blueprint has no presets", id)
	}
	preset, ok := manifest.FindLaunchPreset(id)
	if !ok {
		return nil, fmt.Errorf("launch preset %q is not one of this app's presets", id)
	}
	return &preset, nil
}

// differentFromProblems refuses launch values that x-rustic-field.different_from
// says must differ, once trimmed and compared without case: routes match
// agents by name, so two agents with one name would get each other's turns.
func differentFromProblems(schema, values map[string]interface{}) error {
	properties, _ := schema["properties"].(map[string]interface{})
	var problems []string
	for _, field := range sortedKeys(properties) {
		property, _ := properties[field].(map[string]interface{})
		other := fieldDisplay(property).DifferentFrom
		if other == "" {
			continue
		}
		a, aok := values[field].(string)
		b, bok := values[other].(string)
		if !aok || !bok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
			problems = append(problems, fmt.Sprintf("%s and %s must be different", field, other))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("%s", strings.Join(problems, "; "))
}

// blueprintAgentIDs are the agent ids a blueprint spec states explicitly.
func blueprintAgentIDs(spec store.JSONB) map[string]bool {
	out := map[string]bool{}
	agents, _ := spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		if id, _ := agent["id"].(string); strings.TrimSpace(id) != "" {
			out[strings.TrimSpace(id)] = true
		}
	}
	return out
}

// sharedForAgents says whether a plan resolves the key as a need the chat
// shares for any of the agents.
func sharedForAgents(plan *dependencies.Resolution, agentIDs []string, key string) bool {
	targets := map[string]bool{}
	for _, id := range agentIDs {
		targets[id] = true
	}
	for _, bound := range plan.Bound {
		if targets[bound.AgentID] && bound.Need.Key == key && bound.Via == "" && bound.Need.Shared() {
			return true
		}
	}
	for _, unbound := range plan.Unbound {
		if unbound.Need.Key != key || len(unbound.Via) > 0 || !unbound.Need.Shared() {
			continue
		}
		for _, id := range unbound.AgentIDs {
			if targets[id] {
				return true
			}
		}
	}
	return false
}
