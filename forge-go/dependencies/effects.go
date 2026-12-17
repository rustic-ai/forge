package dependencies

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Effects across versions (effect-consent.md, "Effects across versions").
//
// A profile pins an implementation version, and moving it is an explicit
// admin action, so evaluating the pinned version's own effects would leave
// every existing install unasked. The evaluator always uses the id's newest
// declaration: the highest version stored for the organization (its own and
// the built-in ones) that this Forge can read. Every server reads the same
// database, so every replica gets the same answer.

// ResolverClassAliases maps a module-path variant of a resolver class, as
// stored guilds name some, to the class the catalog's implementation names.
// Listed from the resolver classes stored guilds use (Studio's databases,
// Forge's and rustic-ai's guild specs and tests) against the catalog
// (rustic-apps' implementations): every other class stored guilds use is the
// catalog's own, or one no implementation has (UniDBResolver,
// VertexAIEmbeddingsResolver), which unknown_resolver handles.
var ResolverClassAliases = map[string]string{
	// The class lives in filesystem/filesystem.py and is exported from the
	// package; older specs name the module.
	"rustic_ai.core.guild.agent_ext.depends.filesystem.filesystem.FileSystemResolver": "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
	// Exported from the package; the catalog names its module.
	"rustic_ai.uniko_agent.UnikoResolver": "rustic_ai.uniko_agent.resolver.UnikoResolver",
}

// NormalizeResolverClass returns the catalog's name for a resolver class: its
// alias's target, else the class itself.
func NormalizeResolverClass(className string) string {
	className = strings.TrimSpace(className)
	if target, ok := ResolverClassAliases[className]; ok {
		return target
	}
	return className
}

// ClassName is the last segment of a qualified class name.
func ClassName(qualified string) string {
	qualified = strings.TrimSpace(qualified)
	if i := strings.LastIndex(qualified, "."); i >= 0 {
		return qualified[i+1:]
	}
	return qualified
}

func (c *Catalog) addClass(className, id string) {
	key := NormalizeResolverClass(className)
	if !containsString(c.classIDs[key], id) {
		c.classIDs[key] = append(c.classIDs[key], id)
		sort.Strings(c.classIDs[key])
	}
}

// ImplementationsWithClass lists the ids of the implementations the
// organization sees whose resolver class is className, normalized.
func (c *Catalog) ImplementationsWithClass(className string) []string {
	return append([]string(nil), c.classIDs[NormalizeResolverClass(className)]...)
}

