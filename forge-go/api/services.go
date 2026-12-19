package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
)

// A service is an app launched as a service: a guild of the app's blueprint,
// owned by the person who launched it, that other apps' chats call through
// rustic-ai's guild-to-guild agents. It is listed apart from chats, and a
// stopped one can be started again. Nothing here is specific to any app.
const (
	// serviceProperty marks a guild launched as a service.
	serviceProperty = store.ServiceProperty
	// serviceSharedProperty marks a service its owner shared with the whole
	// organization (service-at-install.md, "Sharing a service with the
	// organization"). Like serviceProperty, only Forge writes it.
	serviceSharedProperty = store.ServiceSharedProperty
	// serviceStartedAtProperty records when a service last started, so a
	// launch can offer the most recently started one first.
	serviceStartedAtProperty = "forge_service_started_at"
	// serviceAnnotationKey marks a configuration field whose value is the
	// guild id of one of the launching person's services of an app:
	// {"app": "<app id>"}.
	serviceAnnotationKey = "x-rustic-service"
)

// blueprintCanServe says whether a blueprint can be launched as a service:
// it has a gateway that takes requests from other guilds, either a
// GatewayAgent with input formats or an enabled gateway with them.
func blueprintCanServe(spec map[string]interface{}) bool {
	if gateway, ok := spec["gateway"].(map[string]interface{}); ok {
		enabled, _ := gateway["enabled"].(bool)
		if formats, _ := gateway["input_formats"].([]interface{}); enabled && len(formats) > 0 {
			return true
		}
	}
	agents, _ := spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		className, _ := agent["class_name"].(string)
		if !strings.HasSuffix(className, ".GatewayAgent") {
			continue
		}
		properties, _ := agent["properties"].(map[string]interface{})
		if formats, _ := properties["input_formats"].([]interface{}); len(formats) > 0 {
			return true
		}
	}
	return false
}

// isServiceGuild says whether a guild was launched as a service.
func isServiceGuild(properties map[string]interface{}) bool {
	marked, _ := properties[serviceProperty].(bool)
	return marked
}

// guildAppID is the id of the app a guild was launched from, or "".
func guildAppID(properties map[string]interface{}) string {
	if record := readGuildAppRecord(properties); record != nil {
		return record.ID
	}
	return ""
}

// defaultServiceGuildID is the id of the service a launch starts for a
// person who has none of an app's: the same on every server, so two
// launches at once make one guild. Ids beginning svc- are Forge's: no caller
// may create a guild with one (guild-dependencies.md, "The default service").
func defaultServiceGuildID(orgID, appID, userID string) string {
	sum := sha256.Sum256([]byte(orgID + "\x00" + appID + "\x00" + userID))
	return "svc-" + hex.EncodeToString(sum[:])[:24]
}

// reservedGuildIDPrefix begins the ids Forge gives services it starts.
const reservedGuildIDPrefix = "svc-"

// reservedGuildIDDetail refuses a caller's guild id that begins svc-.
const reservedGuildIDDetail = "ids beginning svc- are reserved"

// reservedGuildID says whether an id is one only Forge may give.
func reservedGuildID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), reservedGuildIDPrefix)
}

// newServiceGuildID is the id for a person's new service of an app: the
// default id when no guild has it, else the first free one of a series
// derived from it, so every server picks the same.
func newServiceGuildID(s store.Store, orgID, appID, userID string) string {
	id := defaultServiceGuildID(orgID, appID, userID)
	for n := 1; n <= 64; n++ {
		if _, err := s.GetGuild(id); errors.Is(err, store.ErrNotFound) {
			return id
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", orgID, appID, userID, n)))
		id = reservedGuildIDPrefix + hex.EncodeToString(sum[:])[:24]
	}
	return reservedGuildIDPrefix + idgen.NewShortUUID()
}

// serviceField is one launch field marked x-rustic-service: the app whose
// service it binds, the range of that app's versions, and whether the app
// can't work without it (guild-dependencies.md, "Declaring a dependency").
type serviceField struct {
	Field    string
	AppID    string
	Version  string
	Required bool
}

// serviceFieldSpecs lists a schema's service fields, sorted by field name.
// The range and required come from the manifest's requires.apps entry for
// the field's app; a package with no entry for it (made before requires.apps)
// takes any version and doesn't require it, unless its field still says so
// itself, as revision 2's did.
func serviceFieldSpecs(schema map[string]interface{}, manifest *app.Manifest) []serviceField {
	properties, _ := schema["properties"].(map[string]interface{})
	var fields []serviceField
	for name, raw := range properties {
		property, _ := raw.(map[string]interface{})
		annotation, ok := property[serviceAnnotationKey].(map[string]interface{})
		if !ok {
			continue
		}
		appID, _ := annotation["app"].(string)
		if appID == "" {
			continue
		}
		field := serviceField{Field: name, AppID: appID}
		if req, listed := manifestAppRequirement(manifest, appID); listed {
			field.Version, field.Required = strings.TrimSpace(req.Version), req.Required
		} else {
			constraint, _ := annotation["version"].(string)
			required, _ := annotation["required"].(bool)
			field.Version, field.Required = strings.TrimSpace(constraint), required
		}
		fields = append(fields, field)
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].Field < fields[j].Field })
	return fields
}

