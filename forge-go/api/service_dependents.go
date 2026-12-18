package api

import (
	"context"
	"fmt"
	"sort"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// RequiredByGuild is a guild that can't work without a service: one whose
// recorded bindings name the service as required (guild-dependencies.md,
// "Stopping and deleting").
type RequiredByGuild struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Service bool   `json:"service"`
	// Direct is true when the guild is bound to the service itself, not
	// through another.
	Direct bool `json:"direct"`
}

// requiredBy is what a service's stop or delete answers with: the asking
// person's own guilds that need it, and how many other people's would be
// listed.
type requiredBy struct {
	Guilds []RequiredByGuild
	Others int
}

func requiredByGuild(g store.GuildModel) RequiredByGuild {
	return RequiredByGuild{ID: g.ID, Name: g.Name, Status: string(g.Status), Service: isServiceGuild(g.Properties)}
}

// dependentRunning says whether a guild bound to a service uses it now: its
// manager runs or Forge has just asked it to start, and the guild isn't
// marked stopping or stopped (guild-dependencies.md, "Stopping and
// deleting"). A guild whose launch failed doesn't, and neither does one
// Studio has just asked to stop, whose manager may not have exited yet. One
// whose start was asked for and whose manager hasn't reported yet does, so a
// service can't stop under a guild that is starting.
type dependentRunning func(g *store.GuildModel) bool

func managerRunningCheck(ctx context.Context, state func(ctx context.Context, g *store.GuildModel) (managerState, error)) dependentRunning {
	return func(g *store.GuildModel) bool {
		switch g.Status {
		case store.GuildStatusStopped, store.GuildStatusStopping, store.GuildStatusError, store.GuildStatusPendingLaunch:
			return false
		case store.GuildStatusRequested, store.GuildStatusStarting:
			return true
		}
		current, err := state(ctx, g)
		if err != nil {
			// A state that can't be read counts as running: a stop it lets
			// through can't be taken back.
			return true
		}
		return current != managerDown
	}
}

// running is dependentRunning against this server's view of the managers.
func (s *Server) running(ctx context.Context) dependentRunning {
	return managerRunningCheck(ctx, s.managerState)
}

// requiredDependents keeps the required bindings of dependents.
func requiredDependents(dependents []store.GuildDependent) []store.GuildDependent {
	var out []store.GuildDependent
	seen := map[string]bool{}
	for _, d := range dependents {
		if d.Binding.Required && !seen[d.Guild.ID] {
			seen[d.Guild.ID] = true
			out = append(out, d)
		}
	}
	return out
}

// blockingStop lists the dependents that keep a service's owner from stopping
// it: the owner's own running guilds that require it. Other people's guilds
// on a shared service don't.
func blockingStop(dependents []store.GuildDependent, owner string, running dependentRunning) []store.GuildModel {
	var out []store.GuildModel
	for _, d := range requiredDependents(dependents) {
		g := d.Guild
		if g.CreatedBy == owner && running(&g) {
			out = append(out, g)
		}
	}
	return out
}

// stopRequiredBy lists what stands between a service and its stop, for
// person: their own running guilds that require it, through others of their
// own that run (a chat requiring service B, which requires this one), in the
// order they must stop, dependents of dependents first; and how many of other
// people's running guilds require it or one of those.
func stopRequiredBy(db store.Store, service *store.GuildModel, person string, running dependentRunning) (requiredBy, error) {
	return walkRequiredBy(db, service, person, running, false)
}

// listedRequiredBy is a service's guild list entry's required_by: person's
// own guilds that require it, through others of their own, running and
// stopped, in the order they must stop; and how many of other people's
// guilds require it directly. Stop uses the running ones, delete the direct
// ones.
func listedRequiredBy(db store.Store, service *store.GuildModel, person string) (requiredBy, error) {
	return walkRequiredBy(db, service, person, func(*store.GuildModel) bool { return true }, true)
}

// walkRequiredBy follows the required bindings to a service through person's
// own guilds that pass include. Other people's guilds are counted, not
// followed: those found anywhere, or with directOthers only those bound to the
// service itself.
func walkRequiredBy(db store.Store, service *store.GuildModel, person string, include dependentRunning, directOthers bool) (requiredBy, error) {
	depth := map[string]int{}
	rows := map[string]store.GuildModel{}
	direct := map[string]bool{}
	others := map[string]bool{}
	cache := map[string][]store.GuildDependent{}
	var visit func(id string, d int, path map[string]bool) error
	visit = func(id string, d int, path map[string]bool) error {
		dependents, ok := cache[id]
		if !ok {
			found, err := db.ListGuildDependents(id)
			if err != nil {
				return err
			}
			dependents = requiredDependents(found)
			cache[id] = dependents
		}
		for _, dep := range dependents {
			g := dep.Guild
			if path[g.ID] || g.ID == service.ID || !include(&g) {
				continue
			}
			if g.CreatedBy != person {
				if !directOthers || d == 0 {
					others[g.ID] = true
				}
				continue
			}
			if d == 0 {
				direct[g.ID] = true
			}
			if current, seen := depth[g.ID]; seen && current >= d+1 {
				continue
			}
			depth[g.ID] = d + 1
			rows[g.ID] = g
			path[g.ID] = true
			if err := visit(g.ID, d+1, path); err != nil {
				return err
			}
			delete(path, g.ID)
		}
		return nil
	}
	if err := visit(service.ID, 0, map[string]bool{service.ID: true}); err != nil {
		return requiredBy{}, err
	}
	out := requiredBy{Guilds: []RequiredByGuild{}, Others: len(others)}
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if depth[ids[i]] != depth[ids[j]] {
			return depth[ids[i]] > depth[ids[j]]
		}
		if rows[ids[i]].Name != rows[ids[j]].Name {
			return rows[ids[i]].Name < rows[ids[j]].Name
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		entry := requiredByGuild(rows[id])
		entry.Direct = direct[id]
		out.Guilds = append(out.Guilds, entry)
	}
	return out, nil
}