// ImplementationsNamedLike lists the ids of the implementations whose class's
// last segment (its class name) is the same as className's.
func (c *Catalog) ImplementationsNamedLike(className string) []string {
	name := ClassName(className)
	var out []string
	for class, ids := range c.classIDs {
		if ClassName(class) != name {
			continue
		}
		for _, id := range ids {
			if !containsString(out, id) {
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Newest returns an implementation id's newest version this Forge can read,
// or nil when it has none.
func (c *Catalog) Newest(id string) *Implementation {
	var newest *Implementation
	for _, impl := range c.Implementations {
		if impl.ID != id {
			continue
		}
		if newest == nil || version.CompareVersions(impl.Version, newest.Version) > 0 {
			newest = impl
		}
	}
	return newest
}

// Version returns one readable version of an implementation, or nil.
func (c *Catalog) Version(id, ver string) *Implementation {
	return c.Implementations[implementationKey(id, ver)]
}

// DroppedEffects lists the effect ids older declares that impl doesn't
// cover: declares with the same id, applying wherever and whenever the older
// one does (EffectsBeyond).
func DroppedEffects(older []registry.Effect, impl *Implementation) []string {
	return EffectsBeyond(older, impl.Effects)
}

// EffectsBeyond lists the ids of the effects in effects that newest doesn't
// cover. An effect is covered by one of newest's with the same id that
// applies under every condition it does: everywhere, or in the same
// deployment, and with conditions (when) that are a subset of its own.
func EffectsBeyond(effects, newest []registry.Effect) []string {
	var beyond []string
	for _, effect := range effects {
		covered := false
		for _, candidate := range newest {
			if candidate.ID == effect.ID && (candidate.Where == "" || candidate.Where == effect.Where) && whenWithin(candidate.When, effect.When) {
				covered = true
				break
			}
		}
		if !covered && !containsString(beyond, effect.ID) {
			beyond = append(beyond, effect.ID)
		}
	}
	sort.Strings(beyond)
	return beyond
}

// whenWithin reports whether every condition in narrow is one of wide's: an
// effect with narrow applies whenever one with wide does.
func whenWithin(narrow, wide map[string]interface{}) bool {
	for key, value := range narrow {
		other, ok := wide[key]
		if !ok || !reflect.DeepEqual(normalizeWhen(value), normalizeWhen(other)) {
			return false
		}
	}
	return true
}

// normalizeWhen makes a when value comparable whether it came from YAML or
// JSON: numbers as float64.
func normalizeWhen(value interface{}) interface{} {
	switch v := value.(type) {
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case float32:
		return float64(v)
	case uint64:
		return float64(v)
	}
	return value
}

// EffectDropError refuses a new implementation version that lacks an effect
// an older stored version of the same id declares.
type EffectDropError struct {
	ID, Version, OlderVersion string
	Effects                   []string
}

func (e *EffectDropError) Error() string {
	return fmt.Sprintf("implementation %s %s drops effect %s, which version %s declares; an effect is retired by a Forge release that lists it, not by a new version that omits it",
		e.ID, e.Version, strings.Join(e.Effects, ", "), e.OlderVersion)
}

// CheckEffectsKept refuses impl, a version about to be stored for orgID ("" for
// a built-in), when its effects, or the conditions under which they apply, go
// beyond those of the newest stored version of the same id that the
// organization sees (its own and the built-in ones), in either order
// (implementation-version-per-launch.md, "Effects and consent"): a newer
// version must cover every older one's effects, and an older one may not
// declare what the newest doesn't. A stored row whose effects can't be
// decoded is skipped: the evaluator fails closed on it anyway.
func CheckEffectsKept(db store.DependencyStore, orgID string, impl *Implementation) error {
	rows, err := db.ListOrgDependencyImplementations(orgID, "")
	if err != nil {
		return fmt.Errorf("read implementation %s: %w", impl.ID, err)
	}
	type stored struct {
		version string
		effects []registry.Effect
	}
	var others []stored
	var newest *stored
	for i := range rows {
		row := &rows[i]
		if row.ID != impl.ID || version.CompareVersions(row.Version, impl.Version) == 0 {
			continue
		}
		var effects []registry.Effect
		if len(row.Effects) > 0 && string(row.Effects) != "null" {
			if json.Unmarshal(row.Effects, &effects) != nil {
				continue
			}
		}
		others = append(others, stored{version: row.Version, effects: effects})
	}
	for i := range others {
		if version.CompareVersions(others[i].version, impl.Version) > 0 &&
			(newest == nil || version.CompareVersions(others[i].version, newest.version) > 0) {
			newest = &others[i]
		}
	}
	if newest != nil {
		// impl is older than a stored version: it may declare nothing the
		// newest doesn't.
		if beyond := EffectsBeyond(impl.Effects, newest.effects); len(beyond) > 0 {
			return &EffectDropError{ID: impl.ID, Version: newest.version, OlderVersion: impl.Version, Effects: beyond}
		}
		return nil
	}
	sort.Slice(others, func(i, j int) bool { return version.CompareVersions(others[i].version, others[j].version) < 0 })
	for _, older := range others {
		if dropped := EffectsBeyond(older.effects, impl.Effects); len(dropped) > 0 {
			return &EffectDropError{ID: impl.ID, Version: impl.Version, OlderVersion: older.version, Effects: dropped}
		}
	}
	return nil
}