func manifestAppRequirement(manifest *app.Manifest, appID string) (app.AppRequirement, bool) {
	if manifest == nil {
		return app.AppRequirement{}, false
	}
	return manifest.Requires.App(appID)
}

// guildAppVersion is the version of the app a guild was launched from, or "".
func guildAppVersion(properties map[string]interface{}) string {
	if record := readGuildAppRecord(properties); record != nil {
		return record.Version
	}
	return ""
}

// serviceInRange reports whether a service's app version is in a field's
// range. A field with no range takes any version.
func serviceInRange(field serviceField, service store.GuildModel) bool {
	if field.Version == "" {
		return true
	}
	return inRange(field.Version, guildAppVersion(service.Properties))
}

// serviceSharedWithOrg says whether a service's owner has shared it with
// its whole organization: a launch with share_with_org marked it
// (service-at-install.md, "Sharing a service with the organization").
func serviceSharedWithOrg(service *store.GuildModel) bool {
	if service == nil || !isServiceGuild(service.Properties) {
		return false
	}
	shared, _ := service.Properties[serviceSharedProperty].(bool)
	return shared
}

// shareWithOrgNeedsServiceDetail refuses share_with_org on a launch that
// isn't a service.
const shareWithOrgNeedsServiceDetail = "share_with_org needs as_service: only a service can be shared"

// checkShareWithOrg refuses a launch, preflight or preparation that asks to
// share its service with the organization when it can't: with 422 when it
// isn't a service, with 403 naming org.services.share when the caller lacks
// it. It answers the request when it refuses.
func (s *Server) checkShareWithOrg(w http.ResponseWriter, r *http.Request, req LaunchGuildFromBlueprintRequest) bool {
	if !req.ShareWithOrg {
		return true
	}
	if !req.AsService {
		ReplyError(w, http.StatusUnprocessableEntity, shareWithOrgNeedsServiceDetail)
		return false
	}
	return s.orgPermission(w, r, PermissionOrgServicesShare, "sharing a service with the organization needs org.services.share")
}

// canUseService says whether a person may bind a guild as a service: it is a
// service in their organization, and their own or shared with the
// organization (guild-dependencies.md, "Keeping the binding").
func canUseService(service *store.GuildModel, userID, orgID string) bool {
	if service == nil || !isServiceGuild(service.Properties) || service.OrganizationID != orgID {
		return false
	}
	return service.CreatedBy == userID || serviceSharedWithOrg(service)
}

// byLatestStart orders services the most recently started first.
func byLatestStart(services []store.GuildModel) {
	sort.SliceStable(services, func(i, j int) bool {
		a, _ := services[i].Properties[serviceStartedAtProperty].(string)
		b, _ := services[j].Properties[serviceStartedAtProperty].(string)
		if a != b {
			return a > b
		}
		return services[i].Name < services[j].Name
	})
}

// usableServices lists the services of an app a person can use in an
// organization: their own first, the most recently started first; then the
// ones others shared with the organization, those that run first, then those
// meant to run, then those that aren't (stopped, or whose start failed), each
// the most recently started first. defaultService picks from it
// (service-at-install.md, "What it changes for dependents").
func usableServices(s store.Store, orgID, appID, userID string) ([]store.GuildModel, error) {
	guilds, err := s.GetGuildsForUser(userID, &orgID, nil)
	if err != nil {
		return nil, err
	}
	sharedGuilds, err := s.ListSharedServiceGuilds(orgID, appID)
	if err != nil {
		return nil, err
	}
	guilds = append(guilds, sharedGuilds...)
	var own, shared []store.GuildModel
	seen := map[string]bool{}
	for _, g := range guilds {
		if seen[g.ID] || !isServiceGuild(g.Properties) || guildAppID(g.Properties) != appID || !canUseService(&g, userID, orgID) {
			continue
		}
		seen[g.ID] = true
		if g.CreatedBy == userID {
			own = append(own, g)
		} else {
			shared = append(shared, g)
		}
	}
	byLatestStart(own)
	byLatestStart(shared)
	sort.SliceStable(shared, func(i, j int) bool { return sharedServiceRank(&shared[i]) < sharedServiceRank(&shared[j]) })
	return append(own, shared...), nil
}

