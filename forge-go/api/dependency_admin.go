package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// DependencyImplementationResponse is an implementation an organization
// sees: a built-in one or one it added from a store.
type DependencyImplementationResponse struct {
	dependencies.Implementation
	// Source is "builtin" or the id of the store it was added from.
	Source string `json:"source"`
	// BuiltIn is set for an implementation every organization shares.
	BuiltIn bool `json:"built_in"`
	// Signer is who signed the implementation's package, as people see it;
	// Publisher is the trusted publisher that signer belongs to.
	Signer    string    `json:"signer,omitempty"`
	Publisher string    `json:"publisher,omitempty"`
	AddedAt   time.Time `json:"added_at"`
}

// DependencyProfileResponse is an organization's profile.
type DependencyProfileResponse struct {
	ID                    string                          `json:"id"`
	DisplayName           string                          `json:"display_name"`
	Description           string                          `json:"description,omitempty"`
	Provider              string                          `json:"provider,omitempty"`
	ImplementationID      string                          `json:"implementation_id"`
	ImplementationVersion string                          `json:"implementation_version"`
	ProvidedType          string                          `json:"provided_type"`
	Capabilities          []string                        `json:"capabilities"`
	Aliases               []string                        `json:"aliases"`
	Properties            map[string]interface{}          `json:"properties"`
	Requirements          protocol.CredentialRequirements `json:"requirements"`
	// Problem says why the profile can't be used (its implementation is
	// missing), when it can't.
	Problem   string    `json:"problem,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SaveDependencyProfileRequest creates or replaces a profile.
type SaveDependencyProfileRequest struct {
	DisplayName      string `json:"display_name"`
	Description      string `json:"description,omitempty"`
	Provider         string `json:"provider,omitempty"`
	ImplementationID string `json:"implementation_id"`
	// ImplementationVersion defaults to the newest stored version.
	ImplementationVersion string `json:"implementation_version,omitempty"`
	// Preset fills in what the request leaves out from one of the
	// implementation's presets, by profile id.
	Preset       string                           `json:"preset,omitempty"`
	Capabilities []string                         `json:"capabilities,omitempty"`
	Aliases      []string                         `json:"aliases,omitempty"`
	Properties   map[string]interface{}           `json:"properties,omitempty"`
	Requirements *protocol.CredentialRequirements `json:"requirements,omitempty"`
}

// UpdateProfileImplementationRequest moves a profile to another version of
// its implementation.
type UpdateProfileImplementationRequest struct {
	Version string `json:"version"`
}

// DependencyBindingRequest binds a need to a profile, for an app or as the
// organization's default.
type DependencyBindingRequest struct {
	Level        string `json:"level"`
	AppID        string `json:"app_id,omitempty"`
	Key          string `json:"key"`
	ProvidedType string `json:"provided_type,omitempty"`
	ProfileID    string `json:"profile_id"`
}

// DependencyBindingResponse is a stored binding.
type DependencyBindingResponse struct {
	Level        string    `json:"level"`
	AppID        string    `json:"app_id,omitempty"`
	Key          string    `json:"key"`
	ProvidedType string    `json:"provided_type,omitempty"`
	ProfileID    string    `json:"profile_id"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// DependencyProfileUsageResponse says what uses a profile: the bindings
// that name it and the chats whose agents were launched with it or whose
// configuration offers it. A profile in use can't be deleted; the 409 of a
// delete carries this with a detail.
type DependencyProfileUsageResponse struct {
	Detail   string                      `json:"detail,omitempty"`
	Bindings []DependencyBindingResponse `json:"bindings"`
	Chats    []store.ProfileUse          `json:"chats"`
}

func implementationResponse(row *store.DependencyImplementation) (DependencyImplementationResponse, error) {
	impl, err := dependencies.FromRecord(row)
	if err != nil {
		return DependencyImplementationResponse{}, err
	}
	if impl.Capabilities == nil {
		impl.Capabilities = []string{}
	}
	return DependencyImplementationResponse{
		Implementation: *impl, Source: row.Source, BuiltIn: row.OrgID == "",
		Signer: row.Signer, Publisher: row.Publisher, AddedAt: row.AddedAt,
	}, nil
}

// dependencyOrg is the organization a dependency request is for. The
// organization the front end vouches for (X-Forge-Effective-Org) wins, and a
// request may not name another; without one, the request's
// organization_id, else the local identity's.
func (s *Server) dependencyOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	named := requestOrgID(r)
	if effective := strings.TrimSpace(r.Header.Get("X-Forge-Effective-Org")); effective != "" {
		if named != "" && named != effective {
			ReplyError(w, http.StatusForbidden, "the request names another organization")
			return "", false
		}
		return effective, true
	}
	if named == "" && s.localUI != nil && s.configurationError == nil {
		named = s.localUI.org.ID
	}
	if named == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "organization_id is required")
		return "", false
	}
	return named, true
}

