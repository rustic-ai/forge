package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// A required service as a launch requirement (guild-dependencies.md, "At
// launch"): one "app_dependency" requirement per required binding a guild
// has no usable service for. The requirement is read from the bindings the
// guild records, so a stored guild's relaunch, retry, the restart loop and an
// update check it as a new launch does.

// Reasons an app_dependency requirement isn't met.
const (
	appDependencyNoService          = "no_service"
	appDependencyAppMissing         = "app_missing"
	appDependencyAppOutOfRange      = "app_out_of_range"
	appDependencyServiceGone        = "service_gone"
	appDependencyServiceOutOfRange  = "service_out_of_range"
	appDependencyRequirementKind    = "app_dependency"
	appDependencyStartServiceAction = "start_service"
	// maxDependencyDepth bounds how far a launch's requirements follow
	// services that need services. Install refuses cycles; this only stops
	// stored data that has one anyway.
	maxDependencyDepth = 4
)

// LaunchAppDependency describes an app_dependency requirement: the service a
// launch field needs and why the launch has none it can use.
type LaunchAppDependency struct {
	Field   string `json:"field"`
	AppID   string `json:"app_id"`
	AppName string `json:"app_name"`
	// Version is the field's range of the app's versions, "" for any.
	Version string `json:"version,omitempty"`
	// Reason is no_service, app_missing, app_out_of_range, service_gone or
	// service_out_of_range.
	Reason string `json:"reason"`
	// InstalledVersion is the organization's highest version of the app when
	// none is in range.
	InstalledVersion string `json:"installed_version,omitempty"`
	// GuildID is the bound service, for service_gone and service_out_of_range.
	GuildID string `json:"guild_id,omitempty"`
	// ServiceVersion is the bound service's version, for service_out_of_range.
	ServiceVersion string `json:"service_version,omitempty"`
}

// LaunchForService marks a requirement that belongs to a required service's
// own launch, shown with the launch that needs the service ("For Scholar:
// OpenAI API key").
type LaunchForService struct {
	AppID   string `json:"app_id"`
	AppName string `json:"app_name"`
	// GuildID is the service, or "" for one the launch's start would create.
	GuildID string `json:"guild_id,omitempty"`
}

// appDependencyLabel is a requirement's label: "{Service app} service".
func appDependencyLabel(appName string) string { return appName + " service" }

// appDependencyDetail words an unmet app_dependency requirement
// (guild-dependencies.md, "Copy on the launch form"). kind is "chat" or
// "service", for the dependent.
func appDependencyDetail(dep LaunchAppDependency, dependentName, kind string) string {
	switch dep.Reason {
	case appDependencyNoService:
		return fmt.Sprintf("%s needs a %s service to work.", dependentName, dep.AppName)
	case appDependencyAppMissing:
		return fmt.Sprintf("%s needs %s %s, which isn't installed. Ask an admin to install it.", dependentName, dep.AppName, rangeInWords(dep.Version))
	case appDependencyAppOutOfRange:
		return fmt.Sprintf("%s needs %s %s. This organization has %s.", dependentName, dep.AppName, rangeInWords(dep.Version),
			versionInWords(dep.AppName, dep.InstalledVersion))
	case appDependencyServiceGone:
		return fmt.Sprintf("The %s service this %s was started with is gone. Start a new one to use another.", dep.AppName, kind)
	case appDependencyServiceOutOfRange:
		return fmt.Sprintf("This %s needs %s %s, and its service runs %s. Start a new one to use another.", kind, dep.AppName,
			rangeInWords(dep.Version), versionInWords(dep.AppName, dep.ServiceVersion))
	}
	return ""
}

// startNeedsText is added to a Start row while the service's own
// requirements, listed below it, aren't met.
func startNeedsText(appName string) string {
	return fmt.Sprintf("Add what %s needs below to start it.", appName)
}

// guildKind is how the copy names a guild: "service" or "chat".
func guildKind(service bool) string {
	if service {
		return "service"
	}
	return "chat"
}

// launchBindingsFor is the bindings a check evaluates: a new launch's, or the
// stored guild's.
func (s *Server) launchBindingsFor(spec *protocol.GuildSpec, ectx effectContext) []serviceBinding {
	if ectx.bindingsGiven {
		return ectx.bindings
	}
	return s.storedBindings(spec.ID)
}

