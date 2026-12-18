package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// A service is an app launched as a service: a guild of the app's blueprint,
// owned by the person who launched it, that other apps' chats call through
// rustic-ai's guild-to-guild agents. It is listed apart from chats, and a
// stopped one can be started again. Nothing here is specific to any app.
const (
	// serviceProperty marks a guild launched as a service.
	serviceProperty = store.ServiceProperty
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
// launches at once make one guild.
func defaultServiceGuildID(orgID, appID, userID string) string {
	sum := sha256.Sum256([]byte(orgID + "\x00" + appID + "\x00" + userID))
	return "svc-" + hex.EncodeToString(sum[:])[:24]
}

// serviceFields maps each configuration field marked x-rustic-service to the
// app it names.
func serviceFields(schema map[string]interface{}) map[string]string {
	properties, _ := schema["properties"].(map[string]interface{})
	fields := map[string]string{}
	for name, raw := range properties {
		property, _ := raw.(map[string]interface{})
		annotation, ok := property[serviceAnnotationKey].(map[string]interface{})
		if !ok {
			continue
		}
		if appID, _ := annotation["app"].(string); appID != "" {
			fields[name] = appID
		}
	}
	return fields
}

// personServices lists a person's services of an app in an organization,
// the most recently started first.
func personServices(s store.Store, orgID, appID, userID string) ([]store.GuildModel, error) {
	guilds, err := s.GetGuildsForUser(userID, &orgID, nil)
	if err != nil {
		return nil, err
	}
	var services []store.GuildModel
	for _, g := range guilds {
		if g.CreatedBy == userID && isServiceGuild(g.Properties) && guildAppID(g.Properties) == appID {
			services = append(services, g)
		}
	}
	sort.SliceStable(services, func(i, j int) bool {
		a, _ := services[i].Properties[serviceStartedAtProperty].(string)
		b, _ := services[j].Properties[serviceStartedAtProperty].(string)
		if a != b {
			return a > b
		}
		return services[i].Name < services[j].Name
	})
	return services, nil
}

// fillServiceFields sets each service field of a launch's configuration: a
// value given is kept when it is one of the person's services of the field's
// app; otherwise it becomes their most recently started service of it, or the id of
// the one the launch will start when they have none, or stays empty when the
// app isn't installed.
func fillServiceFields(s store.Store, schema, configuration map[string]interface{}, orgID, userID string) error {
	for field, appID := range serviceFields(schema) {
		value, _ := configuration[field].(string)
		services, err := personServices(s, orgID, appID, userID)
		if err != nil {
			return fmt.Errorf("list services: %w", err)
		}
		// A value that isn't one of the person's services (one deleted
		// since, or someone else's) is replaced as an empty one is.
		if value != "" {
			found := value == defaultServiceGuildID(orgID, appID, userID)
			for _, service := range services {
				found = found || service.ID == value
			}
			if found {
				continue
			}
		}
		if len(services) > 0 {
			configuration[field] = services[0].ID
			continue
		}
		latest, err := latestAppVersionForOrg(s, orgID, appID)
		if err != nil {
			return fmt.Errorf("find %s: %w", appID, err)
		}
		if latest == nil {
			configuration[field] = ""
			continue
		}
		configuration[field] = defaultServiceGuildID(orgID, appID, userID)
	}
	return nil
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

// ensureServices makes the services a committed launch's fields name run: a
// stopped or idle one is started again, and the person's first service of an
// app is launched. A service that can't start leaves the chat without it;
// the chat itself is launched either way.
func (s *Server) ensureServices(ctx context.Context, schema map[string]interface{}, configuration map[string]interface{}, orgID, userID string) {
	for field, appID := range serviceFields(schema) {
		id, _ := configuration[field].(string)
		if id == "" {
			continue
		}
		model, err := s.store.GetGuild(id)
		if err == nil && model != nil {
			if err := s.startService(ctx, model); err != nil {
				slog.Warn("service: start", "guild_id", id, "error", err)
			}
			continue
		}
		if id != defaultServiceGuildID(orgID, appID, userID) {
			continue
		}
		if err := s.launchFirstService(ctx, orgID, appID, userID, id); err != nil {
			slog.Warn("service: launch the first", "app_id", appID, "guild_id", id, "error", err)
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
// after the app, from its latest installed version with its defaults.
func (s *Server) launchFirstService(ctx context.Context, orgID, appID, userID, guildID string) error {
	if s.controlPusher == nil {
		return nil
	}
	latest, err := latestAppVersionForOrg(s.store, orgID, appID)
	if err != nil || latest == nil {
		return fmt.Errorf("the app isn't installed")
	}
	blueprintID, err := orgBlueprintForVersion(s.store, orgID, appID, latest.Version)
	if err != nil || blueprintID == "" {
		return fmt.Errorf("no blueprint for %s %s", appID, latest.Version)
	}
	blueprint, err := s.store.GetBlueprint(blueprintID)
	if err != nil {
		return err
	}
	name := blueprint.Name
	if install := appInstallForBlueprint(s.store, blueprint.ID); install != nil {
		if manifest, ok := installManifest(install); ok && manifest.Listing.Name != "" {
			name = manifest.Listing.Name
		}
	}
	id := guildID
	launch, err := materializeBlueprintLaunch(s.store, blueprint, LaunchGuildFromBlueprintRequest{
		GuildID: &id, GuildName: name, UserID: userID, OrgID: orgID, AsService: true,
	})
	if err != nil {
		return err
	}
	current, err := s.evaluateRequirements(launch.Spec, launch.DependencyProfiles, orgID, effectContext{ownerID: userID, service: true})
	if err != nil {
		return err
	}
	if !current.Ready {
		return fmt.Errorf("its launch needs something first")
	}
	model, err := guild.BootstrapWithDependencyProfiles(ctx, s.store, s.controlPusher, nil, launch.Spec, orgID, userID, launch.DependencyProfiles)
	if err != nil {
		// Another launch made it meanwhile.
		if existing, getErr := s.store.GetGuild(guildID); getErr == nil && existing != nil {
			return nil
		}
		return err
	}
	if err := s.store.AddUserToGuild(model.ID, userID); err != nil {
		return err
	}
	if err := s.store.AddGuildToBlueprint(blueprint.ID, model.ID); err != nil {
		return err
	}
	s.markServiceStarted(model)
	return nil
}

// serviceChoicesKey, in a service field's annotation, lists the launching
// person's services of the field's app for the form, the most recently
// started first: [{"id", "name", "status"}]. Empty when they have none, and
// then the launch starts one.
const serviceChoicesKey = "services"

// withServiceChoices returns a copy of a blueprint spec whose service fields
// list the person's services to choose from.
func withServiceChoices(s store.Store, spec store.JSONB, orgID, userID string) store.JSONB {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	fields := serviceFields(schema)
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
	for field, appID := range fields {
		property, _ := properties[field].(map[string]interface{})
		annotation, _ := property[serviceAnnotationKey].(map[string]interface{})
		services, err := personServices(s, orgID, appID, userID)
		if err != nil {
			slog.Warn("service: list for a launch form", "app_id", appID, "error", err)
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