func (s *Server) handleListDependencyImplementations() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		rows, err := s.store.ListOrgDependencyImplementations(orgID, strings.TrimSpace(r.URL.Query().Get("provided_type")))
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list dependency implementations")
			return
		}
		out := make([]DependencyImplementationResponse, 0, len(rows))
		for i := range rows {
			if resp, err := implementationResponse(&rows[i]); err == nil {
				out = append(out, resp)
			}
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

// newestImplementation returns the newest version of an implementation the
// organization sees.
func (s *Server) newestImplementation(orgID, id string) (*store.DependencyImplementation, error) {
	rows, err := s.store.ListOrgDependencyImplementations(orgID, "")
	if err != nil {
		return nil, err
	}
	var newest *store.DependencyImplementation
	for i := range rows {
		if rows[i].ID == id && (newest == nil || app.CompareVersions(rows[i].Version, newest.Version) > 0) {
			newest = &rows[i]
		}
	}
	if newest == nil {
		return nil, store.ErrNotFound
	}
	return newest, nil
}

// profileResponse describes a profile row; profile is it combined with its
// implementation, or nil with problem saying why it can't be.
func profileResponse(row *store.DependencyProfile, profile *dependencies.Profile, problem string) DependencyProfileResponse {
	resp := DependencyProfileResponse{
		ID: row.ID, DisplayName: row.DisplayName, Description: row.Description, Provider: row.Provider,
		ImplementationID: row.ImplementationID, ImplementationVersion: row.ImplementationVersion,
		Capabilities: append([]string{}, row.Capabilities...), Aliases: append([]string{}, row.Aliases...),
		Properties: map[string]interface{}{}, Requirements: protocol.NewCredentialRequirements(), UpdatedAt: row.UpdatedAt,
		Problem: problem,
	}
	if profile == nil {
		return resp
	}
	resp.ProvidedType = profile.ProvidedType
	resp.Capabilities = append([]string{}, profile.Capabilities...)
	resp.Requirements = profile.Requirements
	if profile.Properties != nil {
		resp.Properties = profile.Properties
	}
	return resp
}

// loadedProfileResponse describes one stored profile, reading its
// implementation.
func (s *Server) loadedProfileResponse(row *store.DependencyProfile) DependencyProfileResponse {
	profile, err := dependencies.LoadProfile(s.store, row.OrgID, row.ID)
	if err != nil {
		return profileResponse(row, nil, err.Error())
	}
	return profileResponse(row, profile, "")
}

func (s *Server) handleListDependencyProfiles() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		rows, err := s.store.ListDependencyProfiles(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list dependency profiles")
			return
		}
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
			return
		}
		out := make([]DependencyProfileResponse, 0, len(rows))
		for i := range rows {
			out = append(out, profileResponse(&rows[i], catalog.Profiles[rows[i].ID], catalog.Problems[rows[i].ID]))
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

func (s *Server) handleSaveDependencyProfile() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		if profileID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "profile_id is required")
			return
		}
		var req SaveDependencyProfileRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		row, profile, status, err := s.buildProfile(orgID, profileID, req)
		if err != nil {
			ReplyError(w, status, err.Error())
			return
		}
		existing, err := s.store.GetDependencyProfile(orgID, profileID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profile")
			return
		}
		if existing != nil {
			row.CreatedAt = existing.CreatedAt
			if !s.checkProfileChange(w, r, existing, profile) {
				return
			}
		}
		// OAuth is activated before saving, so a profile the provider
		// catalog refuses is never stored.
		if err := s.activateProfileOAuth(profileID, profile.Requirements); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if err := s.store.SaveDependencyProfile(row); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		code := http.StatusOK
		if existing == nil {
			code = http.StatusCreated
		}
		ReplyJSON(w, code, profileResponse(row, profile, ""))
	}
}