// addAppDependencyRequirements adds an app_dependency requirement for each
// required binding that has no usable service, and the unmet requirements of
// a bound or would-be service, marked as the service's.
func (s *Server) addAppDependencyRequirements(response *LaunchPreflightResponse, spec *protocol.GuildSpec, orgID string, ectx effectContext) {
	bindings := s.launchBindingsFor(spec, ectx)
	if len(bindings) == 0 {
		return
	}
	versions, err := orgInstalledVersions(s.store, orgID)
	if err != nil {
		slog.Warn("app dependencies: list the organization's apps", "org_id", orgID, "error", err)
		return
	}
	dependentName := "This app"
	if ref := spec.App(); ref != nil {
		dependentName = appDisplayName(ref.ID, versions)
	}
	kind := guildKind(ectx.service || isServiceGuild(spec.Properties))
	for _, binding := range bindings {
		if !binding.Required {
			continue
		}
		dep := LaunchAppDependency{Field: binding.Field, AppID: binding.AppID, AppName: appDisplayName(binding.AppID, versions), Version: binding.Version}
		forService := &LaunchForService{AppID: binding.AppID, AppName: dep.AppName}
		var service *store.GuildModel
		if binding.GuildID != "" {
			if model, err := s.store.GetGuild(binding.GuildID); err == nil && model != nil &&
				guildAppID(model.Properties) == binding.AppID && (ectx.ownerID == "" || canUseService(model, ectx.ownerID, orgID)) {
				service = model
			}
		}
		// A new launch can't start another person's shared service, so one
		// that is down doesn't meet the requirement: the person starts their
		// own. A stored guild keeps its binding and gets Forge's answer when
		// it asks the service (guild-dependencies.md, "After a restart").
		newLaunch := ectx.bindingsGiven && !ectx.stored
		if service != nil && newLaunch && service.CreatedBy != ectx.ownerID && !sharedServiceLive(service) {
			service = nil
			binding.GuildID = ""
		}
		switch {
		case binding.GuildID != "" && service == nil:
			dep.Reason, dep.GuildID = appDependencyServiceGone, binding.GuildID
		case service != nil && binding.Version != "" && !inRange(binding.Version, guildAppVersion(service.Properties)):
			dep.Reason, dep.GuildID, dep.ServiceVersion = appDependencyServiceOutOfRange, service.ID, guildAppVersion(service.Properties)
		case service != nil:
			// Met. The owner's own service that isn't running starts with
			// the launch; what its start needs is shown with this launch.
			if service.CreatedBy == ectx.ownerID {
				forService.GuildID = service.ID
				s.addServiceRequirements(response, s.boundServiceRequirements(service, ectx), forService)
			}
			continue
		default:
			latest, err := latestAppVersionInRange(s.store, orgID, binding.AppID, binding.Version)
			if err != nil {
				slog.Warn("app dependencies: find an installed version", "app_id", binding.AppID, "error", err)
			}
			if latest != nil {
				dep.Reason = appDependencyNoService
				break
			}
			dep.Reason = appDependencyAppMissing
			for _, v := range versions {
				if v.appID == binding.AppID && (dep.InstalledVersion == "" || compareAppVersions(v.version, dep.InstalledVersion) > 0) {
					dep.Reason, dep.InstalledVersion = appDependencyAppOutOfRange, v.version
				}
			}
		}
		requirement := LaunchRequirement{
			ID:   opaqueRequirementID(appDependencyRequirementKind, binding.Field+"\x00"+binding.AppID),
			Kind: appDependencyRequirementKind, Label: appDependencyLabel(dep.AppName), Status: "missing",
			Scopes: []string{}, Sources: []CredentialRequirementSource{}, Detail: appDependencyDetail(dep, dependentName, kind),
		}
		depCopy := dep
		requirement.AppDependency = &depCopy
		if dep.Reason == appDependencyNoService {
			// The href is set when the preflight is remembered: the action
			// goes through it, for its principal.
			requirement.Action = &LaunchRequirementAction{Kind: appDependencyStartServiceAction, Method: http.MethodPost}
			// Start stays disabled until the service's own requirements,
			// listed with this launch's, are met.
			if s.addServiceRequirements(response, s.firstServiceRequirements(orgID, binding, ectx), forService) {
				requirement.Detail += " " + startNeedsText(dep.AppName)
			}
		}
		response.Requirements = append(response.Requirements, requirement)
		response.Ready = false
		response.Status = "blocked"
	}
}

// compareAppVersions orders two app versions.
func compareAppVersions(a, b string) int { return app.CompareVersions(a, b) }

