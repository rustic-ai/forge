package api

import (
	"encoding/json"
	"fmt"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// guildAppRecord is the guild property (guild.AppRecordKey) that ties a chat
// to the installed app version it runs: which version, and which of the
// chat's agents and routes that version created. An update replaces exactly
// these rows; agents and routes added to the chat later are left alone.
type guildAppRecord struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	// Agents maps each blueprint agent name, as the blueprint writes it
	// (before templates), to the chat's agent id.
	Agents map[string]string `json:"agents"`
	// Routes lists the ids of the route rows the app created.
	Routes []string `json:"routes"`
	// LaunchPreset and LaunchPresetTitle name the preset the chat started
	// from. The title is kept when an update drops the id.
	LaunchPreset      string `json:"launch_preset,omitempty"`
	LaunchPresetTitle string `json:"launch_preset_title,omitempty"`
}

func (r *guildAppRecord) ref() *protocol.AppRef {
	return &protocol.AppRef{ID: r.ID, Version: r.Version}
}

// toProperty converts the record to the plain map stored in guild properties.
func (r *guildAppRecord) toProperty() map[string]interface{} {
	agents := make(map[string]interface{}, len(r.Agents))
	for name, id := range r.Agents {
		agents[name] = id
	}
	routes := make([]interface{}, 0, len(r.Routes))
	for _, id := range r.Routes {
		routes = append(routes, id)
	}
	property := map[string]interface{}{"id": r.ID, "version": r.Version, "agents": agents, "routes": routes}
	if r.LaunchPreset != "" {
		property["launch_preset"] = r.LaunchPreset
	}
	if r.LaunchPresetTitle != "" {
		property["launch_preset_title"] = r.LaunchPresetTitle
	}
	return property
}

// setLaunchPresetRecord records the preset a chat started from on the app
// record pinGuildToApp wrote. An empty id with a title keeps only the title.
func setLaunchPresetRecord(spec *protocol.GuildSpec, id, title string) {
	if spec.Properties == nil {
		return
	}
	record, ok := spec.Properties[guild.AppRecordKey].(map[string]interface{})
	if !ok {
		return
	}
	delete(record, "launch_preset")
	delete(record, "launch_preset_title")
	if id != "" {
		record["launch_preset"] = id
	}
	if title != "" {
		record["launch_preset_title"] = title
	}
}

// readGuildAppRecord reads the record from guild properties, or nil.
func readGuildAppRecord(properties map[string]interface{}) *guildAppRecord {
	raw, ok := properties[guild.AppRecordKey]
	if !ok || raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var record guildAppRecord
	if err := json.Unmarshal(data, &record); err != nil || record.ID == "" || record.Version == "" {
		return nil
	}
	if record.Agents == nil {
		record.Agents = map[string]string{}
	}
	return &record
}

// blueprintAgentNames returns each blueprint agent's id (after stable ids are
// assigned) and its name as the blueprint writes it.
func blueprintAgentNames(spec map[string]interface{}) map[string]string {
	names := map[string]string{}
	rawAgents, _ := spec["agents"].([]interface{})
	for _, rawAgent := range rawAgents {
		agent, ok := rawAgent.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := agent["id"].(string)
		name, _ := agent["name"].(string)
		if id != "" && name != "" {
			names[id] = name
		}
	}
	return names
}

// pinGuildToApp pins every agent of a materialized app launch to its app
// version, gives kept agents their existing ids (keepIDs, by blueprint agent
// name) and writes the guild's app record. Bootstrap adds the route ids.
func pinGuildToApp(
	spec *protocol.GuildSpec,
	app *protocol.AppRef,
	rawNames map[string]string,
	keepIDs map[string]string,
	dependencyProfiles map[string][]string,
) error {
	rename := map[string]string{}
	// appIDs maps a kept id to the id this version names the agent by,
	// which its agent defaults use (guild.AppAgentIDsKey).
	appIDs := map[string]string{}
	record := &guildAppRecord{ID: app.ID, Version: app.Version, Agents: map[string]string{}}
	seen := map[string]bool{}
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		ref := *app
		agent.ForgeApp = &ref
		name := rawNames[agent.ID]
		if name == "" {
			name = agent.Name
		}
		if kept, ok := keepIDs[name]; ok && kept != "" && kept != agent.ID {
			rename[agent.ID] = kept
			appIDs[kept] = agent.ID
			agent.ID = kept
		}
		if seen[agent.ID] {
			return fmt.Errorf("two agents would share the id %q", agent.ID)
		}
		seen[agent.ID] = true
		record.Agents[name] = agent.ID
	}
	if len(rename) > 0 {
		for from, to := range rename {
			if profiles, ok := dependencyProfiles[from]; ok {
				delete(dependencyProfiles, from)
				dependencyProfiles[to] = profiles
			}
		}
		renameRouteAgents(spec.Routes, rename)
		guild.RenameDependencyLimits(spec, rename)
	}
	if spec.Properties == nil {
		spec.Properties = map[string]interface{}{}
	}
	spec.Properties[guild.AppRecordKey] = record.toProperty()
	if len(appIDs) > 0 {
		spec.Properties[guild.AppAgentIDsKey] = appIDs
	} else {
		delete(spec.Properties, guild.AppAgentIDsKey)
	}
	return nil
}