// checkProfileChange refuses replacing a stored profile with one its
// bindings can't use: one providing another type, or one whose resolver
// package doesn't fit the installed apps that use it. It answers the request
// when it refuses.
func (s *Server) checkProfileChange(w http.ResponseWriter, r *http.Request, existing *store.DependencyProfile, next *dependencies.Profile) bool {
	catalog, err := dependencies.LoadCatalog(s.store, existing.OrgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return false
	}
	if problem := bindingTypeProblem(catalog, existing, next.ProvidedType); problem != "" {
		ReplyError(w, http.StatusConflict, problem)
		return false
	}
	current := catalog.Profiles[existing.ID]
	if current != nil && current.Package == next.Package {
		return true
	}
	catalog.Profiles[next.ID] = next
	delete(catalog.Problems, next.ID)
	return s.replyIfUnfit(w, r, catalog, next.ID, "")
}

// bindingTypeProblem says why a profile can't provide providedType: the
// type it provides now, or a typed binding of it, wants another.
func bindingTypeProblem(catalog *dependencies.Catalog, row *store.DependencyProfile, providedType string) string {
	if current := catalog.Profiles[row.ID]; current != nil && current.ProvidedType != providedType {
		return fmt.Sprintf("profile %q provides %s; a profile can't change the type it provides, since its bindings and chats rely on it: create another profile", row.ID, current.ProvidedType)
	}
	for _, binding := range catalog.Bindings {
		if binding.ProfileID == row.ID && binding.Type != "" && binding.Type != providedType {
			return fmt.Sprintf("profile %q is bound as %s (%s), not %s", row.ID, binding.Type, bindingLabel(binding), providedType)
		}
	}
	return ""
}

