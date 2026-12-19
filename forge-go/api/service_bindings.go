package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// A guild's bindings live in their own table, which only Forge writes: one
// row per service field, written at the guild's first launch
// (guild-dependencies.md, "Keeping the binding"). The stop or delete of a
// service and the start of a guild bound to it are serialized on the leader
// by per-service locks, and in the database by transactions that lock the
// service's row (guild-dependencies.md, "Hosted Forge").

// serviceLocks are the leader's per-service locks. They are held only around
// the database reads and writes of a stop, a delete or a dependent's start,
// never while waiting on a manager.
type serviceLocks struct {
	mu   sync.Mutex
	held map[string]*serviceLock
}

type serviceLock struct {
	mu   sync.Mutex
	refs int
}

// servicesLockedKey marks a context whose caller holds the locks of the
// services it starts: a bound service started from inside a launch doesn't
// take its lock again.
type servicesLockedKey struct{}

// lockServices takes the locks of the given services, in order of guild id,
// and returns a context that says so and the function that releases them.
// Within a context that already holds locks it takes none.
func (s *Server) lockServices(ctx context.Context, ids []string) (context.Context, func()) {
	if ctx.Value(servicesLockedKey{}) != nil {
		return ctx, func() {}
	}
	unique := map[string]bool{}
	var sorted []string
	for _, id := range ids {
		if id != "" && !unique[id] {
			unique[id] = true
			sorted = append(sorted, id)
		}
	}
	sort.Strings(sorted)
	locks := &s.serviceLocks
	taken := make([]*serviceLock, 0, len(sorted))
	for _, id := range sorted {
		locks.mu.Lock()
		if locks.held == nil {
			locks.held = map[string]*serviceLock{}
		}
		lock := locks.held[id]
		if lock == nil {
			lock = &serviceLock{}
			locks.held[id] = lock
		}
		lock.refs++
		locks.mu.Unlock()
		lock.mu.Lock()
		taken = append(taken, lock)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			for i := len(taken) - 1; i >= 0; i-- {
				taken[i].mu.Unlock()
				locks.mu.Lock()
				taken[i].refs--
				if taken[i].refs == 0 {
					delete(locks.held, sorted[i])
				}
				locks.mu.Unlock()
			}
		})
	}
	return context.WithValue(ctx, servicesLockedKey{}, true), release
}

// boundIDs lists the guilds a set of bindings names.
func boundIDs(bindings []serviceBinding) []string {
	var ids []string
	for _, binding := range bindings {
		if binding.GuildID != "" {
			ids = append(ids, binding.GuildID)
		}
	}
	return ids
}

// errBoundServiceStopping refuses a start against a required service that is
// stopping or being deleted.
var errBoundServiceStopping = errors.New("a service this guild needs is stopping; try again once it has stopped")

// boundServicesCanRun is the check a dependent's start makes under its bound
// services' locks: none of its required services is stopping. A bound service
// that is gone or out of range is its launch requirements' to say.
func boundServicesCanRun(bindings []serviceBinding) func(bound []store.GuildModel) error {
	return func(bound []store.GuildModel) error {
		byID := map[string]store.GuildModel{}
		for _, g := range bound {
			byID[g.ID] = g
		}
		for _, binding := range bindings {
			if !binding.Required || binding.GuildID == "" {
				continue
			}
			if g, ok := byID[binding.GuildID]; ok && g.Status == store.GuildStatusStopping {
				return errBoundServiceStopping
			}
		}
		return nil
	}
}

// launchBindingRows is the rows a first launch records once the services it
// starts exist: one for each binding that names a service the person can use
// in the organization, of the field's app. Any other value isn't bound
// (guild-dependencies.md, "Keeping the binding").
func (s *Server) launchBindingRows(bindings []serviceBinding, orgID, userID string) []store.GuildBinding {
	rows := []store.GuildBinding{}
	for _, binding := range bindings {
		if binding.GuildID == "" {
			continue
		}
		service, err := s.store.GetGuild(binding.GuildID)
		if err != nil || !canUseService(service, userID, orgID) || guildAppID(service.Properties) != binding.AppID {
			continue
		}
		rows = append(rows, store.GuildBinding{
			Field: binding.Field, BoundGuildID: binding.GuildID, AppID: binding.AppID,
			Version: binding.Version, Required: binding.Required, OrgID: orgID,
		})
	}
	return rows
}

// commitFirstLaunch runs a new guild's launch with its bindings: under its
// bound services' locks, it checks none it requires is stopping, starts them
// (launching a first service the launch named), runs bootstrap, which creates
// the guild, and records the bindings. If the guild can't be created, nothing
// is recorded.
func (s *Server) commitFirstLaunch(ctx context.Context, guildID string, bindings []serviceBinding, orgID, userID string,
	bootstrap func(ctx context.Context) (*store.GuildModel, error)) (*store.GuildModel, error) {
	ids := boundIDs(bindings)
	ctx, unlock := s.lockServices(ctx, ids)
	defer unlock()
	if len(ids) > 0 {
		if err := s.store.CommitDependentStart(guildID, ids, nil, "", boundServicesCanRun(bindings)); err != nil {
			return nil, err
		}
		s.ensureServices(ctx, bindings, orgID, userID)
	}
	model, err := bootstrap(ctx)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		rows := s.launchBindingRows(bindings, orgID, userID)
		if err := s.store.CommitDependentStart(model.ID, ids, rows, "", nil); err != nil {
			return model, fmt.Errorf("record the guild's services: %w", err)
		}
	}
	return model, nil
}

