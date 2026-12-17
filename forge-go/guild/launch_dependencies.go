package guild

import (
	"encoding/json"
	"fmt"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// DependencyChoicesProperty holds, in a launched guild spec's properties,
// the profiles chosen for its launch in the requirements step, by someone
// who may not set a default (dependency-defaults.md, "Launch"). The spec
// carries them so the preflight, its fingerprint and the launch read the same
// choices; a stored chat keeps the bindings they made.
const DependencyChoicesProperty = "forge_dependency_choices"

// DependencyLimitsProperty holds, in a launched guild spec's properties, what
// each launch field left unchanged allows the need it targets, by agent id
// and key: a default outside it is passed over (dependency-defaults.md,
// "Launch").
const DependencyLimitsProperty = "forge_dependency_limits"

// DependencyDefaultsOfProperty names, in a launched guild spec's
// properties, the person whose own defaults its needs are resolved with
// (agent-and-personal-defaults.md, "Whose defaults a resolution reads"):
// who launched it, which Forge sets from the request's identity, never from
// the spec it is given. Every launch records it, empty for a launch with no
// person (as for forge run), which reads everyone's defaults only. A stored
// chat keeps it, so a relaunch, an app update and agents the guild manager
// adds read its owner's. A chat stored before Forge recorded it is given
// its creator at Forge's first start after the upgrade
// (store's recordDependencyDefaultsOf), and one the guild manager creates
// records its creator.
const DependencyDefaultsOfProperty = store.DependencyDefaultsOfProperty

// SetDependencyDefaultsOf records whose own defaults a launch reads, empty
// for none.
func SetDependencyDefaultsOf(spec *protocol.GuildSpec, userID string) {
	setProperty(spec, DependencyDefaultsOfProperty, true, userID)
}

// DependencyDefaultsOf is the person whose own defaults a spec's needs are
// resolved with, or "".
func DependencyDefaultsOf(spec *protocol.GuildSpec) string {
	var userID string
	if !readProperty(spec, DependencyDefaultsOfProperty, &userID) {
		return ""
	}
	return userID
}

// withPersonalDefaults is the catalog with the own defaults of the person
// the spec names, for its app.
func withPersonalDefaults(catalog *dependencies.Catalog, spec *protocol.GuildSpec, db store.DependencyStore) (*dependencies.Catalog, error) {
	userID := DependencyDefaultsOf(spec)
	if userID == "" || catalog.OrgID == "" {
		return catalog, nil
	}
	rows, err := db.ListPersonalDefaults(catalog.OrgID, userID)
	if err != nil {
		return nil, fmt.Errorf("load personal dependency defaults: %w", err)
	}
	return catalog.WithPersonal(rows), nil
}

// DependencyChoice is a profile chosen for one launch, for every need of a
// key and type.
type DependencyChoice struct {
	Key          string `json:"key"`
	ProvidedType string `json:"provided_type"`
	ProfileID    string `json:"profile_id"`
}

// SetDependencyChoices records a launch's choices in its spec; none removes
// the property.
func SetDependencyChoices(spec *protocol.GuildSpec, choices []DependencyChoice) {
	setProperty(spec, DependencyChoicesProperty, len(choices) > 0, choices)
}

// SetDependencyLimits records, by agent id and key, the limits of a launch's
// fields left unchanged; none removes the property.
func SetDependencyLimits(spec *protocol.GuildSpec, limits map[string]map[string]dependencies.FieldLimit) {
	setProperty(spec, DependencyLimitsProperty, len(limits) > 0, limits)
}

// RenameDependencyLimits moves a spec's field limits to agents' new ids
// (from → to), as an update that keeps an agent's older id renames it.
func RenameDependencyLimits(spec *protocol.GuildSpec, rename map[string]string) {
	limits := dependencyLimits(spec)
	if len(limits) == 0 || len(rename) == 0 {
		return
	}
	moved := make(map[string]map[string]dependencies.FieldLimit, len(limits))
	for agentID, byKey := range limits {
		if to, ok := rename[agentID]; ok {
			agentID = to
		}
		moved[agentID] = byKey
	}
	SetDependencyLimits(spec, moved)
}

func setProperty(spec *protocol.GuildSpec, key string, set bool, value interface{}) {
	if !set {
		if spec.Properties != nil {
			delete(spec.Properties, key)
		}
		return
	}
	if spec.Properties == nil {
		spec.Properties = map[string]interface{}{}
	}
	spec.Properties[key] = value
}

// dependencyChoices reads a spec's launch choices by dependencies.ChoiceKey.
func dependencyChoices(spec *protocol.GuildSpec) map[string]string {
	var choices []DependencyChoice
	if !readProperty(spec, DependencyChoicesProperty, &choices) {
		return nil
	}
	out := make(map[string]string, len(choices))
	for _, choice := range choices {
		if choice.Key != "" && choice.ProfileID != "" {
			out[dependencies.ChoiceKey(choice.Key, choice.ProvidedType)] = choice.ProfileID
		}
	}
	return out
}

// dependencyLimits reads a spec's field limits by agent id and key.
func dependencyLimits(spec *protocol.GuildSpec) map[string]map[string]dependencies.FieldLimit {
	var limits map[string]map[string]dependencies.FieldLimit
	if !readProperty(spec, DependencyLimitsProperty, &limits) {
		return nil
	}
	return limits
}

// readProperty decodes a property, which a stored spec holds as decoded
// JSON, into out.
func readProperty(spec *protocol.GuildSpec, key string, out interface{}) bool {
	raw, ok := spec.Properties[key]
	if !ok || raw == nil {
		return false
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, out) == nil
}