// buildProfile turns a save request into a profile row and the profile it
// makes, checking its implementation exists for the organization and its
// properties and credentials are valid. A profile made from a preset takes
// the preset's capabilities as well as the implementation's.
func (s *Server) buildProfile(orgID, profileID string, req SaveDependencyProfileRequest) (*store.DependencyProfile, *dependencies.Profile, int, error) {
	impl, status, err := s.requestedImplementation(orgID, req)
	if err != nil {
		return nil, nil, status, err
	}
	row := &store.DependencyProfile{
		OrgID: orgID, ID: profileID, DisplayName: req.DisplayName, Description: req.Description, Provider: req.Provider,
		ImplementationID: impl.ID, ImplementationVersion: impl.Version,
	}
	properties, capabilities, aliases := req.Properties, req.Capabilities, req.Aliases
	requirements := protocol.NewCredentialRequirements()
	if req.Requirements != nil {
		requirements = *req.Requirements
	}
	if req.Preset != "" {
		preset := impl.Preset(req.Preset)
		if preset == nil {
			return nil, nil, http.StatusUnprocessableEntity, fmt.Errorf("implementation %s has no preset %q", impl.ID, req.Preset)
		}
		if properties == nil {
			properties = preset.Properties
		}
		row.DisplayName = firstNonEmptyString(row.DisplayName, preset.DisplayName)
		row.Description = firstNonEmptyString(row.Description, preset.Description)
		row.Provider = firstNonEmptyString(row.Provider, preset.Provider)
		if capabilities == nil {
			capabilities = joinCapabilities(impl.Capabilities, preset.Capabilities)
		}
		if aliases == nil {
			aliases = preset.Aliases
		}
		if req.Requirements == nil {
			requirements = preset.Requirements
		}
	}
	row.DisplayName = firstNonEmptyString(row.DisplayName, profileID)
	if properties == nil {
		properties = map[string]interface{}{}
	}
	if err := impl.ValidateProperties(properties); err != nil {
		return nil, nil, http.StatusUnprocessableEntity, err
	}
	requirements.Normalize()
	if err := requirements.Validate(); err != nil {
		return nil, nil, http.StatusUnprocessableEntity, fmt.Errorf("requirements: %w", err)
	}
	if capabilities == nil {
		capabilities = impl.Capabilities
	}
	propertiesJSON, _ := json.Marshal(properties)
	requirementsJSON, _ := json.Marshal(requirements)
	row.Properties, row.Requirements = store.RawJSON(propertiesJSON), store.RawJSON(requirementsJSON)
	row.Capabilities = store.JSONBStringList(append([]string{}, capabilities...))
	row.Aliases = store.JSONBStringList(append([]string{}, aliases...))
	profile, err := dependencies.BuildProfile(row, impl)
	if err != nil {
		return nil, nil, http.StatusUnprocessableEntity, err
	}
	return row, profile, http.StatusOK, nil
}

// requestedImplementation reads the implementation version a profile
// request names, the newest when it names none.
func (s *Server) requestedImplementation(orgID string, req SaveDependencyProfileRequest) (*dependencies.Implementation, int, error) {
	implID := strings.TrimSpace(req.ImplementationID)
	if implID == "" {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("implementation_id is required")
	}
	var row *store.DependencyImplementation
	var err error
	if version := strings.TrimSpace(req.ImplementationVersion); version != "" {
		row, err = s.store.GetOrgDependencyImplementation(orgID, implID, version)
	} else {
		row, err = s.newestImplementation(orgID, implID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("no implementation %s is stored", strings.TrimSpace(implID+" "+strings.TrimSpace(req.ImplementationVersion)))
	}
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to read implementation %s", implID)
	}
	impl, err := dependencies.FromRecord(row)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return impl, http.StatusOK, nil
}

func joinCapabilities(parts ...[]string) []string {
	out := []string{}
	for _, part := range parts {
		for _, capability := range part {
			if !containsFold(out, capability) {
				out = append(out, capability)
			}
		}
	}
	return out
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// profileUsage lists what uses a profile.
func (s *Server) profileUsage(orgID, profileID string) (DependencyProfileUsageResponse, error) {
	usage := DependencyProfileUsageResponse{Bindings: []DependencyBindingResponse{}, Chats: []store.ProfileUse{}}
	bindings, err := s.store.ListDependencyBindings(orgID)
	if err != nil {
		return usage, err
	}
	for _, binding := range bindings {
		if binding.ProfileID == profileID {
			usage.Bindings = append(usage.Bindings, bindingResponse(binding))
		}
	}
	chats, err := s.store.ListProfileUses(orgID, profileID)
	if err != nil {
		return usage, err
	}
	usage.Chats = append(usage.Chats, chats...)
	return usage, nil
}

func (s *Server) handleDependencyProfileUsage() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		if _, err := s.store.GetDependencyProfile(orgID, profileID); err != nil {
			replyProfileReadError(w, err)
			return
		}
		usage, err := s.profileUsage(orgID, profileID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the profile's uses")
			return
		}
		ReplyJSON(w, http.StatusOK, usage)
	}
}