// startDependent starts a stored guild that may be bound to services (a
// relaunch, opening it, the restart loop): under its bound services' locks it
// checks none it requires is stopping, starts its owner's own bound services
// whose managers are down, records the guild requested, and runs launch,
// which starts the guild's manager. On a failed launch the guild's status is
// put back.
func (s *Server) startDependent(ctx context.Context, model *store.GuildModel, launch func(ctx context.Context) error) error {
	bindings := s.storedBindings(model.ID)
	ids := boundIDs(bindings)
	if len(ids) == 0 {
		return launch(ctx)
	}
	ctx, unlock := s.lockServices(ctx, ids)
	defer unlock()
	check := boundServicesCanRun(bindings)
	if err := s.store.CommitDependentStart(model.ID, ids, nil, "", check); err != nil {
		return err
	}
	s.ensureBoundServices(ctx, model)
	previous := model.Status
	if err := s.store.CommitDependentStart(model.ID, ids, nil, store.GuildStatusRequested, check); err != nil {
		return err
	}
	if err := launch(ctx); err != nil {
		if previous != store.GuildStatusRequested {
			_ = s.store.UpdateGuildStatus(model.ID, previous)
		}
		return err
	}
	return nil
}

// bindingsBackfill names the one-time fill of the bindings table from the
// values guilds launched before it were rendered with.
const bindingsBackfill = "guild_bindings_backfill"

// legacyRequiresProperty is where revision 2 of guild dependencies kept a
// guild's bindings, in its properties. It is ignored, and the backfill
// removes it.
const legacyRequiresProperty = "forge_requires"

// backfillGuildBindings fills the bindings table, once, from the services
// guilds launched before it have in their rendered launch values: a row for
// each value that is a service of the field's app that the guild's owner can
// use in its organization, nothing for any other value (guild-dependencies.md,
// "Existing guilds"). It removes revision 2's forge_requires property.
func (s *Server) backfillGuildBindings() {
	if s.store == nil {
		return
	}
	done, err := s.store.MigrationDone(bindingsBackfill)
	if err != nil {
		slog.Warn("guild bindings: read whether they were filled", "error", err)
		return
	}
	if done {
		return
	}
	guilds, err := s.store.ListGuilds()
	if err != nil {
		slog.Warn("guild bindings: list guilds", "error", err)
		return
	}
	for index := range guilds {
		if err := s.backfillGuild(&guilds[index]); err != nil {
			slog.Warn("guild bindings: fill a guild's", "guild_id", guilds[index].ID, "error", err)
			return
		}
	}
	if err := s.store.MarkMigrationDone(bindingsBackfill); err != nil {
		slog.Warn("guild bindings: record they were filled", "error", err)
	}
}

func (s *Server) backfillGuild(model *store.GuildModel) error {
	if _, ok := model.Properties[legacyRequiresProperty]; ok {
		properties := store.JSONB{}
		for key, value := range model.Properties {
			if key != legacyRequiresProperty {
				properties[key] = value
			}
		}
		if err := s.store.UpdateGuildProperties(model.ID, properties); err != nil {
			return err
		}
		model.Properties = properties
	}
	existing, err := s.store.ListGuildBindings(model.ID)
	if err != nil || len(existing) > 0 {
		return err
	}
	schema, manifest := s.guildLaunchSchema(model)
	fields := serviceFieldSpecs(schema, manifest)
	if len(fields) == 0 {
		return nil
	}
	configuration := guildLaunchConfiguration(model)
	rows := s.launchBindingRows(launchBindings(fields, configuration), model.OrganizationID, model.CreatedBy)
	if len(rows) == 0 {
		return nil
	}
	return s.store.ReplaceGuildBindings(model.ID, rows)
}

// guildLaunchSchema is the launch form a stored guild was launched from, and
// its app's manifest: the blueprint of its app version, or the blueprint it is
// linked to.
func (s *Server) guildLaunchSchema(model *store.GuildModel) (map[string]interface{}, *app.Manifest) {
	blueprintID := ""
	if record := readGuildAppRecord(model.Properties); record != nil && record.ID != "" {
		if id, err := orgBlueprintForVersion(s.store, model.OrganizationID, record.ID, record.Version); err == nil {
			blueprintID = id
		}
	}
	if blueprintID == "" {
		if rows, err := s.store.ReadGuildAppRows(model.ID, nil, nil); err == nil {
			blueprintID = rows.BlueprintID
		}
	}
	if blueprintID == "" {
		return nil, nil
	}
	blueprint, err := s.store.GetBlueprint(blueprintID)
	if err != nil {
		return nil, nil
	}
	schema, _ := blueprint.Spec["configuration_schema"].(map[string]interface{})
	manifest, _ := installManifest(appInstallForBlueprint(s.store, blueprintID))
	return schema, manifest
}
