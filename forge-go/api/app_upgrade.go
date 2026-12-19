package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Apply modes for an update of a running chat.
const (
	upgradeApplyRestartNow  = "restart_now"
	upgradeApplyNextRestart = "next_restart"
)

const upgradePlanTTL = 30 * time.Minute

// UpgradePlanRequest asks what updating a chat to another version does.
type UpgradePlanRequest struct {
	ToVersion     string                 `json:"to_version"`
	Configuration map[string]interface{} `json:"configuration,omitempty"`
}

// UpgradeAgentChanges lists the chat's app agents an update keeps, adds and
// removes, by their blueprint names.
type UpgradeAgentChanges struct {
	Kept    []string         `json:"kept"`
	Added   []string         `json:"added"`
	Removed []string         `json:"removed"`
	Changed []AppAgentChange `json:"changed"`
}

// UpgradeConfiguration is the launch configuration an update carries over.
type UpgradeConfiguration struct {
	Values      map[string]interface{} `json:"values"`
	CarriedOver []string               `json:"carried_over"`
	Dropped     []string               `json:"dropped"`
	Needed      []string               `json:"needed"`
	// Schema is the new version's configuration form, or nil.
	Schema map[string]interface{} `json:"schema,omitempty"`
}

// UpgradePlanResponse is what updating a chat to another version does.
type UpgradePlanResponse struct {
	PlanID        string               `json:"plan_id"`
	Fingerprint   string               `json:"fingerprint"`
	ExpiresAt     time.Time            `json:"expires_at"`
	GuildID       string               `json:"guild_id"`
	AppID         string               `json:"app_id"`
	FromVersion   string               `json:"from_version"`
	ToVersion     string               `json:"to_version"`
	BlueprintID   string               `json:"blueprint_id"`
	ReleaseNotes  string               `json:"release_notes,omitempty"`
	Running       bool                 `json:"running"`
	NeedsInput    bool                 `json:"needs_input"`
	Ready         bool                 `json:"ready"`
	Agents        UpgradeAgentChanges  `json:"agents"`
	Software      AppSoftwareChanges   `json:"software"`
	Access        AppAccessChanges     `json:"access"`
	Configuration UpgradeConfiguration `json:"configuration"`
	// Requirements are the keys and accounts the new version needs, with
	// whether each is set, as launch preflight reports them.
	Requirements      []LaunchRequirement `json:"requirements"`
	RequirementsAdded []string            `json:"requirements_added"`
	Trust             signing.TrustResult `json:"trust"`
	TrustMode         string              `json:"trust_mode"`
	Errors            []string            `json:"errors"`
	Warnings          []string            `json:"warnings"`
}

// storedUpgradePlan is the part of a plan an update needs to run; it is
// kept on the update row so any server can apply a waiting update.
type storedUpgradePlan struct {
	Rows store.GuildAppRows `json:"rows"`
	// Spec is the chat's new spec (the app's part), for preparing
	// environments and checking requirements.
	Spec *protocol.GuildSpec `json:"spec"`
	// LaunchSpec is Spec before its needs were bound, for checking
	// requirements: a bound spec holds the app and organization bindings
	// in its dependency maps, and the check would take them for the
	// spec's own and skip their profiles' credentials.
	LaunchSpec         *protocol.GuildSpec `json:"launch_spec,omitempty"`
	DependencyProfiles map[string][]string `json:"dependency_profiles"`
	RemoveAgents       []string            `json:"remove_agents"`
	RemoveRoutes       []string            `json:"remove_routes"`
	// RowsDigest fingerprints the app's rows the plan replaces.
	RowsDigest  string `json:"rows_digest"`
	ToBlueprint string `json:"to_blueprint"`
}

type upgradePlan struct {
	response UpgradePlanResponse
	stored   storedUpgradePlan
	userID   string
	orgID    string
}

type upgradePlanCache struct {
	mu    sync.Mutex
	plans map[string]*upgradePlan
}

var upgradePlansMu sync.Mutex

func (s *Server) upgradePlans() *upgradePlanCache {
	upgradePlansMu.Lock()
	defer upgradePlansMu.Unlock()
	if s.upgradePlanStore == nil {
		s.upgradePlanStore = &upgradePlanCache{plans: map[string]*upgradePlan{}}
	}
	return s.upgradePlanStore
}