func (s *Server) handleDeleteDependencyProfile() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		usage, err := s.profileUsage(orgID, profileID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the profile's uses")
			return
		}
		if len(usage.Bindings) > 0 || len(usage.Chats) > 0 {
			usage.Detail = profileInUseDetail(usage)
			ReplyJSON(w, http.StatusConflict, usage)
			return
		}
		if err := s.store.DeleteDependencyProfile(orgID, profileID); err != nil {
			replyProfileReadError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func profileInUseDetail(usage DependencyProfileUsageResponse) string {
	var parts []string
	for _, binding := range usage.Bindings {
		parts = append(parts, "bound to "+bindingDescription(binding))
	}
	for _, chat := range usage.Chats {
		name := firstNonEmptyString(chat.GuildName, chat.GuildID)
		if len(chat.AgentNames) > 0 {
			parts = append(parts, fmt.Sprintf("used by chat %q (%s)", name, strings.Join(chat.AgentNames, ", ")))
		} else {
			parts = append(parts, fmt.Sprintf("offered by chat %q", name))
		}
	}
	return "the profile is in use: " + strings.Join(parts, "; ") + "; rebind those needs and remove those chats first"
}

func replyProfileReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		ReplyError(w, http.StatusNotFound, "dependency profile not found")
		return
	}
	ReplyError(w, http.StatusInternalServerError, "failed to read dependency profile")
}

func bindingLabel(binding store.DependencyBinding) string {
	return bindingDescription(bindingResponse(binding))
}

func bindingDescription(binding DependencyBindingResponse) string {
	label := binding.Key
	if binding.ProvidedType != "" {
		label += " (" + binding.ProvidedType + ")"
	}
	if binding.Level == store.BindingLevelApp {
		return label + " for app " + binding.AppID
	}
	return label + " by default"
}

// handleUpdateProfileImplementation moves a profile to another version of
// its implementation, as an admin's explicit update. The new version must
// provide the type the profile provides (or, when its current version can't
// be read, the type its bindings name), accept the profile's properties and
// fit the installed apps that use it.
func (s *Server) handleUpdateProfileImplementation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		var req UpdateProfileImplementationRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		row, err := s.store.GetDependencyProfile(orgID, profileID)
		if err != nil {
			replyProfileReadError(w, err)
			return
		}
		nextRow, err := s.store.GetOrgDependencyImplementation(orgID, row.ImplementationID, strings.TrimSpace(req.Version))
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("no implementation %s %s is stored", row.ImplementationID, req.Version))
			return
		}
		if problem, err := s.implementationTypeProblem(row, nextRow.ProvidedType); err != nil || problem != "" {
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			} else {
				ReplyError(w, http.StatusUnprocessableEntity, problem)
			}
			return
		}
		impl, err := dependencies.FromRecord(nextRow)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		updated := *row
		updated.ImplementationVersion = impl.Version
		profile, err := dependencies.BuildProfile(&updated, impl)
		if err == nil {
			err = impl.ValidateProperties(profile.Properties)
		}
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if !s.checkProfileChange(w, r, row, profile) {
			return
		}
		if err := s.store.SaveDependencyProfile(&updated); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		ReplyJSON(w, http.StatusOK, profileResponse(&updated, profile, ""))
	}
}

// implementationTypeProblem says why a profile can't move to an
// implementation providing providedType. The type it must keep is its current
// implementation's; when that can't be read, the types its bindings name; a
// profile with neither can't be checked and isn't moved.
func (s *Server) implementationTypeProblem(row *store.DependencyProfile, providedType string) (string, error) {
	current, err := s.store.GetOrgDependencyImplementation(row.OrgID, row.ImplementationID, row.ImplementationVersion)
	switch {
	case err == nil:
		if current.ProvidedType != providedType {
			return fmt.Sprintf("%s provides %s, not %s", row.ImplementationID, providedType, current.ProvidedType), nil
		}
		return "", nil
	case !errors.Is(err, store.ErrNotFound):
		return "", fmt.Errorf("failed to read implementation %s %s", row.ImplementationID, row.ImplementationVersion)
	}
	bindings, err := s.store.ListDependencyBindings(row.OrgID)
	if err != nil {
		return "", fmt.Errorf("failed to read dependency bindings")
	}
	checked := false
	for _, binding := range bindings {
		if binding.ProfileID != row.ID || binding.Type == "" {
			continue
		}
		if binding.Type != providedType {
			return fmt.Sprintf("profile %q is bound as %s (%s), not %s", row.ID, binding.Type, bindingLabel(binding), providedType), nil
		}
		checked = true
	}
	if !checked {
		return fmt.Sprintf("the type profile %q provides can't be checked (implementation %s %s is missing); save the profile again instead", row.ID, row.ImplementationID, row.ImplementationVersion), nil
	}
	return "", nil
}