// renameRouteAgents points routes that name an agent by id at its new id.
func renameRouteAgents(routes *protocol.RoutingSlip, rename map[string]string) {
	if routes == nil {
		return
	}
	swap := func(tag *protocol.AgentTag) {
		if tag == nil || tag.ID == nil {
			return
		}
		if to, ok := rename[*tag.ID]; ok {
			value := to
			tag.ID = &value
		}
	}
	for i := range routes.Steps {
		step := &routes.Steps[i]
		swap(step.Agent)
		if step.OriginFilter != nil {
			swap(step.OriginFilter.OriginSender)
		}
		if step.Destination != nil {
			for j := range step.Destination.RecipientList {
				swap(&step.Destination.RecipientList[j])
			}
		}
	}
}

// resolveGuildApp returns the app record of a guild launched from an
// installed app, or nil when it wasn't. Guilds launched before the record
// existed get it here: their version comes from the blueprint they were
// launched from, their agents are matched by the stable ids launch gives
// blueprint agents, and their routes by the blueprint's positions. When the
// rows don't match, reason says why and the record is nil.
func resolveGuildApp(s store.Store, model *store.GuildModel) (record *guildAppRecord, reason string, err error) {
	if record := readGuildAppRecord(model.Properties); record != nil {
		return record, "", nil
	}
	blueprint, err := s.GetBlueprintForGuild(model.ID)
	if err != nil || blueprint == nil {
		return nil, "", nil
	}
	install := appInstallForBlueprint(s, blueprint.ID)
	if install == nil {
		return nil, "", nil
	}
	specMap := map[string]interface{}{}
	data, err := json.Marshal(blueprint.Spec)
	if err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal(data, &specMap); err != nil {
		return nil, "", err
	}
	assignStableBlueprintAgentIDs(blueprint, specMap)
	names := blueprintAgentNames(specMap)
	live := map[string]bool{}
	for _, agent := range model.Agents {
		if agent.Status != store.AgentStatusDeleted {
			live[agent.ID] = true
		}
	}
	record = &guildAppRecord{ID: install.AppID, Version: install.Version, Agents: map[string]string{}, Routes: []string{}}
	for id, name := range names {
		if !live[id] {
			return nil, "This chat's agents don't match the app's blueprint, so it can't be updated.", nil
		}
		record.Agents[name] = id
	}
	steps := 0
	if routes, ok := specMap["routes"].(map[string]interface{}); ok {
		if list, ok := routes["steps"].([]interface{}); ok {
			steps = len(list)
		}
	}
	for _, route := range model.Routes {
		if route.Position < steps && route.Status != store.RouteStatusDeleted {
			record.Routes = append(record.Routes, route.ID)
		}
	}
	if len(record.Routes) != steps {
		return nil, "This chat's routes don't match the app's blueprint, so it can't be updated.", nil
	}
	properties := store.JSONB{}
	for key, value := range model.Properties {
		properties[key] = value
	}
	properties[guild.AppRecordKey] = record.toProperty()
	if err := s.UpdateGuildProperties(model.ID, properties); err != nil {
		return nil, "", err
	}
	model.Properties = properties
	// Pin the matched agents too, so their next spawn uses this version.
	ref := record.ref()
	for i := range model.Agents {
		agent := &model.Agents[i]
		if _, ok := names[agent.ID]; !ok || len(agent.ForgeApp) > 0 {
			continue
		}
		pinned := *agent
		pinned.Guild = nil
		pinned.ForgeApp = store.JSONB{"id": ref.ID, "version": ref.Version}
		if err := s.UpdateAgent(&pinned); err != nil {
			return nil, "", err
		}
		agent.ForgeApp = pinned.ForgeApp
	}
	return record, "", nil
}
