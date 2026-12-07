package registry

import (
	"log/slog"
	"sync"
)

// Studio's agent overrides live in Forge's database and are copied to
// OverridesPath for every registry to read. A registry reads that file when
// it is built, so a long-lived one must be told when the overrides change.

var (
	followersMu sync.Mutex
	followers   = map[*Registry]struct{}{}
)

// OverridesChanged records that the overrides file was rewritten and
// reloads the shared registry and every registry that follows it
// (FollowOverrides). A registry that fails to reload keeps its entries and
// is logged.
func OverridesChanged() {
	ReloadShared()
	followersMu.Lock()
	registries := make([]*Registry, 0, len(followers))
	for r := range followers {
		registries = append(registries, r)
	}
	followersMu.Unlock()
	for _, r := range registries {
		if err := r.Reload(); err != nil {
			slog.Warn("could not reload the agent registry after the agent overrides changed", "error", err)
		}
	}
}

// FollowOverrides makes OverridesChanged reload r. The returned function
// stops it; call it when r is no longer used.
func FollowOverrides(r *Registry) (stop func()) {
	if r == nil {
		return func() {}
	}
	followersMu.Lock()
	followers[r] = struct{}{}
	followersMu.Unlock()
	return func() {
		followersMu.Lock()
		delete(followers, r)
		followersMu.Unlock()
	}
}