func bindingResponse(row store.DependencyBinding) DependencyBindingResponse {
	return DependencyBindingResponse{Level: row.Level, AppID: row.AppID, Key: row.Key, ProvidedType: row.Type, ProfileID: row.ProfileID, UpdatedAt: row.UpdatedAt}
}

func (s *Server) handleListDependencyBindings() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		rows, err := s.store.ListDependencyBindings(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list dependency bindings")
			return
		}
		appID := strings.TrimSpace(r.URL.Query().Get("app_id"))
		out := make([]DependencyBindingResponse, 0, len(rows))
		for _, row := range rows {
			if appID == "" || row.AppID == appID {
				out = append(out, bindingResponse(row))
			}
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

// validateBindingRequest checks a binding's level, app and key, and that an
// app binding names an app installed for the organization.
func (s *Server) validateBindingRequest(orgID string, req *DependencyBindingRequest) (int, error) {
	req.Key, req.ProvidedType = strings.TrimSpace(req.Key), strings.TrimSpace(req.ProvidedType)
	req.AppID, req.ProfileID = strings.TrimSpace(req.AppID), strings.TrimSpace(req.ProfileID)
	if req.Key == "" || req.ProfileID == "" {
		return http.StatusUnprocessableEntity, fmt.Errorf("key and profile_id are required")
	}
	switch req.Level {
	case store.BindingLevelOrg:
		if req.AppID != "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("an organization default names no app_id")
		}
		return http.StatusOK, nil
	case store.BindingLevelApp:
		if req.AppID == "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("an app binding names its app_id")
		}
		return s.checkAppInstalled(orgID, req.AppID)
	}
	return http.StatusUnprocessableEntity, fmt.Errorf(`level must be "org" or "app"`)
}

// checkAppInstalled refuses an app the organization hasn't installed.
func (s *Server) checkAppInstalled(orgID, appID string) (int, error) {
	installs, err := s.store.ListOrgAppInstalls(orgID, appID)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("failed to read installed apps")
	}
	if len(installs) == 0 {
		return http.StatusUnprocessableEntity, fmt.Errorf("app %s isn't installed for this organization", appID)
	}
	return http.StatusOK, nil
}

// handleSaveDependencyBinding binds a need to a profile. The profile must
// provide the binding's type, when it names one, and its resolver package
// must fit the installed apps whose agents the binding would serve.
func (s *Server) handleSaveDependencyBinding() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		var req DependencyBindingRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if status, err := s.validateBindingRequest(orgID, &req); err != nil {
			ReplyError(w, status, err.Error())
			return
		}
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
			return
		}
		profile, ok := catalog.Profiles[req.ProfileID]
		if !ok {
			problem := firstNonEmptyString(catalog.Problems[req.ProfileID], "it doesn't exist")
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q can't be used: %s", req.ProfileID, problem))
			return
		}
		if req.ProvidedType != "" && profile.ProvidedType != req.ProvidedType {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q provides %s, not %s", req.ProfileID, profile.ProvidedType, req.ProvidedType))
			return
		}
		row := store.DependencyBinding{OrgID: orgID, Level: req.Level, AppID: req.AppID, Key: req.Key, Type: req.ProvidedType, ProfileID: req.ProfileID}
		catalog.Bindings = withBinding(catalog.Bindings, row)
		if !s.replyIfUnfit(w, r, catalog, req.ProfileID, req.AppID) {
			return
		}
		if err := s.store.SaveDependencyBinding(&row); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency binding")
			return
		}
		ReplyJSON(w, http.StatusOK, bindingResponse(row))
	}
}