func (c *upgradePlanCache) put(plan *upgradePlan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for id, existing := range c.plans {
		if existing.response.ExpiresAt.Before(now) {
			delete(c.plans, id)
		}
	}
	c.plans[plan.response.PlanID] = plan
}

func (c *upgradePlanCache) get(id string) *upgradePlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	plan := c.plans[id]
	if plan == nil || plan.response.ExpiresAt.Before(time.Now()) {
		return nil
	}
	return plan
}

func (c *upgradePlanCache) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.plans, id)
}

// upgradeError is a refusal with an HTTP status.
type upgradeError struct {
	status int
	code   string
	detail string
}

func (e *upgradeError) Error() string { return e.detail }

func upgradeErr(status int, code, format string, args ...interface{}) *upgradeError {
	return &upgradeError{status: status, code: code, detail: fmt.Sprintf(format, args...)}
}

func replyUpgradeError(w http.ResponseWriter, err error) {
	var refusal *upgradeError
	if errors.As(err, &refusal) {
		ReplyJSON(w, refusal.status, map[string]string{"code": refusal.code, "detail": refusal.detail})
		return
	}
	ReplyError(w, http.StatusInternalServerError, err.Error())
}

// loadGuildForUpdate loads a guild and checks that the caller may update it:
// like deleting it, only its creator in its organization may.
func (s *Server) loadGuildForUpdate(guildID, userID, orgID string, mustBeCreator bool) (*store.GuildModel, error) {
	if mustBeCreator && !appUpgradesAvailable() {
		return nil, upgradeErr(http.StatusNotImplemented, "hosted_auth_required", "chat updates require hosted token validation")
	}
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(orgID) == "" {
		return nil, upgradeErr(http.StatusUnprocessableEntity, "missing_identity", "user_id and org_id are required")
	}
	model, err := s.store.GetGuild(guildID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, upgradeErr(http.StatusNotFound, "guild_not_found", "guild not found")
	}
	if err != nil {
		return nil, err
	}
	if model.OrganizationID != orgID {
		return nil, upgradeErr(http.StatusNotFound, "guild_not_found", "guild not found")
	}
	if mustBeCreator && model.CreatedBy != userID {
		return nil, upgradeErr(http.StatusForbidden, "upgrade_forbidden", "only the chat's creator can update it")
	}
	return model, nil
}

// guildLaunchConfiguration reads the configuration a guild was launched
// with from its stored spec.
func guildLaunchConfiguration(model *store.GuildModel) map[string]interface{} {
	var spec struct {
		Configuration map[string]interface{} `json:"configuration"`
	}
	if len(model.SpecData) > 0 {
		_ = json.Unmarshal(model.SpecData, &spec)
	}
	if spec.Configuration == nil {
		return map[string]interface{}{}
	}
	return spec.Configuration
}