// addServiceRequirements adds a service's unmet requirements to a launch's,
// marked as the service's, once each: one the launch shares (the same key)
// is met by the same action. It says whether the service has any unmet.
func (s *Server) addServiceRequirements(response *LaunchPreflightResponse, serviceResponse *LaunchPreflightResponse, forService *LaunchForService) bool {
	if serviceResponse == nil || serviceResponse.Ready {
		return false
	}
	unmet := false
	have := map[string]bool{}
	for _, requirement := range response.Requirements {
		have[requirement.ID] = true
	}
	added := false
	for _, requirement := range serviceResponse.Requirements {
		if requirement.Status == "configured" || requirement.Optional {
			continue
		}
		unmet = true
		if have[requirement.ID] {
			continue
		}
		requirement.Label = "For " + forService.AppName + ": " + requirement.Label
		if requirement.ForService == nil {
			marked := *forService
			requirement.ForService = &marked
		}
		response.Requirements = append(response.Requirements, requirement)
		have[requirement.ID] = true
		added = true
	}
	if added {
		response.Ready = false
		response.Status = "blocked"
	}
	return unmet
}

// boundServiceRequirements is what a bound service's start needs, when it
// isn't running; nil when it runs or needs nothing.
func (s *Server) boundServiceRequirements(service *store.GuildModel, ectx effectContext) *LaunchPreflightResponse {
	if ectx.dependencyDepth >= maxDependencyDepth {
		return nil
	}
	if service.Status != store.GuildStatusStopped {
		if state, err := s.managerState(context.Background(), service); err == nil && state != managerDown {
			return nil
		}
	}
	spec := store.ToGuildSpec(service)
	profiles := make(map[string][]string, len(service.Agents))
	for index := range service.Agents {
		agent := &service.Agents[index]
		profiles[agent.ID] = agent.LaunchDependencyProfiles()
	}
	sctx := storedEffectContext(service)
	sctx.dependencyDepth = ectx.dependencyDepth + 1
	response, err := s.evaluateRequirements(spec, profiles, service.OrganizationID, sctx)
	if err != nil {
		slog.Warn("app dependencies: check a bound service's requirements", "guild_id", service.ID, "error", err)
		return nil
	}
	return &response
}

// firstServiceRequirements is what starting a person's first service for a
// binding would need: its launch's unmet requirements.
func (s *Server) firstServiceRequirements(orgID string, binding serviceBinding, ectx effectContext) *LaunchPreflightResponse {
	if ectx.dependencyDepth >= maxDependencyDepth {
		return nil
	}
	launch, _, err := s.materializeFirstService(orgID, binding.AppID, binding.Version, ectx.ownerID, "")
	if err != nil {
		slog.Warn("app dependencies: plan a first service", "app_id", binding.AppID, "error", err)
		return nil
	}
	sctx := effectContext{ownerID: ectx.ownerID, service: true, dependencyDepth: ectx.dependencyDepth + 1}.withBindings(launch.Bindings)
	response, err := s.evaluateRequirements(launch.Spec, launch.DependencyProfiles, orgID, sctx)
	if err != nil {
		slog.Warn("app dependencies: check a first service's requirements", "app_id", binding.AppID, "error", err)
		return nil
	}
	return &response
}

// materializeFirstService plans a person's first service of an app: from its
// newest installed version in constraint, named after the app, with its
// defaults. guildID "" leaves the id to the launch.
func (s *Server) materializeFirstService(orgID, appID, constraint, userID, guildID string) (*materializedBlueprintLaunch, *store.Blueprint, error) {
	latest, err := latestAppVersionInRange(s.store, orgID, appID, constraint)
	if err != nil {
		return nil, nil, err
	}
	if latest == nil {
		return nil, nil, fmt.Errorf("the app isn't installed")
	}
	blueprintID, err := orgBlueprintForVersion(s.store, orgID, appID, latest.Version)
	if err != nil || blueprintID == "" {
		return nil, nil, fmt.Errorf("no blueprint for %s %s", appID, latest.Version)
	}
	blueprint, err := s.store.GetBlueprint(blueprintID)
	if err != nil {
		return nil, nil, err
	}
	name := blueprint.Name
	if install := appInstallForBlueprint(s.store, blueprint.ID); install != nil {
		if manifest, ok := installManifest(install); ok && manifest.Listing.Name != "" {
			name = manifest.Listing.Name
		}
	}
	req := LaunchGuildFromBlueprintRequest{GuildName: name, UserID: userID, OrgID: orgID, AsService: true}
	if guildID != "" {
		id := guildID
		req.GuildID = &id
	}
	launch, err := materializeBlueprintLaunch(s.store, blueprint, req)
	if err != nil {
		return nil, nil, err
	}
	return launch, blueprint, nil
}

