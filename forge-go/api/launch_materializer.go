package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/helper/launchschema"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

type materializedBlueprintLaunch struct {
	Spec               *protocol.GuildSpec
	DependencyProfiles map[string][]string
	// App is the installed app version the blueprint came from, or nil.
	App *protocol.AppRef
	// Bindings are the launch's service fields and the guilds they name. A
	// first launch records them once the guild exists; Forge alone writes
	// them (guild-dependencies.md, "Keeping the binding").
	Bindings []serviceBinding
	// NeededServices are, for a stored guild's later materialization, the
	// service fields it has no binding for that need one.
	NeededServices []serviceField
}

// materializeBlueprintLaunch is the only interpretation of a launch request.
// Preflight and launch both use it so the checked plan is the persisted plan.
func materializeBlueprintLaunch(
	s store.Store,
	blueprint *store.Blueprint,
	req LaunchGuildFromBlueprintRequest,
) (*materializedBlueprintLaunch, error) {
	return materializeBlueprintLaunchWith(s, blueprint, req, nil)
}

// materializeBlueprintLaunchWith is materializeBlueprintLaunch for a chat
// moving to a new app version: keepIDs maps blueprint agent names (as the
// blueprint writes them, before templates) to the ids the chat's agents
// already have, so kept agents keep their ids, history and state.
func materializeBlueprintLaunchWith(
	s store.Store,
	blueprint *store.Blueprint,
	req LaunchGuildFromBlueprintRequest,
	keepIDs map[string]string,
) (*materializedBlueprintLaunch, error) {
	install := appInstallForBlueprint(s, blueprint.ID)
	var appRef *protocol.AppRef
	if install != nil {
		appRef = &protocol.AppRef{ID: install.AppID, Version: install.Version}
	}
	preset, err := resolveLaunchPreset(install, req.LaunchPreset)
	if err != nil {
		return nil, err
	}
	specMap := map[string]interface{}{}
	data, err := json.Marshal(blueprint.Spec)
	if err != nil {
		return nil, fmt.Errorf("marshal blueprint spec: %w", err)
	}
	if err := json.Unmarshal(data, &specMap); err != nil {
		return nil, fmt.Errorf("copy blueprint spec: %w", err)
	}
	assignStableBlueprintAgentIDs(blueprint, specMap)
	rawNames := blueprintAgentNames(specMap)
	var bindings []serviceBinding
	var needed []serviceField
	manifest, _ := installManifest(install)

	if rawSchema, exists := specMap["configuration_schema"]; exists {
		schema, ok := rawSchema.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("configuration_schema must be object")
		}
		merged := map[string]interface{}{}
		if base, ok := specMap["configuration"].(map[string]interface{}); ok {
			for key, value := range base {
				merged[key] = value
			}
		}
		for key, value := range req.Configuration {
			merged[key] = value
		}
		fields := serviceFieldSpecs(schema, manifest)
		if keepIDs != nil && req.GuildID != nil {
			// A later materialization of a stored guild takes its services
			// from its bindings, never from the request.
			rows, err := s.ListGuildBindings(*req.GuildID)
			if err != nil {
				return nil, fmt.Errorf("read the guild's bindings: %w", err)
			}
			needed = keptServiceFields(rows, fields, merged)
		} else if err := fillServiceFields(s, fields, merged, req.OrgID, req.UserID); err != nil {
			return nil, err
		}
		bindings = launchBindings(fields, merged)
		// A field that binds an agent's need, left out, follows the defaults,
		// required or not (materializeBlueprintDependencySelections), so the
		// schema doesn't require it here.
		checked := schema
		if following := defaultFollowingFields(schema, merged); len(following) > 0 {
			for _, field := range following {
				delete(merged, field)
			}
			// Named fields only: with none named, WithoutRequired drops all.
			checked = launchschema.WithoutRequired(schema, following...)
		}
		if err := validateAgainstSchema(checked, merged); err != nil {
			return nil, fmt.Errorf("configuration and/or schema invalid: %w", err)
		}
		if err := differentFromProblems(schema, merged); err != nil {
			return nil, fmt.Errorf("configuration invalid: %w", err)
		}
		specMap["configuration"] = merged
	}
	delete(specMap, "configuration_schema")

	specBytes, err := json.Marshal(specMap)
	if err != nil {
		return nil, fmt.Errorf("marshal materialized guild spec: %w", err)
	}
	var guildSpec protocol.GuildSpec
	if err := json.Unmarshal(specBytes, &guildSpec); err != nil {
		return nil, fmt.Errorf("invalid guild spec: %w", err)
	}
	// Templates see the selected profiles with their names; the guild keeps the keys.
	configuration := guildSpec.Configuration
	profiles := newProfileSource(s, req.OrgID)
	guildSpec.Configuration = profileSelectionTemplateValues(blueprint, configuration, profiles)
	rendered, err := guild.RenderConfiguration(&guildSpec)
	if err != nil {
		return nil, fmt.Errorf("invalid guild spec: %w", err)
	}
	guildSpec = *rendered
	guildSpec.Configuration = configuration
	// Only Forge marks a service, and a shared one: a blueprint's own
	// properties never do (service-at-install.md, "Only Forge writes the
	// service properties").
	store.StripForgeOnlyServiceProperties(guildSpec.Properties)
	// Tell core the spec is rendered: rendering it again would replace a
	// {{name}} a user typed into a free-text field.
	if len(configuration) > 0 {
		if guildSpec.Properties == nil {
			guildSpec.Properties = map[string]interface{}{}
		}
		guildSpec.Properties[guild.ConfigurationRenderedProperty] = true
	}
	if req.AsService {
		if !blueprintCanServe(blueprint.Spec) {
			return nil, fmt.Errorf("this app can't be launched as a service")
		}
		if guildSpec.Properties == nil {
			guildSpec.Properties = map[string]interface{}{}
		}
		guildSpec.Properties[serviceProperty] = true
		if req.ShareWithOrg {
			// Part of the rendered spec, so the preflight's fingerprint
			// covers it.
			guildSpec.Properties[serviceSharedProperty] = true
		}
	} else if req.ShareWithOrg {
		return nil, fmt.Errorf("%s", shareWithOrgNeedsServiceDetail)
	}
	if req.GuildID != nil {
		guildSpec.ID = *req.GuildID
	}
	if guildSpec.ID == "" {
		guildSpec.ID = idgen.NewShortUUID()
	}
	guildSpec.Name = req.GuildName
	if req.Description != nil {
		guildSpec.Description = *req.Description
	}
	dependencyProfiles, err := materializeBlueprintDependencySelections(
		s, blueprint, &guildSpec, guildSpec.Configuration, profiles,
	)
	if err != nil {
		return nil, fmt.Errorf("invalid dependency selection: %w", err)
	}
	if err := setDependencyChoices(&guildSpec, req.DependencyChoices, profiles); err != nil {
		return nil, fmt.Errorf("invalid dependency choice: %w", err)
	}
	// The launching person's own defaults apply, whatever the blueprint
	// says (req.UserID is checked against the request's identity).
	guild.SetDependencyDefaultsOf(&guildSpec, req.UserID)
	guildSpec.Normalize()
	attachAppLocks(s, blueprint.ID, &guildSpec)
	if appRef != nil {
		if err := pinGuildToApp(&guildSpec, appRef, rawNames, keepIDs, dependencyProfiles); err != nil {
			return nil, err
		}
		if preset != nil {
			setLaunchPresetRecord(&guildSpec, preset.ID, preset.Title)
		}
	}
	return &materializedBlueprintLaunch{
		Spec:               &guildSpec,
		DependencyProfiles: dependencyProfiles,
		App:                appRef,
		Bindings:           bindings,
		NeededServices:     needed,
	}, nil
}