// appRowsDigest fingerprints the app's rows of a guild: the record and the
// agents and routes it names, so a plan can tell they haven't changed.
func appRowsDigest(model *store.GuildModel, record *guildAppRecord) string {
	hash := sha256.New()
	recordJSON, _ := json.Marshal(record)
	hash.Write(recordJSON)
	ids := map[string]bool{}
	for _, id := range record.Agents {
		ids[id] = true
	}
	for _, agent := range model.Agents {
		if ids[agent.ID] {
			hash.Write([]byte("\x00agent\x00" + agent.ID + "\x00" + string(agent.Status) + "\x00"))
			hash.Write(agent.SpecData)
		}
	}
	routes := map[string]bool{}
	for _, id := range record.Routes {
		routes[id] = true
	}
	for _, route := range model.Routes {
		if routes[route.ID] {
			hash.Write([]byte("\x00route\x00" + route.ID + "\x00" + string(route.Status) + "\x00"))
			hash.Write(route.SpecData)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// targetVersion finds the version a chat updates to and its blueprint for
// the chat's organization.
func (s *Server) targetVersion(model *store.GuildModel, record *guildAppRecord, toVersion string) (*store.AppInstall, string, error) {
	if toVersion == "" {
		latest, err := latestAppVersionForOrg(s.store, model.OrganizationID, record.ID)
		if err != nil {
			return nil, "", err
		}
		if latest == nil {
			return nil, "", upgradeErr(http.StatusConflict, "version_not_installed", "no version of %s is installed for this organization", record.ID)
		}
		toVersion = latest.Version
	}
	if toVersion == record.Version {
		return nil, "", upgradeErr(http.StatusConflict, "same_version", "the chat already runs %s %s", record.ID, toVersion)
	}
	install, err := s.store.GetAppInstall(record.ID, toVersion)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", upgradeErr(http.StatusConflict, "version_not_installed", "%s %s is not installed", record.ID, toVersion)
	}
	if err != nil {
		return nil, "", err
	}
	blueprintID, err := orgBlueprintForVersion(s.store, model.OrganizationID, record.ID, toVersion)
	if err != nil {
		return nil, "", err
	}
	if blueprintID == "" {
		return nil, "", upgradeErr(http.StatusConflict, "version_not_installed", "%s %s is not installed for this organization; install it first", record.ID, toVersion)
	}
	return install, blueprintID, nil
}

// installedVersionTrust re-checks an installed version's signature under the
// current trust mode, as at install.
func (s *Server) installedVersionTrust(r *http.Request, install *store.AppInstall) (*app.Package, signing.TrustResult, string, error) {
	mode := registry.AppTrustMode()
	pkg, err := installedPackage(install.AppID, install.Version)
	if err != nil {
		return nil, signing.TrustResult{}, mode, upgradeErr(http.StatusConflict, "version_files_missing", "the files of %s %s are missing: %v", install.AppID, install.Version, err)
	}
	ctx := r.Context()
	trust, _, err := s.packageTrust(ctx, pkg)
	if err != nil {
		return nil, trust, mode, err
	}
	return pkg, trust, mode, nil
}

// planGuildUpgrade works out what updating a chat to toVersion does.
func (s *Server) planGuildUpgrade(r *http.Request, model *store.GuildModel, userID string, req UpgradePlanRequest) (*upgradePlan, error) {
	record, reason, err := resolveGuildApp(s.store, model)
	if err != nil {
		return nil, err
	}
	if record == nil {
		if reason != "" {
			return nil, upgradeErr(http.StatusConflict, "not_updatable", "%s", reason)
		}
		return nil, upgradeErr(http.StatusNotFound, "not_an_app", "this chat wasn't launched from an installed app")
	}
	install, blueprintID, err := s.targetVersion(model, record, strings.TrimSpace(req.ToVersion))
	if err != nil {
		return nil, err
	}
	blueprint, err := s.store.GetBlueprint(blueprintID)
	if err != nil {
		return nil, err
	}

	resp := UpgradePlanResponse{
		PlanID: "upplan-" + idgen.NewShortUUID(), GuildID: model.ID, AppID: record.ID,
		FromVersion: record.Version, ToVersion: install.Version, BlueprintID: blueprintID,
		ReleaseNotes: listingFromManifest(install.Manifest).ReleaseNotes,
		ExpiresAt:    time.Now().UTC().Add(upgradePlanTTL),
		Agents:       UpgradeAgentChanges{Kept: []string{}, Added: []string{}, Removed: []string{}, Changed: []AppAgentChange{}},
		Requirements: []LaunchRequirement{}, RequirementsAdded: []string{},
		Errors: []string{}, Warnings: []string{},
	}
	diff := emptyVersionDiff()
	if isServiceGuild(model.Properties) {
		if err := s.checkServiceUpgradeRanges(&resp, model, install.Version); err != nil {
			return nil, err
		}
	}

	// Trust, as at install.
	pkg, trust, mode, err := s.installedVersionTrust(r, install)
	if err != nil {
		return nil, err
	}
	resp.Trust, resp.TrustMode = trust, mode
	if err := signing.CheckPolicy(mode, trust, install.Source == "bundled"); err != nil {
		resp.Errors = append(resp.Errors, err.Error())
	}
	if fromPkg, err := installedPackage(record.ID, record.Version); err == nil {
		host, _ := s.appHost(model.OrganizationID)
		diff = diffAppPackages(fromPkg, pkg, host.Registry)
	} else {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("The files of %s are gone, so changes can't be listed.", record.Version))
	}
	resp.Software, resp.Access, resp.RequirementsAdded = diff.Software, diff.Access, diff.RequirementsAdded
	resp.Agents.Changed = diff.Agents.Changed

	// Configuration: the chat's values for fields the new form still has,
	// then what the user entered.
	schema, _ := blueprint.Spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	old := guildLaunchConfiguration(model)
	values := map[string]interface{}{}
	resp.Configuration = UpgradeConfiguration{Values: values, CarriedOver: []string{}, Dropped: []string{}, Needed: []string{}, Schema: schema}
	for key, value := range old {
		if _, ok := properties[key]; ok {
			values[key] = value
			resp.Configuration.CarriedOver = append(resp.Configuration.CarriedOver, key)
		} else {
			resp.Configuration.Dropped = append(resp.Configuration.Dropped, key)
		}
	}
	// A service field takes the guild's binding, never a value from the
	// request or the old version's rendered one (guild-dependencies.md,
	// "Keeping the binding").
	targetManifest, _ := installManifest(appInstallForBlueprint(s.store, blueprint.ID))
	serviceFields := serviceFieldSpecs(schema, targetManifest)
	isServiceField := map[string]bool{}
	for _, field := range serviceFields {
		isServiceField[field.Field] = true
	}
	for key, value := range req.Configuration {
		if !isServiceField[key] {
			values[key] = value
		}
	}
	bindingRows, err := s.store.ListGuildBindings(model.ID)
	if err != nil {
		return nil, err
	}
	for key := range values {
		if isServiceField[key] {
			delete(values, key)
		}
	}
	neededServices := keptServiceFields(bindingRows, serviceFields, values)
	for key, value := range values {
		if value == "" && isServiceField[key] {
			delete(values, key)
		}
	}
	sort.Strings(resp.Configuration.CarriedOver)
	sort.Strings(resp.Configuration.Dropped)
	if base, ok := blueprint.Spec["configuration"].(map[string]interface{}); ok {
		for _, key := range requiredFields(schema) {
			if _, set := values[key]; !set {
				if _, defaulted := base[key]; defaulted {
					continue
				}
				resp.Configuration.Needed = append(resp.Configuration.Needed, key)
			}
		}
	} else {
		for _, key := range requiredFields(schema) {
			if _, set := values[key]; !set {
				resp.Configuration.Needed = append(resp.Configuration.Needed, key)
			}
		}
	}
	// A service field without a binding is never filled by an update: the
	// guild has none, and a new one starts with a service.
	var stillNeeded []string
	for _, key := range resp.Configuration.Needed {
		if !isServiceField[key] {
			stillNeeded = append(stillNeeded, key)
		}
	}
	resp.Configuration.Needed = append([]string{}, stillNeeded...)
	var serviceProblems []string
	if len(neededServices) > 0 {
		versions, err := orgInstalledVersions(s.store, model.OrganizationID)
		if err != nil {
			return nil, err
		}
		kind := guildKind(isServiceGuild(model.Properties))
		named := map[string]bool{}
		for _, field := range neededServices {
			resp.Configuration.Needed = append(resp.Configuration.Needed, field.Field)
			if !named[field.AppID] {
				named[field.AppID] = true
				serviceProblems = append(serviceProblems, neededServicesText(appDisplayName(field.AppID, versions), kind))
			}
		}
		sort.Strings(resp.Configuration.Needed)
	}
	resp.NeedsInput = len(resp.Configuration.Needed) > 0

	active, err := s.activeGuildWorkloads(r.Context(), model)
	if err != nil {
		return nil, err
	}
	resp.Running = len(active) > 0 && model.Status != store.GuildStatusStopped

	plan := &upgradePlan{response: resp, userID: userID, orgID: model.OrganizationID}
	if resp.NeedsInput {
		if len(stillNeeded) > 0 {
			resp.Errors = append(resp.Errors, "The new version needs settings this chat doesn't have: "+strings.Join(stillNeeded, ", ")+".")
		}
		resp.Errors = append(resp.Errors, serviceProblems...)
		plan.response = resp
		plan.response.Fingerprint = planFingerprint(plan)
		return plan, nil
	}

	description := model.Description
	guildID := model.ID
	launchReq := LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, GuildName: model.Name, Description: &description,
		UserID: userID, OrgID: model.OrganizationID, Configuration: values,
	}
	// The chat keeps the preset it started from while the new version still
	// has it; its title stays either way. The new version's values are never
	// applied.
	keptPreset := ""
	if record.LaunchPreset != "" {
		if manifest, ok := installManifest(appInstallForBlueprint(s.store, blueprint.ID)); ok {
			if _, found := manifest.FindLaunchPreset(record.LaunchPreset); found {
				keptPreset = record.LaunchPreset
			}
		}
	}
	launch, err := materializeBlueprintLaunchWith(s.store, blueprint, launchReq, record.Agents)
	if err == nil {
		setLaunchPresetRecord(launch.Spec, keptPreset, record.LaunchPresetTitle)
	}
	if err != nil {
		resp.Errors = append(resp.Errors, err.Error())
		// A value the person can change is the likely cause: first the
		// fields the chat never had (filled from the new version's
		// defaults), else its model and storage choices.
		resp.Configuration.Needed = fixableFields(properties, old, req.Configuration)
		resp.NeedsInput = len(resp.Configuration.Needed) > 0
		plan.response = resp
		plan.response.Fingerprint = planFingerprint(plan)
		return plan, nil
	}
	spec := launch.Spec
	// The chat keeps where its history and memory live.
	spec.Properties["execution_engine"] = model.ExecutionEngine
	spec.Properties["messaging"] = map[string]interface{}{
		"backend_module": model.BackendModule,
		"backend_class":  model.BackendClass,
		"backend_config": map[string]interface{}(model.BackendConfig),
	}
	for _, key := range []string{"state_manager", "state_manager_config"} {
		if value, ok := model.Properties[key]; ok {
			spec.Properties[key] = value
		} else {
			delete(spec.Properties, key)
		}
	}
	// The chat keeps whose defaults it reads: an update changes its app, not
	// its owner (a chat recorded with no person stays so).
	if owner, ok := model.Properties[guild.DependencyDefaultsOfProperty].(string); ok {
		guild.SetDependencyDefaultsOf(spec, owner)
	}
	// A service stays a service, stays shared with the organization if it
	// was, and keeps when it started: other chats find it by them.
	for _, key := range []string{serviceProperty, serviceSharedProperty, serviceStartedAtProperty} {
		if value, ok := model.Properties[key]; ok {
			spec.Properties[key] = value
		}
	}
	launchSpec, err := copyGuildSpec(spec)
	if err != nil {
		return nil, err
	}
	guildModel, agentModels, err := guild.BuildGuildModels(spec, s.store, model.OrganizationID, model.CreatedBy, launch.DependencyProfiles)
	if err != nil {
		resp.Errors = append(resp.Errors, err.Error())
		plan.response = resp
		plan.response.Fingerprint = planFingerprint(plan)
		return plan, nil
	}

	newRecord := readGuildAppRecord(guildModel.Properties)
	if newRecord == nil {
		return nil, fmt.Errorf("the new version's rows have no app record")
	}
	for name := range newRecord.Agents {
		if _, kept := record.Agents[name]; kept {
			resp.Agents.Kept = append(resp.Agents.Kept, name)
		} else {
			resp.Agents.Added = append(resp.Agents.Added, name)
		}
	}
	for name := range record.Agents {
		if _, ok := newRecord.Agents[name]; !ok {
			resp.Agents.Removed = append(resp.Agents.Removed, name)
		}
	}
	sort.Strings(resp.Agents.Kept)
	sort.Strings(resp.Agents.Added)
	sort.Strings(resp.Agents.Removed)
	if len(diff.Agents.Changed) > 0 {
		resp.Warnings = append(resp.Warnings, "Agents whose software changes keep their memory; they must read what the old version stored.")
	}

	requirements, err := s.evaluateRequirements(launchSpec, launch.DependencyProfiles, model.OrganizationID,
		storedEffectContext(model).withBindings(launch.Bindings))
	if err != nil {
		return nil, err
	}
	resp.Requirements, requirements.Ready = upgradeAppDependencies(&resp, requirements, guildKind(isServiceGuild(model.Properties)))
	resp.Ready = requirements.Ready && len(resp.Errors) == 0

	removeAgents := make([]string, 0, len(record.Agents))
	for _, id := range record.Agents {
		removeAgents = append(removeAgents, id)
	}
	sort.Strings(removeAgents)
	for i := range guildModel.Routes {
		guildModel.Routes[i].Guild = nil
	}
	plan.stored = storedUpgradePlan{
		Rows: store.GuildAppRows{
			Properties: guildModel.Properties, SpecData: guildModel.SpecData, DependencyMap: guildModel.DependencyMap,
			Agents: agentModels, Routes: guildModel.Routes, BlueprintID: blueprintID,
			Bindings: upgradeBindingRows(bindingRows, launch.Bindings), ReplaceBindings: true,
		},
		Spec:               spec,
		LaunchSpec:         launchSpec,
		DependencyProfiles: launch.DependencyProfiles,
		RemoveAgents:       removeAgents,
		RemoveRoutes:       append([]string{}, record.Routes...),
		RowsDigest:         appRowsDigest(model, record),
		ToBlueprint:        blueprintID,
	}
	plan.response = resp
	plan.response.Fingerprint = planFingerprint(plan)
	return plan, nil
}

