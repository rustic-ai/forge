package cli

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// RunBinding is a need bound for one local run, and what was chosen for it.
type RunBinding struct {
	Need           registry.Need
	Implementation string
	Profile        string
}

// PlanRunBindings chooses, for each typed need of spec's agents that bound
// doesn't already bind (by key), a built-in implementation of its type: the
// preferred one when preferred names an implementation for the key, else
// the only implementation that fits. It refuses a need several
// implementations fit when none is preferred, and one none fits.
func PlanRunBindings(spec *protocol.GuildSpec, reg *registry.Registry, impls []*dependencies.Implementation, preferred map[string]string, bound map[string]bool) ([]RunBinding, error) {
	needs, err := specNeeds(spec, reg)
	if err != nil {
		return nil, err
	}
	var plan []RunBinding
	var problems []string
	for _, need := range needs {
		if bound[need.Key] {
			continue
		}
		impl, err := chooseImplementation(need, impls, preferred[need.Key])
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		plan = append(plan, RunBinding{Need: need, Implementation: impl.ID, Profile: runProfileID(impl)})
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return plan, nil
}

// specNeeds lists the typed needs of a spec's agents, merged by key.
func specNeeds(spec *protocol.GuildSpec, reg *registry.Registry) ([]registry.Need, error) {
	var lists [][]registry.Need
	for i := range spec.Agents {
		entry, err := reg.LookupAgent(&spec.Agents[i])
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", spec.Agents[i].Name, err)
		}
		lists = append(lists, entry.Needs)
	}
	return registry.MergeNeeds(lists...)
}

func chooseImplementation(need registry.Need, impls []*dependencies.Implementation, preferred string) (*dependencies.Implementation, error) {
	var fits []*dependencies.Implementation
	for _, impl := range impls {
		if impl.ProvidedType == need.Type && registry.HasCapabilities(impl.Capabilities, need.Capabilities) {
			fits = append(fits, impl)
		}
	}
	sort.Slice(fits, func(i, j int) bool { return fits[i].ID < fits[j].ID })
	for _, impl := range fits {
		if preferred != "" && impl.ID == preferred {
			return impl, nil
		}
	}
	switch len(fits) {
	case 0:
		return nil, fmt.Errorf("no built-in implementation provides %s for need %q", need.Type, need.Key)
	case 1:
		return fits[0], nil
	}
	ids := make([]string, 0, len(fits))
	for _, impl := range fits {
		ids = append(ids, impl.ID)
	}
	return nil, fmt.Errorf("need %q (%s) fits several implementations (%s) and none is preferred; bind it before the run", need.Key, need.Type, strings.Join(ids, ", "))
}

// runProfileID is the profile a run sets up from an implementation: its
// first preset's, else one named after the implementation.
func runProfileID(impl *dependencies.Implementation) string {
	if len(impl.Presets) > 0 {
		return impl.Presets[0].ProfileID(impl.ID)
	}
	return impl.ID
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
	impls, err := dependencies.LoadDir(r.config.ImplementationsDir)
	if err != nil {
		return nil, fmt.Errorf("read built-in implementations: %w", err)
	}
	org := "?organization_id=" + url.QueryEscape(r.config.OrgID)
	var existing []struct {
		Level string `json:"level"`
		Key   string `json:"key"`
	}
	if err := r.doJSON("GET", r.rusticBase+"/catalog/dependency-bindings"+org, nil, &existing); err != nil {
		return nil, fmt.Errorf("read the organization's bindings: %w", err)
	}
	bound := map[string]bool{}
	for _, binding := range existing {
		if binding.Level == "org" {
			bound[binding.Key] = true
		}
	}
	plan, err := PlanRunBindings(spec, reg, impls, preferred, bound)
	if err != nil {
		return nil, err
	}
	for _, binding := range plan {
		profile := map[string]any{"implementation_id": binding.Implementation, "display_name": binding.Profile}
		for _, impl := range impls {
			if impl.ID == binding.Implementation && len(impl.Presets) > 0 {
				profile["preset"] = binding.Profile
			}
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