// defaultFollowingFields names the required launch fields that bind an
// agent's need and are left out, or set to "": each follows the defaults, and
// one set to "" is dropped, as if left out.
func defaultFollowingFields(schema map[string]interface{}, configuration map[string]interface{}) []string {
	properties, _ := schema["properties"].(map[string]interface{})
	var fields []string
	for name := range properties {
		if !configurationFieldRequired(schema, name) {
			continue
		}
		property, _ := properties[name].(map[string]interface{})
		annotation, _ := property[dependencyAnnotationKey].(map[string]interface{})
		target, _ := annotation["target"].(map[string]interface{})
		if kind, _ := target["kind"].(string); kind != "agent_dependency" {
			continue
		}
		if value, present := configuration[name]; !present || value == "" {
			fields = append(fields, name)
		}
	}
	sort.Strings(fields)
	return fields
}

// setDependencyChoices records the profiles chosen for this launch in its
// requirements step, each of which must be one of the organization's
// profiles providing the type it is chosen for.
func setDependencyChoices(spec *protocol.GuildSpec, choices []guild.DependencyChoice, source profileSource) error {
	if len(choices) == 0 {
		guild.SetDependencyChoices(spec, nil)
		return nil
	}
	profiles, err := source.load()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	kept := make([]guild.DependencyChoice, 0, len(choices))
	for _, choice := range choices {
		choice.Key, choice.ProvidedType, choice.ProfileID = strings.TrimSpace(choice.Key), strings.TrimSpace(choice.ProvidedType), strings.TrimSpace(choice.ProfileID)
		if choice.Key == "" || choice.ProfileID == "" {
			return fmt.Errorf("a choice needs a key and a profile_id")
		}
		profile, ok := profiles[choice.ProfileID]
		if !ok {
			return fmt.Errorf("profile %q doesn't exist", choice.ProfileID)
		}
		if choice.ProvidedType != "" && profile.ProvidedType != choice.ProvidedType {
			return fmt.Errorf("profile %q provides %s, not %s", choice.ProfileID, profile.ProvidedType, choice.ProvidedType)
		}
		id := choice.Key + "\x00" + choice.ProvidedType
		if seen[id] {
			return fmt.Errorf("%q is chosen twice", choice.Key)
		}
		seen[id] = true
		kept = append(kept, choice)
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].Key != kept[j].Key {
			return kept[i].Key < kept[j].Key
		}
		return kept[i].ProvidedType < kept[j].ProvidedType
	})
	guild.SetDependencyChoices(spec, kept)
	return nil
}