// deleteRequiredBy lists, for person, the guilds that require a service
// directly, running or stopped: their own by name, and the count of other
// people's. Any of them refuses its delete.
func deleteRequiredBy(dependents []store.GuildDependent, person string) requiredBy {
	out := requiredBy{Guilds: []RequiredByGuild{}}
	for _, d := range requiredDependents(dependents) {
		if d.Guild.CreatedBy == person {
			entry := requiredByGuild(d.Guild)
			entry.Direct = true
			out.Guilds = append(out.Guilds, entry)
		} else {
			out.Others++
		}
	}
	return out
}

// checkServiceUpgradeRanges checks a service's update against the guilds
// bound to it (guild-dependencies.md, "Upgrades"): a version outside a range
// one of its owner's guilds requires is refused, naming the guilds; one
// outside an optional link's range is warned of. Other people's guilds don't
// block it: the plan counts those that won't be able to start again.
func (s *Server) checkServiceUpgradeRanges(resp *UpgradePlanResponse, service *store.GuildModel, toVersion string) error {
	dependents, err := s.store.ListGuildDependents(service.ID)
	if err != nil {
		return err
	}
	versions, err := orgInstalledVersions(s.store, service.OrganizationID)
	if err != nil {
		return err
	}
	appName := appDisplayName(guildAppID(service.Properties), versions)
	blocked := map[string][]string{}
	var ranges, optional []string
	others := map[string]bool{}
	seen := map[string]bool{}
	for _, d := range dependents {
		binding := d.Binding
		if binding.Version == "" || inRange(binding.Version, toVersion) {
			continue
		}
		key := d.Guild.ID + "\x00" + binding.Version + fmt.Sprint(binding.Required)
		if seen[key] {
			continue
		}
		seen[key] = true
		switch {
		case d.Guild.CreatedBy != service.CreatedBy:
			if binding.Required {
				others[d.Guild.ID] = true
			}
		case binding.Required:
			if _, ok := blocked[binding.Version]; !ok {
				ranges = append(ranges, binding.Version)
			}
			blocked[binding.Version] = append(blocked[binding.Version], d.Guild.Name)
		default:
			optional = append(optional, d.Guild.Name)
		}
	}
	target := versionInWords(appName, toVersion)
	for _, constraint := range ranges {
		names := blocked[constraint]
		verb := "needs"
		if len(names) > 1 {
			verb = "need"
		}
		resp.Errors = append(resp.Errors, fmt.Sprintf("This service can't be updated to %s: %s %s %s %s.",
			target, joinNames(names), verb, appName, rangeInWords(constraint)))
	}
	if len(optional) > 0 {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("After this update, %s won't use this service.", joinNames(optional)))
	}
	switch n := len(others); {
	case n == 1:
		resp.Warnings = append(resp.Warnings, "Another person's chat won't be able to start again after this update.")
	case n > 1:
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("%d other people's chats won't be able to start again after this update.", n))
	}
	return nil
}

// upgradeAppDependencies takes a chat's update requirements: a bound service
// the new version's range leaves out doesn't hold the update back, and the
// plan says the guild won't start again after it (guild-dependencies.md,
// "Upgrades"). Other requirements stay as they are. It returns the
// requirements and whether they are met.
func upgradeAppDependencies(resp *UpgradePlanResponse, requirements LaunchPreflightResponse, kind string) ([]LaunchRequirement, bool) {
	kept := make([]LaunchRequirement, 0, len(requirements.Requirements))
	ready := true
	for _, requirement := range requirements.Requirements {
		if dep := requirement.AppDependency; dep != nil && dep.Reason == appDependencyServiceOutOfRange {
			resp.Warnings = append(resp.Warnings, fmt.Sprintf(
				"After this update, this %s needs %s %s, and its service runs %s. It won't start again; start a new one to use the update.",
				kind, dep.AppName, rangeInWords(dep.Version), versionInWords(dep.AppName, dep.ServiceVersion)))
			continue
		}
		kept = append(kept, requirement)
		if requirement.Status != "configured" && !requirement.Optional {
			ready = false
		}
	}
	if requirements.Ready {
		ready = true
	}
	return kept, ready
}

// neededServicesText says an update needs a service the guild has none of:
// "This update needs a {Service app} service, and this {a chat} has none.
// Start a new one to use the update."
func neededServicesText(appName, kind string) string {
	return fmt.Sprintf("This update needs a %s service, and this %s has none. Start a new one to use the update.", appName, kind)
}