// upgradeBindingRows is a guild's bindings after an update: each the new
// version's field for a service the guild already has, with the new
// version's range. The bound guild never changes.
func upgradeBindingRows(current []store.GuildBinding, bindings []serviceBinding) []store.GuildBinding {
	known := map[string]store.GuildBinding{}
	for _, row := range current {
		known[row.BoundGuildID+"\x00"+row.AppID] = row
	}
	rows := []store.GuildBinding{}
	for _, binding := range bindings {
		row, ok := known[binding.GuildID+"\x00"+binding.AppID]
		if binding.GuildID == "" || !ok {
			continue
		}
		rows = append(rows, store.GuildBinding{
			GuildID: row.GuildID, Field: binding.Field, BoundGuildID: binding.GuildID, AppID: binding.AppID,
			Version: binding.Version, Required: binding.Required, OrgID: row.OrgID,
		})
	}
	return rows
}

// fixableFields lists the configuration fields to ask for again when the
// chosen values don't make a valid chat: the fields set by neither the chat
// nor the person, else the fields that pick a dependency profile.
func fixableFields(properties, old, entered map[string]interface{}) []string {
	var fresh, profiles []string
	for key, raw := range properties {
		_, had := old[key]
		_, typed := entered[key]
		if !had && !typed {
			fresh = append(fresh, key)
		}
		if field, ok := raw.(map[string]interface{}); ok {
			if _, ok := field["x-rustic-profile"]; ok {
				profiles = append(profiles, key)
			}
		}
	}
	fields := fresh
	if len(fields) == 0 {
		fields = profiles
	}
	if fields == nil {
		return []string{}
	}
	sort.Strings(fields)
	return fields
}