// withBinding returns bindings with row in place of the one it replaces.
func withBinding(bindings []store.DependencyBinding, row store.DependencyBinding) []store.DependencyBinding {
	out := make([]store.DependencyBinding, 0, len(bindings)+1)
	for _, binding := range bindings {
		if binding.Level == row.Level && binding.AppID == row.AppID && binding.Key == row.Key && binding.Type == row.Type {
			continue
		}
		out = append(out, binding)
	}
	return append(out, row)
}

func (s *Server) handleDeleteDependencyBinding() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		err := s.store.DeleteDependencyBinding(orgID, q.Get("level"), q.Get("app_id"), q.Get("key"), q.Get("provided_type"))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "dependency binding not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to delete dependency binding")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// AddDependencyImplementationRequest names an implementation version in an
// added store's catalog.
type AddDependencyImplementationRequest struct {
	StoreID string `json:"store_id"`
	ID      string `json:"id"`
	Version string `json:"version"`
}

// handleAddDependencyImplementation fetches a .rdep package from one of the
// organization's stores, checks its hash and layout, requires a signature
// from a trusted publisher whatever the app trust mode (an implementation
// runs code in every agent bound to it), and stores the implementation for
// the organization. A version already stored with other content is refused:
// profiles pin versions. Profiles then use it explicitly; nothing moves to a
// new version on its own.
func (s *Server) handleAddDependencyImplementation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		var req AddDependencyImplementationRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		row, status, err := s.fetchImplementation(r, orgID, req)
		if err != nil {
			ReplyError(w, status, err.Error())
			return
		}
		if err := s.store.AddDependencyImplementation(row); err != nil {
			if errors.Is(err, store.ErrConflict) {
				ReplyError(w, http.StatusConflict, err.Error()+"; a changed implementation needs a new version")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to store the implementation")
			return
		}
		resp, err := implementationResponse(row)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusCreated, resp)
	}
}

// fetchImplementation downloads and verifies the implementation a request
// names, returning the organization's row for it.
func (s *Server) fetchImplementation(r *http.Request, orgID string, req AddDependencyImplementationRequest) (*store.DependencyImplementation, int, error) {
	source, err := s.store.GetAppStoreSource(orgID, strings.TrimSpace(req.StoreID))
	if errors.Is(err, store.ErrNotFound) {
		return nil, http.StatusNotFound, fmt.Errorf("store not found")
	}
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to read store")
	}
	parsed := parseStore(*source)
	if parsed.catalog == nil {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("the store has no catalog yet; refresh it")
	}
	entry := parsed.catalog.Dependency(strings.TrimSpace(req.ID), strings.TrimSpace(req.Version))
	if entry == nil {
		return nil, http.StatusNotFound, fmt.Errorf("the store has no dependency %s %s", req.ID, req.Version)
	}
	data, err := s.appStores().client.Download(r.Context(), entry.URL, entry.Size, entry.SHA256)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("download the implementation: %w", err)
	}
	pkg, err := dependencies.ReadDepPackage(data)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	if pkg.Manifest.ID != entry.ID || pkg.Manifest.Version != entry.Version {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("the store's package is %s %s, not %s %s", pkg.Manifest.ID, pkg.Manifest.Version, entry.ID, entry.Version)
	}
	trust, err := dependencies.VerifyTrusted(r.Context(), pkg)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	signer := ""
	if trust.Signer != nil {
		signer = trust.Signer.Display
	}
	row, err := pkg.Implementation.Record(source.ID, signer, trust.Publisher)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	row.OrgID = orgID
	return row, http.StatusOK, nil
}