// sharedServiceLive says whether another person's shared service can serve a
// new launch: it is meant to run, as the restart loop reads it
// (serviceShouldRun): its owner hasn't stopped it and no launch failure is
// recorded for it. A dependent can't start another person's service, so one
// that isn't stays among the choices but is never the default and never meets
// a requirement of a new launch.
func sharedServiceLive(service *store.GuildModel) bool {
	return service != nil && serviceShouldRun(service)
}

// sharedServiceRank orders shared services: running, then meant to run, then
// down.
func sharedServiceRank(service *store.GuildModel) int {
	switch {
	case !sharedServiceLive(service):
		return 2
	case service.Status == store.GuildStatusRunning:
		return 0
	default:
		return 1
	}
}

// defaultService is the service a launch binds when the person names none:
// their own most recently started service (they can start it), else the first
// shared one that is live, else none.
func defaultService(services []store.GuildModel, userID string) *store.GuildModel {
	for i := range services {
		if services[i].CreatedBy == userID || sharedServiceLive(&services[i]) {
			return &services[i]
		}
	}
	return nil
}

// usableServicesFor lists the services a person can use that a field may
// bind: of its app, in its range, their own first.
func usableServicesFor(s store.Store, field serviceField, orgID, userID string) ([]store.GuildModel, error) {
	services, err := usableServices(s, orgID, field.AppID, userID)
	if err != nil {
		return nil, err
	}
	var out []store.GuildModel
	for _, service := range services {
		if serviceInRange(field, service) {
			out = append(out, service)
		}
	}
	return out, nil
}

// latestAppVersionInRange is an organization's highest installed version of
// an app in a range ("" takes any), or nil.
func latestAppVersionInRange(s store.Store, orgID, appID, constraint string) (*orgAppVersion, error) {
	versions, err := listOrgAppVersions(s)
	if err != nil {
		return nil, err
	}
	var best *orgAppVersion
	for i := range versions {
		version := versions[i]
		if version.AppID != appID || (version.OrgID != orgID && version.OrgID != "") {
			continue
		}
		if constraint != "" && !inRange(constraint, version.Version) {
			continue
		}
		if best == nil || app.CompareVersions(version.Version, best.Version) > 0 {
			best = &version
		}
	}
	return best, nil
}

// fillServiceFields sets each service field of a launch's configuration, at a
// guild's first launch. A value given is kept when it is a service the person
// can use, of the field's app and in its range; otherwise it becomes the most
// recently started such service, their own first. With none, an optional
// field gets the id of the service the launch will start, from the newest
// installed version in range, or stays empty when there is none; a required
// field stays empty, and the launch's app_dependency requirement asks the
// person to start one (guild-dependencies.md, "At launch").
func fillServiceFields(s store.Store, fields []serviceField, configuration map[string]interface{}, orgID, userID string) error {
	for _, field := range fields {
		value, _ := configuration[field.Field].(string)
		services, err := usableServicesFor(s, field, orgID, userID)
		if err != nil {
			return fmt.Errorf("list services: %w", err)
		}
		if value != "" {
			found := false
			for _, service := range services {
				found = found || service.ID == value
			}
			if found {
				continue
			}
		}
		if chosen := defaultService(services, userID); chosen != nil {
			configuration[field.Field] = chosen.ID
			continue
		}
		if field.Required {
			configuration[field.Field] = ""
			continue
		}
		latest, err := latestAppVersionInRange(s, orgID, field.AppID, field.Version)
		if err != nil {
			return fmt.Errorf("find %s: %w", field.AppID, err)
		}
		if latest == nil {
			configuration[field.Field] = ""
			continue
		}
		configuration[field.Field] = newServiceGuildID(s, orgID, field.AppID, userID)
	}
	return nil
}