func requiredFields(schema map[string]interface{}) []string {
	var fields []string
	switch required := schema["required"].(type) {
	case []interface{}:
		for _, value := range required {
			if name, ok := value.(string); ok {
				fields = append(fields, name)
			}
		}
	case []string:
		fields = append(fields, required...)
	}
	sort.Strings(fields)
	return fields
}

// planFingerprint covers what the plan was made from: the chat's app rows,
// the target version, the configuration and the requirement states.
func planFingerprint(plan *upgradePlan) string {
	inputs := struct {
		Rows          string                 `json:"rows"`
		To            string                 `json:"to"`
		Blueprint     string                 `json:"blueprint"`
		Configuration map[string]interface{} `json:"configuration"`
		Requirements  []LaunchRequirement    `json:"requirements"`
		Errors        []string               `json:"errors"`
	}{plan.stored.RowsDigest, plan.response.ToVersion, plan.response.BlueprintID, plan.response.Configuration.Values, plan.response.Requirements, plan.response.Errors}
	data, _ := json.Marshal(inputs)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// requirementsContext is the context an update's requirements are checked
// in: the bindings the guild will have after it, when the plan has them.
func (p *storedUpgradePlan) requirementsContext(model *store.GuildModel) effectContext {
	ectx := storedEffectContext(model)
	if p.Rows.ReplaceBindings {
		ectx = ectx.withBindings(bindingsFromRows(p.Rows.Bindings))
	}
	return ectx
}

// requirementsSpec is the spec an update's requirements are checked on: the
// one before binding, or the bound one for a plan stored before that was
// kept.
func (p *storedUpgradePlan) requirementsSpec() *protocol.GuildSpec {
	if p.LaunchSpec != nil {
		return p.LaunchSpec
	}
	return p.Spec
}

// copyGuildSpec is a deep copy of a spec.
func copyGuildSpec(spec *protocol.GuildSpec) (*protocol.GuildSpec, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("copy the chat's spec: %w", err)
	}
	var out protocol.GuildSpec
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("copy the chat's spec: %w", err)
	}
	return &out, nil
}