// handleLaunchServiceAction is an app_dependency requirement's Start: it
// starts the person's first service of the app, from its newest installed
// version in range, and answers with the new service's id, for the launch
// form to bind (guild-dependencies.md, "At launch").
func (s *Server) handleLaunchServiceAction() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		record, requirement, exists := s.launchRequirement(r.PathValue("preflight_id"), r.PathValue("requirement_id"))
		if !exists || requirement.Kind != appDependencyRequirementKind || requirement.AppDependency == nil ||
			requirement.AppDependency.Reason != appDependencyNoService {
			ReplyError(w, http.StatusNotFound, "launch requirement not found or expired")
			return
		}
		if !matchesEffectiveLaunchIdentity(r, record) {
			ReplyError(w, http.StatusForbidden, "launch requirement belongs to another principal")
			return
		}
		dep := requirement.AppDependency
		field := serviceField{Field: dep.Field, AppID: dep.AppID, Version: dep.Version, Required: true}
		// A service made meanwhile (another tab, a second click) is used.
		if services, err := usableServicesFor(s.store, field, record.OrgID, record.UserID); err == nil {
			if chosen := defaultService(services, record.UserID); chosen != nil {
				ReplyJSON(w, http.StatusOK, map[string]string{"guild_id": chosen.ID, "name": chosen.Name, "field": dep.Field})
				return
			}
		}
		// The default id only if no guild has it (guild-dependencies.md,
		// "The default service").
		guildID := newServiceGuildID(s.store, record.OrgID, dep.AppID, record.UserID)
		model, err := s.startFirstService(r.Context(), record.OrgID, dep.AppID, dep.Version, record.UserID, guildID)
		if errors.Is(err, errServiceNeedsSomething) {
			ReplyError(w, http.StatusConflict, "the service's launch needs something first")
			return
		}
		if errors.Is(err, errBoundServiceStopping) {
			ReplyError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "start the service: "+err.Error())
			return
		}
		ReplyJSON(w, http.StatusCreated, map[string]string{"guild_id": model.ID, "name": model.Name, "field": dep.Field})
	}
}

// errServiceNeedsSomething is a first service whose own requirements aren't met.
var errServiceNeedsSomething = errors.New("its launch needs something first")

// startFirstService launches a person's first service of an app and returns
// it; see launchFirstService.
func (s *Server) startFirstService(ctx context.Context, orgID, appID, constraint, userID, guildID string) (*store.GuildModel, error) {
	if s.controlPusher == nil {
		return nil, errors.New("guilds can't be started here")
	}
	launch, blueprint, err := s.materializeFirstService(orgID, appID, constraint, userID, guildID)
	if err != nil {
		return nil, err
	}
	current, err := s.evaluateRequirements(launch.Spec, launch.DependencyProfiles, orgID, effectContext{ownerID: userID, service: true}.withBindings(launch.Bindings))
	if err != nil {
		return nil, err
	}
	if !current.Ready {
		return nil, errServiceNeedsSomething
	}
	model, err := s.commitFirstLaunch(ctx, launch.Spec.ID, launch.Bindings, orgID, userID, func(ctx context.Context) (*store.GuildModel, error) {
		return guild.BootstrapWithDependencyProfiles(ctx, s.store, s.controlPusher, nil, launch.Spec, orgID, userID, launch.DependencyProfiles)
	})
	if err != nil && model == nil {
		// Another launch made it meanwhile: used only if it is the person's
		// own service of the app, in range.
		if existing, getErr := s.store.GetGuild(guildID); getErr == nil && existing.CreatedBy == userID &&
			canUseService(existing, userID, orgID) && guildAppID(existing.Properties) == appID &&
			serviceInRange(serviceField{AppID: appID, Version: constraint}, *existing) {
			return existing, nil
		}
		return nil, err
	}
	if err != nil {
		slog.Warn("service: record a first service's bindings", "guild_id", model.ID, "error", err)
	}
	if err := s.store.AddUserToGuild(model.ID, userID); err != nil {
		return nil, err
	}
	if err := s.store.AddGuildToBlueprint(blueprint.ID, model.ID); err != nil {
		return nil, err
	}
	s.markServiceStarted(model)
	return model, nil
}
