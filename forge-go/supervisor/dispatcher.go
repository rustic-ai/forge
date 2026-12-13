package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/helper/logging"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

type DispatchingSupervisor struct {
	nodeDefault   string
	nodeTransport string
	processSup    AgentSupervisor
	dockerSup     AgentSupervisor
	bwrapSup      AgentSupervisor

	mu        sync.RWMutex
	ownership map[string]AgentSupervisor
}

func NewDispatchingSupervisor(
	nodeDefault string,
	nodeTransport string,
	process AgentSupervisor,
	docker AgentSupervisor,
	bwrap AgentSupervisor,
) *DispatchingSupervisor {
	return &DispatchingSupervisor{
		nodeDefault:   nodeDefault,
		nodeTransport: nodeTransport,
		processSup:    process,
		dockerSup:     docker,
		bwrapSup:      bwrap,
		ownership:     make(map[string]AgentSupervisor),
	}
}

func hasSupervisor(sup AgentSupervisor) bool {
	if sup == nil {
		return false
	}

	value := reflect.ValueOf(sup)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !value.IsNil()
	default:
		return true
	}
}

func (d *DispatchingSupervisor) selectSupervisor(entry *registry.AgentRegistryEntry) (AgentSupervisor, error) {
	// A node forced onto a sandbox runs nothing outside it: when that sandbox is not
	// available the launch fails as sandbox_unavailable instead of running unsandboxed.
	switch d.nodeDefault {
	case "docker":
		if hasSupervisor(d.dockerSup) {
			return d.dockerSup, nil
		}
		return nil, sandboxUnavailable("this node runs agents in docker, which is not available")
	case "bwrap":
		if hasSupervisor(d.bwrapSup) {
			return d.bwrapSup, nil
		}
		return nil, sandboxUnavailable("this node runs agents in bubblewrap, which is not available")
	case "process":
		if hasSupervisor(d.processSup) {
			return d.processSup, nil
		}
	}

	requested := entry.Runtime
	if requested == registry.RuntimeDocker {
		if hasSupervisor(d.dockerSup) {
			return d.dockerSup, nil
		}
		return nil, sandboxUnavailable(fmt.Sprintf("agent class %s runs in docker, which is not available on this node", entry.ClassName))
	}
	if requested == "bwrap" {
		if hasSupervisor(d.bwrapSup) {
			return d.bwrapSup, nil
		}
		return nil, sandboxUnavailable(fmt.Sprintf("agent class %s runs in bubblewrap, which is not available on this node", entry.ClassName))
	}

	if hasSupervisor(d.processSup) {
		return d.processSup, nil
	}

	return nil, sandboxUnavailable(fmt.Sprintf("no suitable supervisor found for requested runtime: %s", requested))
}

func sandboxUnavailable(message string) error {
	return &LaunchError{Reason: launchevents.ReasonSandboxUnavailable, Err: errors.New(message)}
}

func (d *DispatchingSupervisor) Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error {
	log := logging.FromContext(ctx, slog.Default())

	entry, err := reg.LookupFor(agentSpec.ClassName, agentSpec.App())
	if err != nil {
		return newLaunchError(launchevents.ReasonAgentClassNotFound, err)
	}

	sup, err := d.selectSupervisor(entry)
	if err != nil {
		return err
	}

	log.Debug("Dispatching agent launch", "agent_id", agentSpec.ID, "runtime", entry.Runtime, "supervisor", fmt.Sprintf("%T", sup))

	if err := sup.Launch(ctx, guildID, agentSpec, reg, launch); err != nil {
		return err
	}

	key := scopedAgentKey(guildID, agentSpec.ID)
	d.mu.Lock()
	d.ownership[key] = sup
	d.mu.Unlock()

	return nil
}

func (d *DispatchingSupervisor) Stop(ctx context.Context, guildID, agentID string) error {
	key := scopedAgentKey(guildID, agentID)
	d.mu.RLock()
	sup, exists := d.ownership[key]
	d.mu.RUnlock()

	if !exists {
		return fmt.Errorf("agent %s not found in any supervisor for guild %s", agentID, normalizeGuildID(guildID))
	}

	err := sup.Stop(ctx, guildID, agentID)
	if err == nil {
		d.mu.Lock()
		delete(d.ownership, key)
		d.mu.Unlock()
	}
	return err
}

func (d *DispatchingSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	key := scopedAgentKey(guildID, agentID)
	d.mu.RLock()
	sup, exists := d.ownership[key]
	d.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("agent %s not found in any supervisor for guild %s", agentID, normalizeGuildID(guildID))
	}

	return sup.Status(ctx, guildID, agentID)
}

// ManagedLaunch implements LaunchTracker by asking every backing supervisor.
func (d *DispatchingSupervisor) ManagedLaunch(guildID, agentID string) (HeldLaunch, bool) {
	for _, sup := range []AgentSupervisor{d.processSup, d.dockerSup, d.bwrapSup} {
		if held, ok := ManagedLaunch(sup, guildID, agentID); ok {
			return held, true
		}
	}
	return HeldLaunch{}, false
}

func (d *DispatchingSupervisor) StopAll(ctx context.Context) error {
	var errs []error
	for _, sup := range []AgentSupervisor{d.processSup, d.dockerSup, d.bwrapSup} {
		if hasSupervisor(sup) {
			if err := sup.StopAll(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}

	d.mu.Lock()
	d.ownership = make(map[string]AgentSupervisor)
	d.mu.Unlock()

	return errors.Join(errs...)
}

func resolvedTransportFromEnv(env []string, defaultTransport string) protocol.AgentTransportMode {
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, protocol.EnvForgeAgentTransport+"="); ok {
			return protocol.NormalizeAgentTransportMode(value)
		}
	}
	return protocol.NormalizeAgentTransportMode(defaultTransport)
}

// ListManaged is the union of what the wrapped supervisors hold.
func (d *DispatchingSupervisor) ListManaged() []ManagedLaunchInfo {
	var out []ManagedLaunchInfo
	for _, sup := range []AgentSupervisor{d.processSup, d.dockerSup, d.bwrapSup} {
		if hasSupervisor(sup) {
			out = append(out, ListManaged(sup)...)
		}
	}
	return out
}

// Fence fences every wrapped supervisor at once.
func (d *DispatchingSupervisor) Fence(ctx context.Context) {
	var wg sync.WaitGroup
	for _, sup := range []AgentSupervisor{d.processSup, d.dockerSup, d.bwrapSup} {
		if hasSupervisor(sup) {
			wg.Add(1)
			go func(sup AgentSupervisor) {
				defer wg.Done()
				Fence(ctx, sup)
			}(sup)
		}
	}
	wg.Wait()
}