// keptServiceFields sets a stored guild's service fields, for a later
// materialization (a chat's update), from the bindings its first launch
// recorded: a value the request gives is never used, so a guild only ever
// uses the services it was launched with (guild-dependencies.md, "Keeping
// the binding"). A field the new version renamed keeps its binding when the
// new version has exactly one field for that app. It returns the fields left
// without one that need it: a required field, or one of several fields for
// an app whose binding lost its field.
func keptServiceFields(rows []store.GuildBinding, fields []serviceField, configuration map[string]interface{}) []serviceField {
	byField := map[string]store.GuildBinding{}
	for _, row := range rows {
		byField[row.Field] = row
	}
	inSchema := map[string]bool{}
	perApp := map[string]int{}
	for _, field := range fields {
		inSchema[field.Field] = true
		perApp[field.AppID]++
	}
	orphans := map[string][]store.GuildBinding{}
	for _, row := range rows {
		if !inSchema[row.Field] {
			orphans[row.AppID] = append(orphans[row.AppID], row)
		}
	}
	var needed []serviceField
	for _, field := range fields {
		if row, ok := byField[field.Field]; ok && row.AppID == field.AppID {
			configuration[field.Field] = row.BoundGuildID
			continue
		}
		lost := orphans[field.AppID]
		if len(lost) == 1 && perApp[field.AppID] == 1 {
			configuration[field.Field] = lost[0].BoundGuildID
			continue
		}
		configuration[field.Field] = ""
		if field.Required || len(lost) > 0 {
			needed = append(needed, field)
		}
	}
	return needed
}