// appInstallForBlueprint returns the installed app version a blueprint came
// from, or nil.
func appInstallForBlueprint(s store.Store, blueprintID string) *store.AppInstall {
	if s == nil || blueprintID == "" {
		return nil
	}
	install, err := s.GetAppInstallForBlueprint(blueprintID)
	if err != nil {
		return nil
	}
	return install
}

// attachAppLocks points each agent of a guild launched from an installed app
// package at its lock file, so Forge builds the agent's environment from the
// lock. Blueprints that didn't come from a locked package are left as they are.
func attachAppLocks(s store.Store, blueprintID string, spec *protocol.GuildSpec) {
	install := appInstallForBlueprint(s, blueprintID)
	if install == nil {
		return
	}
	for i := range spec.Agents {
		if lock := appLockFor(install, spec.Agents[i].Name, spec.Agents[i].ClassName); lock != nil {
			spec.Agents[i].ForgeLock = lock
		}
	}
}

// appLockFor returns the lock an installed app version gives an agent, or
// nil. Locks are found by agent name first: agents of one class can have
// different requirements, and so different locks. Names are required,
// unique and kept from the blueprint; ids may be generated at launch.
// Environments, by class, holds only classes with a single lock.
func appLockFor(install *store.AppInstall, agentName, className string) *protocol.AgentLock {
	manifest, ok := installManifest(install)
	if !ok || manifest.Locks == nil {
		return nil
	}
	file, ok := manifest.Locks.Agents[agentName]
	if !ok {
		file, ok = manifest.Locks.Environments[className]
	}
	if !ok || manifest.Files[file] == "" {
		return nil
	}
	return &protocol.AgentLock{
		App: install.AppID, Version: install.Version, File: file, SHA256: manifest.Files[file], Python: manifest.Locks.Python,
	}
}

// installManifest reads an installed app version's manifest.
func installManifest(install *store.AppInstall) (*app.Manifest, bool) {
	if install == nil {
		return nil, false
	}
	data, err := json.Marshal(install.Manifest)
	if err != nil {
		return nil, false
	}
	var manifest app.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, false
	}
	return &manifest, true
}

func assignStableBlueprintAgentIDs(blueprint *store.Blueprint, spec map[string]interface{}) {
	rawAgents, ok := spec["agents"].([]interface{})
	if !ok {
		return
	}
	blueprintIdentity := blueprint.ID
	if blueprintIdentity == "" {
		blueprintIdentity = blueprint.Name + "\x00" + blueprint.Version
	}
	for index, rawAgent := range rawAgents {
		agent, ok := rawAgent.(map[string]interface{})
		if !ok {
			continue
		}
		if id, ok := agent["id"].(string); ok && id != "" {
			continue
		}
		identityAgent := make(map[string]interface{}, len(agent))
		for key, value := range agent {
			if key != "id" {
				identityAgent[key] = value
			}
		}
		canonicalAgent, _ := json.Marshal(identityAgent)
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", blueprintIdentity, index, canonicalAgent)))
		agent["id"] = "bpagent-" + hex.EncodeToString(sum[:12])
	}
}
