package api

import (
	"encoding/json"
	"log/slog"
	"sort"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Effects of an app's own agents (effect-consent.md, "Effects of an app's
// own agents"): the install and update review shows each agent's effects,
// and installing records the agreements, scope org for an organization
// admin and scope user for anyone else.

// AppAgentEffect is one effect of an app's agents, as the install review
// shows it.
type AppAgentEffect struct {
	ID                string                 `json:"id"`
	Summary           string                 `json:"summary"`
	Where             string                 `json:"where,omitempty"`
	When              map[string]interface{} `json:"when,omitempty"`
	DeclarationSHA256 string                 `json:"declaration_sha256"`
	// SourceKind is always agent; SourceID is "<app id>:<class>", or
	// "platform:<class>" for a platform class.
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
	ClassName  string `json:"class_name"`
	// AgentNames are the blueprint's agents of the class.
	AgentNames []string `json:"agent_names"`
	// Agreed is whether an agreement covers the installer already.
	Agreed bool `json:"agreed"`
	// Unavailable is a desktop-only effect on hosted Forge: no agreement
	// allows it, and a launch is refused.
	Unavailable bool `json:"unavailable,omitempty"`
}

// effectInstaller is who reviews or installs a package: their agreements
// count as given, and installing records theirs.
type effectInstaller struct {
	userID   string
	orgAdmin bool
}

// agreementScope is the scope installing records: org for an organization
// admin, user for anyone else.
func (i effectInstaller) agreementScope() string {
	if i.orgAdmin {
		return store.EffectScopeOrg
	}
	return store.EffectScopeUser
}

// packageEffects lists the effects of pkg's blueprint agents switched on for
// this deployment: each class's effects from the package's own entry (else
// the platform's class_effects), a platform class's from the host file.
func (s *Server) packageEffects(pkg *app.Package, orgID string, who effectInstaller) ([]AppAgentEffect, error) {
	out := []AppAgentEffect{}
	reg, err := s.agentRegistry()
	if err != nil || reg == nil {
		return out, err
	}
	var spec protocol.GuildSpec
	raw, err := json.Marshal(pkg.Blueprint.Spec)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return out, nil
	}
	entries := map[string]registry.AgentRegistryEntry{}
	if list, err := pkg.RegistryEntries(); err == nil {
		for _, entry := range list {
			if !registry.IsPlatformClass(entry.ClassName) {
				entries[entry.ClassName] = entry
			}
		}
	}
	catalog, _ := pkg.CatalogAgents()
	schemaOf := func(className string) map[string]interface{} {
		var doc struct {
			Schema map[string]interface{} `json:"agent_props_schema"`
		}
		if data, ok := catalog[className]; ok && json.Unmarshal(data, &doc) == nil {
			return doc.Schema
		}
		return nil
	}
	index := map[string]int{}
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		var effects []registry.Effect
		var sourceID string
		if entry, ok := entries[agent.ClassName]; ok {
			effects, sourceID = reg.EffectsFromEntry(agent.ClassName, pkg.Manifest.ID, &entry)
		} else {
			effects, sourceID, _ = reg.EffectsFor(agent.ClassName, nil)
		}
		if len(effects) == 0 {
			continue
		}
		schema := schemaOf(agent.ClassName)
		defaultOf := func(name string) (interface{}, bool) { return dependencies.SchemaPropertyDefault(schema, name) }
		for _, effect := range guild.DeployedEffects(effects, agent.Properties, defaultOf, string(s.Deployment())) {
			declaration := effect.DeclarationSHA256()
			key := sourceID + "\x00" + effect.ID + "\x00" + declaration
			name := agent.Name
			if name == "" {
				name = agent.ID
			}
			if at, ok := index[key]; ok {
				if !containsString(out[at].AgentNames, name) {
					out[at].AgentNames = append(out[at].AgentNames, name)
				}
				continue
			}
			index[key] = len(out)
			out = append(out, AppAgentEffect{
				ID: effect.ID, Summary: effect.Summary, Where: effect.Where, When: effect.When, DeclarationSHA256: declaration,
				SourceKind: registry.EffectSourceAgent, SourceID: sourceID, ClassName: agent.ClassName,
				AgentNames: []string{name}, Unavailable: effect.Unavailable,
			})
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	agreements, err := s.store.ListActiveEffectAgreements(orgID, who.userID)
	if err != nil {
		return out, err
	}
	for i := range out {
		effect := guild.GuildEffect{SourceKind: out[i].SourceKind, SourceID: out[i].SourceID, Declaration: out[i].DeclarationSHA256}
		effect.Effect.ID = out[i].ID
		out[i].Agreed = !out[i].Unavailable && coveringAgreement(effect, agreements, who.userID) != nil
		sort.Strings(out[i].AgentNames)
	}
	return out, nil
}

// effectsToAgree are the effects an install would record: switched on, not
// unavailable and not agreed yet.
func effectsToAgree(effects []AppAgentEffect) []AppAgentEffect {
	out := []AppAgentEffect{}
	for _, effect := range effects {
		if !effect.Agreed && !effect.Unavailable {
			out = append(out, effect)
		}
	}
	return out
}

// recordInstallAgreements records the agreements to the effects the install
// review showed. An agreement that fails to record is logged: the launch
// asks for it.
func (s *Server) recordInstallAgreements(effects []AppAgentEffect, orgID string, who effectInstaller) {
	if who.userID == "" || orgID == "" {
		return
	}
	for _, effect := range effectsToAgree(effects) {
		agreement := &store.DependencyEffectAgreement{
			OrgID: orgID, Scope: who.agreementScope(), SourceKind: effect.SourceKind, SourceID: effect.SourceID,
			EffectID: effect.ID, DeclarationSHA256: effect.DeclarationSHA256, AgreedBy: who.userID,
		}
		if agreement.Scope == store.EffectScopeUser {
			agreement.UserID = who.userID
		}
		if _, _, err := s.store.RecordEffectAgreement(agreement); err != nil {
			slog.Warn("could not record an install's agreement", "source_id", effect.SourceID, "effect_id", effect.ID, "error", err)
		}
	}
}
