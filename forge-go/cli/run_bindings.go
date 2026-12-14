package cli

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// RunBinding is a need bound for one local run, and what was chosen for it.
type RunBinding struct {
	Need           registry.Need
	Implementation string
	// Preset is the implementation's preset the profile is made from, if
	// any; Profile is the profile's id.
	Preset  string
	Profile string
}

// BindingID names a binding by its key and type: an organization binds one
// profile to each pair, so two agents may use one key for two types.
func BindingID(key, providedType string) string { return key + "\x00" + providedType }

// PlanRunBindings chooses, for each typed need of spec's agents that bound
// doesn't already bind (by key and type), a built-in implementation of its
// type: the preferred one when preferred names an implementation for the
// key, else the only implementation that fits. The needs of a chosen
// implementation's resolver are bound the same way, unless optional. It
// refuses a need several implementations fit when none is preferred, and
// one none fits.
func PlanRunBindings(spec *protocol.GuildSpec, reg *registry.Registry, impls []*dependencies.Implementation, preferred map[string]string, bound map[string]bool) ([]RunBinding, error) {
	needs, err := specNeeds(spec, reg)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, need := range needs {
		seen[BindingID(need.Key, need.Type)] = true
	}
	var plan []RunBinding
	var problems []string
	for i := 0; i < len(needs); i++ {
		need := needs[i]
		if bound[BindingID(need.Key, need.Type)] {
			continue
		}
		choice, err := chooseImplementation(need, impls, preferred[need.Key])
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		binding := RunBinding{Need: need, Implementation: choice.impl.ID, Profile: choice.impl.ID}
		var properties map[string]interface{}
		if choice.preset != nil {
			binding.Preset = choice.preset.ProfileID(choice.impl.ID)
			binding.Profile = binding.Preset
			properties = choice.preset.Properties
		}
		plan = append(plan, binding)
		for _, child := range choice.impl.Needs {
			if child.Optional {
				continue
			}
			key := child.Key
			if child.KeyFromProperty != "" {
				raw, set := properties[child.KeyFromProperty]
				key, _ = raw.(string)
				if !set || raw == nil {
					key = choice.impl.PropertyDefault(child.KeyFromProperty)
				}
				if strings.TrimSpace(key) == "" {
					problems = append(problems, fmt.Sprintf("implementation %s names its %s dependency in property %q, which its preset leaves empty",
						choice.impl.ID, child.Type, child.KeyFromProperty))
					continue
				}
			}
			id := BindingID(key, child.Type)
			if seen[id] {
				continue
			}
			seen[id] = true
			needs = append(needs, registry.Need{Key: key, Type: child.Type, Scopes: []string{registry.ScopeGuild}})
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return plan, nil
}

// specNeeds lists the typed needs of a spec's agents, one per key and type,
// sorted. Agents using one key for two types each get their own need, as
// the server binds them.
func specNeeds(spec *protocol.GuildSpec, reg *registry.Registry) ([]registry.Need, error) {
	byID := map[string][][]registry.Need{}
	for i := range spec.Agents {
		entry, err := reg.LookupAgent(&spec.Agents[i])
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", spec.Agents[i].Name, err)
		}
		for _, need := range entry.Needs {
			id := BindingID(need.Key, need.Type)
			byID[id] = append(byID[id], []registry.Need{need})
		}
	}
	out := make([]registry.Need, 0, len(byID))
	for _, lists := range byID {
		merged, err := registry.MergeNeeds(lists...)
		if err != nil {
			return nil, err
		}
		out = append(out, merged...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Type < out[j].Type
	})
	return out, nil
}

// runChoice is an implementation chosen for a need, and the preset its
// profile is made from (nil when it has none).
type runChoice struct {
	impl   *dependencies.Implementation
	preset *dependencies.Preset
}

// fit is the implementation's first preset whose profile would have the
// need's capabilities (the implementation's and the preset's), or the
// implementation alone when it has no presets.
func fit(need registry.Need, impl *dependencies.Implementation) (runChoice, bool) {
	if impl.ProvidedType != need.Type {
		return runChoice{}, false
	}
	if len(impl.Presets) == 0 {
		return runChoice{impl: impl}, registry.HasCapabilities(impl.Capabilities, need.Capabilities)
	}
	for i := range impl.Presets {
		preset := &impl.Presets[i]
		capabilities := append(append([]string(nil), impl.Capabilities...), preset.Capabilities...)
		if registry.HasCapabilities(capabilities, need.Capabilities) {
			return runChoice{impl: impl, preset: preset}, true
		}
	}
	return runChoice{}, false
}

func chooseImplementation(need registry.Need, impls []*dependencies.Implementation, preferred string) (runChoice, error) {
	var fits []runChoice
	for _, impl := range newestVersions(impls) {
		if choice, ok := fit(need, impl); ok {
			fits = append(fits, choice)
		}
	}
	sort.Slice(fits, func(i, j int) bool { return fits[i].impl.ID < fits[j].impl.ID })
	for _, choice := range fits {
		if preferred != "" && choice.impl.ID == preferred {
			return choice, nil
		}
	}
	switch len(fits) {
	case 0:
		return runChoice{}, fmt.Errorf("no built-in implementation provides %s for need %q", need.Type, need.Key)
	case 1:
		return fits[0], nil
	}
	ids := make([]string, 0, len(fits))
	for _, choice := range fits {
		ids = append(ids, choice.impl.ID)
	}
	return runChoice{}, fmt.Errorf("need %q (%s) fits several implementations (%s) and none is preferred; bind it before the run", need.Key, need.Type, strings.Join(ids, ", "))
}

// newestVersions keeps each implementation id's newest version: a folder
// may hold several versions of one implementation, and a profile made for a
// run names the newest. The server then binds each agent to the version that
// fits its lock, as for any launch.
func newestVersions(impls []*dependencies.Implementation) []*dependencies.Implementation {
	newest := map[string]*dependencies.Implementation{}
	var order []string
	for _, impl := range impls {
		current, seen := newest[impl.ID]
		if !seen {
			order = append(order, impl.ID)
		}
		if !seen || version.CompareVersions(impl.Version, current.Version) > 0 {
			newest[impl.ID] = impl
		}
	}
	out := make([]*dependencies.Implementation, 0, len(order))
	for _, id := range order {
		out = append(out, newest[id])
	}
	return out
}

// bindNeedsForRun binds every need of spec that the run's organization
// hasn't bound to a built-in implementation's preset, as the organization's
// default in this run's own store, and says what it chose.
func (r *GuildRuntime) bindNeedsForRun(spec *protocol.GuildSpec, preferred map[string]string) ([]RunBinding, error) {
	reg, err := registry.Load(r.config.AgentRegistry, nil)
	if err != nil {
		return nil, fmt.Errorf("load agent registry: %w", err)
	}
	if needs, err := specNeeds(spec, reg); err != nil || len(needs) == 0 {
		return nil, err
	}
	if strings.TrimSpace(r.config.ImplementationsDir) == "" {
		return nil, fmt.Errorf("the guild's agents have dependencies to bind: name a folder of dependency implementations with --implementations-dir or FORGE_IMPLEMENTATIONS_DIR")
	}
	impls, err := dependencies.LoadDir(r.config.ImplementationsDir)
	if err != nil {
		return nil, fmt.Errorf("read built-in implementations: %w", err)
	}
	org := "?organization_id=" + url.QueryEscape(r.config.OrgID)
	var existing []struct {
		Level        string `json:"level"`
		Key          string `json:"key"`
		ProvidedType string `json:"provided_type"`
	}
	if err := r.doJSON("GET", r.rusticBase+"/catalog/dependency-bindings"+org, nil, &existing); err != nil {
		return nil, fmt.Errorf("read the organization's bindings: %w", err)
	}
	bound := map[string]bool{}
	for _, binding := range existing {
		if binding.Level == "org" {
			bound[BindingID(binding.Key, binding.ProvidedType)] = true
		}
	}
	plan, err := PlanRunBindings(spec, reg, impls, preferred, bound)
	if err != nil {
		return nil, err
	}
	for _, binding := range plan {
		profile := map[string]any{"implementation_id": binding.Implementation, "display_name": binding.Profile}
		if binding.Preset != "" {
			profile["preset"] = binding.Preset
		}
		if err := r.doJSON("PUT", r.rusticBase+"/catalog/dependency-profiles/"+url.PathEscape(binding.Profile)+org, profile, nil); err != nil {
			return nil, fmt.Errorf("set up profile %s: %w", binding.Profile, err)
		}
		request := map[string]any{"level": "org", "key": binding.Need.Key, "provided_type": binding.Need.Type, "profile_id": binding.Profile}
		if err := r.doJSON("PUT", r.rusticBase+"/catalog/dependency-bindings"+org, request, nil); err != nil {
			return nil, fmt.Errorf("bind %s: %w", binding.Need.Key, err)
		}
	}
	return plan, nil
}