// serviceBinding is one of a launch's bindings: a service field and the
// guild it names.
type serviceBinding struct {
	Field    string `json:"field"`
	GuildID  string `json:"guild_id"`
	AppID    string `json:"app_id"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// launchBindings is a launch's bindings, from its service fields and filled
// configuration.
func launchBindings(fields []serviceField, configuration map[string]interface{}) []serviceBinding {
	out := []serviceBinding{}
	for _, field := range fields {
		id, _ := configuration[field.Field].(string)
		out = append(out, serviceBinding{Field: field.Field, GuildID: id, AppID: field.AppID, Version: field.Version, Required: field.Required})
	}
	return out
}

// bindingsFromRows reads a guild's stored bindings.
func bindingsFromRows(rows []store.GuildBinding) []serviceBinding {
	out := make([]serviceBinding, 0, len(rows))
	for _, row := range rows {
		out = append(out, serviceBinding{Field: row.Field, GuildID: row.BoundGuildID, AppID: row.AppID, Version: row.Version, Required: row.Required})
	}
	return out
}

// storedBindings reads a guild's bindings from the table.
func (s *Server) storedBindings(guildID string) []serviceBinding {
	if s.store == nil || guildID == "" {
		return nil
	}
	rows, err := s.store.ListGuildBindings(guildID)
	if err != nil {
		slog.Warn("service: read a guild's bindings", "guild_id", guildID, "error", err)
		return nil
	}
	return bindingsFromRows(rows)
}

// markServiceStarted records that a service started now.
func (s *Server) markServiceStarted(model *store.GuildModel) {
	properties := store.JSONB{}
	for key, value := range model.Properties {
		properties[key] = value
	}
	properties[serviceStartedAtProperty] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.store.UpdateGuildProperties(model.ID, properties); err != nil {
		slog.Warn("service: record its start", "guild_id", model.ID, "error", err)
		return
	}
	model.Properties = properties
}

// ensureServices makes the services a committed launch is bound to run: a
// stopped or idle one is started again, and the person's first service of an
// app, which the launch named before it existed, is launched. A service that
// can't start leaves the guild without it; the guild itself is launched
// either way. The caller holds the services' locks.
func (s *Server) ensureServices(ctx context.Context, bindings []serviceBinding, orgID, userID string) {
	for _, binding := range bindings {
		id := binding.GuildID
		if id == "" {
			continue
		}
		model, err := s.store.GetGuild(id)
		if err == nil && model != nil {
			if model.CreatedBy != userID {
				// Another person's shared service is theirs to start.
				continue
			}
			if err := s.startService(ctx, model); err != nil {
				slog.Warn("service: start", "guild_id", id, "error", err)
			}
			continue
		}
		if !errors.Is(err, store.ErrNotFound) || !reservedGuildID(id) {
			continue
		}
		if err := s.launchFirstService(ctx, orgID, binding.AppID, binding.Version, userID, id); err != nil {
			slog.Warn("service: launch the first", "app_id", binding.AppID, "guild_id", id, "error", err)
		}
	}
}

// ensureBoundServices starts the services a stored guild is bound to whose
// managers are down, before the guild itself starts again: opening a chat
// starts its services as its launch did, but only its owner's own, so it
// never starts a shared service its owner stopped (guild-dependencies.md,
// "After a restart"). A service that can't start leaves the guild to its app.
// The caller holds the services' locks.
func (s *Server) ensureBoundServices(ctx context.Context, model *store.GuildModel) {
	for _, binding := range s.storedBindings(model.ID) {
		if binding.GuildID == "" {
			continue
		}
		service, err := s.store.GetGuild(binding.GuildID)
		if err != nil || service == nil || !isServiceGuild(service.Properties) || service.CreatedBy != model.CreatedBy ||
			service.OrganizationID != model.OrganizationID {
			continue
		}
		if err := s.startService(ctx, service); err != nil {
			slog.Warn("service: start a bound service", "guild_id", service.ID, "for", model.ID, "error", err)
		}
	}
}

// startService starts a service whose manager isn't running: a stopped one
// becomes requested again, then it is relaunched from its stored rows.
func (s *Server) startService(ctx context.Context, model *store.GuildModel) error {
	if s.controlPusher == nil {
		return nil
	}
	if model.Status == store.GuildStatusStopping {
		return fmt.Errorf("it is stopping")
	}
	if model.Status != store.GuildStatusStopped {
		state, err := s.managerState(ctx, model)
		if err != nil {
			return err
		}
		if state != managerDown {
			return nil
		}
	}
	if blocked := s.blockedRequirements(model, nil); blocked != nil {
		return fmt.Errorf("its launch needs something first")
	}
	return s.relaunchService(ctx, model)
}

// relaunchService starts a service's manager from its stored rows, a stopped
// service included, for a person's start or a consumer's launch: it records
// the start, so new chats pick this service first.
func (s *Server) relaunchService(ctx context.Context, model *store.GuildModel) error {
	if err := s.spawnServiceManager(ctx, model); err != nil {
		return err
	}
	s.markServiceStarted(model)
	return nil
}

// spawnServiceManager starts a service's manager from its stored rows. A
// stopped service becomes requested again.
func (s *Server) spawnServiceManager(ctx context.Context, model *store.GuildModel) error {
	if model.Status == store.GuildStatusStopped {
		if err := s.store.UpdateGuildStatus(model.ID, store.GuildStatusRequested); err != nil {
			return err
		}
		model.Status = store.GuildStatusRequested
	}
	if err := s.store.CreateGuildRelaunch(&store.GuildRelaunchModel{GuildID: model.ID}); err != nil {
		return err
	}
	return guild.EnqueueGuildManagerSpawn(ctx, s.controlPusher, s.infraPublisher, store.ToGuildSpec(model), model.OrganizationID, model.CreatedBy)
}

// launchFirstService launches a person's first service of an app, named
// after the app, from its newest installed version in constraint ("" takes
// any) with its defaults.
func (s *Server) launchFirstService(ctx context.Context, orgID, appID, constraint, userID, guildID string) error {
	if s.controlPusher == nil {
		return nil
	}
	_, err := s.startFirstService(ctx, orgID, appID, constraint, userID, guildID)
	return err
}

// serviceChoicesKey, in a service field's annotation, lists the services of
// the field's app the launching person can use for the form, their own first,
// each the most recently started first: [{"id", "name", "status"}]. Empty when they have none, and
// then the launch starts one.
const serviceChoicesKey = "services"

// withServiceChoices returns a copy of a blueprint spec whose service fields
// list the person's services to choose from.
func withServiceChoices(s store.Store, spec store.JSONB, manifest *app.Manifest, orgID, userID string) store.JSONB {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	fields := serviceFieldSpecs(schema, manifest)
	if len(fields) == 0 {
		return spec
	}
	out := store.JSONB{}
	for key, value := range spec {
		out[key] = value
	}
	newSchema := map[string]interface{}{}
	for key, value := range schema {
		newSchema[key] = value
	}
	properties, _ := schema["properties"].(map[string]interface{})
	newProperties := map[string]interface{}{}
	for key, value := range properties {
		newProperties[key] = value
	}
	for _, fieldSpec := range fields {
		field := fieldSpec.Field
		property, _ := properties[field].(map[string]interface{})
		annotation, _ := property[serviceAnnotationKey].(map[string]interface{})
		// Only services in the field's range are offered, the person's own
		// first (guild-dependencies.md, "At launch").
		services, err := usableServicesFor(s, fieldSpec, orgID, userID)
		if err != nil {
			slog.Warn("service: list for a launch form", "app_id", fieldSpec.AppID, "error", err)
		}
		choices := []interface{}{}
		for _, service := range services {
			choices = append(choices, map[string]interface{}{"id": service.ID, "name": service.Name, "status": string(service.Status)})
		}
		newAnnotation := map[string]interface{}{}
		for key, value := range annotation {
			newAnnotation[key] = value
		}
		newAnnotation[serviceChoicesKey] = choices
		newProperty := map[string]interface{}{}
		for key, value := range property {
			newProperty[key] = value
		}
		newProperty[serviceAnnotationKey] = newAnnotation
		newProperties[field] = newProperty
	}
	newSchema["properties"] = newProperties
	out["configuration_schema"] = newSchema
	return out
}
