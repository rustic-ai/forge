package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Effects (effect-consent.md, "The declaration").
//
// Whatever an app's agents do outside the chat window is declared by whoever
// causes it: a dependency implementation (its entry's effects) or an agent
// class (rustic_effects on the class, written on its registry entry at pack).
// Forge refuses to start an agent with an effect its guild's owner hasn't
// agreed to.

// Effect kinds. A new kind is added when an app needs one, as a Forge release
// with its wording reviewed: Validate refuses an unknown kind.
const (
	// EffectOpensWindow is a window outside Studio.
	EffectOpensWindow = "opens-window"
	// EffectBrowserProfile is browser state kept between chats.
	EffectBrowserProfile = "browser-profile"
)

// EffectKinds lists the kinds this Forge knows, in order.
var EffectKinds = []string{EffectOpensWindow, EffectBrowserProfile}

// Where an effect happens: only under desktop Forge, only under hosted Forge,
// or (empty) under both.
const (
	EffectWhereDesktop = "desktop"
	EffectWhereHosted  = "hosted"
)

// Effect is one declared effect: its kind (ID), one sentence for the user
// (Summary), the property values that switch it on (When, all must match) and
// where it happens (Where).
type Effect struct {
	ID      string                 `yaml:"id" json:"id"`
	Summary string                 `yaml:"summary" json:"summary"`
	When    map[string]interface{} `yaml:"when,omitempty" json:"when,omitempty"`
	Where   string                 `yaml:"where,omitempty" json:"where,omitempty"`
}

// KnownEffectKind reports whether this Forge knows an effect kind.
func KnownEffectKind(id string) bool {
	for _, kind := range EffectKinds {
		if kind == id {
			return true
		}
	}
	return false
}

// ValidateEffects checks a list of effects: a known kind, a summary, where
// desktop, hosted or empty, scalar when values, and each (id, where) once. It
// returns the problems found, empty when there are none.
func ValidateEffects(effects []Effect) []string {
	var problems []string
	seen := map[string]bool{}
	for i, effect := range effects {
		id := strings.TrimSpace(effect.ID)
		switch {
		case id == "":
			problems = append(problems, fmt.Sprintf("effects[%d].id is required", i))
		case !KnownEffectKind(id):
			problems = append(problems, fmt.Sprintf("effects[%d].id %q is not an effect kind this Forge knows (%s)", i, effect.ID, strings.Join(EffectKinds, ", ")))
		}
		if strings.TrimSpace(effect.Summary) == "" {
			problems = append(problems, fmt.Sprintf("effects[%d].summary is required", i))
		}
		switch effect.Where {
		case "", EffectWhereDesktop, EffectWhereHosted:
		default:
			problems = append(problems, fmt.Sprintf("effects[%d].where %q must be desktop or hosted, or left out", i, effect.Where))
		}
		for _, name := range sortedKeys(effect.When) {
			if !scalarValue(effect.When[name]) {
				problems = append(problems, fmt.Sprintf("effects[%d].when.%s must be a string, number, boolean or null", i, name))
			}
		}
		key := id + "\x00" + effect.Where
		if id != "" && seen[key] {
			where := effect.Where
			if where == "" {
				where = "everywhere"
			}
			problems = append(problems, fmt.Sprintf("effects declare %q for %s more than once", id, where))
		}
		seen[key] = true
	}
	return problems
}

func scalarValue(value interface{}) bool {
	switch value.(type) {
	case nil, string, bool, int, int64, float64, float32, uint64, json.Number:
		return true
	}
	return false
}

func sortedKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// DeclarationSHA256 hashes what an agreement covers: the effect's id, where
// and summary. It tells a desktop wording from a hosted one and a changed
// wording from the old; when doesn't count, so a declaration that changes only
// when it applies needs no new agreement.
func (e Effect) DeclarationSHA256() string {
	data, _ := json.Marshal([]string{strings.TrimSpace(e.ID), e.Where, strings.TrimSpace(e.Summary)})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// AppliesTo reports whether the effect is declared for a deployment
// ("desktop" or "hosted"): its where is that deployment's, or empty.
func (e Effect) AppliesTo(deployment string) bool {
	return e.Where == "" || e.Where == deployment
}

// Matches reports whether the effect's when holds for properties: every
// property it names has that value, where an unset property takes
// defaultOf's value (the schema's default; ok false when it has none).
// Values compare as JSON does, so 1 and 1.0 are the same and a boolean is
// never the string "false".
func (e Effect) Matches(properties map[string]interface{}, defaultOf func(name string) (interface{}, bool)) bool {
	for name, want := range e.When {
		value, set := properties[name]
		if !set && defaultOf != nil {
			value, _ = defaultOf(name)
		}
		if !sameJSONValue(value, want) {
			return false
		}
	}
	return true
}

func sameJSONValue(a, b interface{}) bool {
	normal := func(v interface{}) interface{} {
		data, err := json.Marshal(v)
		if err != nil {
			return v
		}
		var out interface{}
		if json.Unmarshal(data, &out) != nil {
			return v
		}
		return out
	}
	return reflect.DeepEqual(normal(a), normal(b))
}

// EffectIDs lists the distinct ids of effects, sorted.
func EffectIDs(effects []Effect) []string {
	seen := map[string]bool{}
	var out []string
	for _, effect := range effects {
		if !seen[effect.ID] {
			seen[effect.ID] = true
			out = append(out, effect.ID)
		}
	}
	sort.Strings(out)
	return out
}

// SameEffects reports whether two declarations say the same, in any order.
func SameEffects(a, b []Effect) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(e Effect) string {
		data, _ := json.Marshal(e)
		var normal interface{}
		_ = json.Unmarshal(data, &normal)
		out, _ := json.Marshal(normal)
		return string(out)
	}
	left := make([]string, len(a))
	right := make([]string, len(b))
	for i := range a {
		left[i], right[i] = key(a[i]), key(b[i])
	}
	sort.Strings(left)
	sort.Strings(right)
	return reflect.DeepEqual(left, right)
}

// Source kinds of an effect: who declares it, and what an agreement names.
const (
	EffectSourceImplementation = "implementation"
	EffectSourceAgent          = "agent"
)

// PlatformEffectSourcePrefix starts the source id of a class in Forge's
// platform registry: "platform:" and the class.
const PlatformEffectSourcePrefix = "platform:"

// AgentEffectSourceID is the source id of an agent class's effects: the app
// id and the class ("<app id>:<class>"), or "platform:" and the class for a
// class no installed app defines. The same class in several apps is asked
// separately: each app decides to run it.
func AgentEffectSourceID(appID, className string) string {
	if strings.TrimSpace(appID) == "" {
		return PlatformEffectSourcePrefix + className
	}
	return appID + ":" + className
}

// EffectsFor returns an agent class's effects as an app version runs it, and
// their source id (effect-consent.md, "An agent's effects"): a platform
// class's own entry's; else the app version's own entry's, when it carries
// any; else the host file's class_effects for the class. An override never
// changes them, since it replaces how a class runs, not what it does.
// installed is false when the agent belongs to an app version this machine
// has no copy of: the caller then reads the version's entry elsewhere (the
// database) and passes it to EffectsFromEntry.
func (r *Registry) EffectsFor(className string, app *protocol.AppRef) (effects []Effect, sourceID string, installed bool) {
	r.reloadIfStale()
	r.mu.RLock()
	defer r.mu.RUnlock()
	if entry, ok := r.host[className]; ok && IsPlatformClass(className) {
		return append([]Effect(nil), entry.Effects...), AgentEffectSourceID("", className), true
	}
	if app == nil || app.ID == "" {
		return append([]Effect(nil), r.classEffects[className]...), AgentEffectSourceID("", className), true
	}
	own, versionInstalled := r.versions[app.ID+"@"+app.Version]
	if !versionInstalled {
		return nil, AgentEffectSourceID(app.ID, className), false
	}
	return r.effectsOr(own[className].Effects, className), AgentEffectSourceID(app.ID, className), true
}

// EffectsFromEntry is EffectsFor for an app version's own entry read
// elsewhere: its effects, else the host file's class_effects for the class.
// entry may be nil when the version has none for the class.
func (r *Registry) EffectsFromEntry(className string, appID string, entry *AgentRegistryEntry) ([]Effect, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var own []Effect
	if entry != nil {
		own = entry.Effects
	}
	return r.effectsOr(own, className), AgentEffectSourceID(appID, className)
}

// ClassEffects returns the host file's class_effects for a class.
func (r *Registry) ClassEffects(className string) []Effect {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Effect(nil), r.classEffects[className]...)
}

// effectsOr is own when it declares any, else the class's class_effects. The
// caller holds r.mu.
func (r *Registry) effectsOr(own []Effect, className string) []Effect {
	if len(own) > 0 {
		return append([]Effect(nil), own...)
	}
	return append([]Effect(nil), r.classEffects[className]...)
}
