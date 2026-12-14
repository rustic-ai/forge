package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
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
	// Effects are the implementation's effects as the evaluator sees them:
	// its id's newest declaration, on this deployment. It replaces the
	// version's own declaration the embedded Implementation carries.
	Effects []DependencyImplementationEffect `json:"effects"`
}

// DependencyImplementationEffect is one effect an implementation declares for
// this deployment, with the hash an agreement to it names.
type DependencyImplementationEffect struct {
	ID      string                 `json:"id"`
	Summary string                 `json:"summary"`
	Where   string                 `json:"where,omitempty"`
	When    map[string]interface{} `json:"when,omitempty"`
	// DeclarationSHA256 hashes the id, where and summary: what an agreement
	// covers.
	DeclarationSHA256 string `json:"declaration_sha256"`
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

// DependencyProfileListItem is a profile in the organization's list, with
// how many chats and bindings use it.
type DependencyProfileListItem struct {
	DependencyProfileResponse
	ChatCount    int `json:"chat_count"`
	BindingCount int `json:"binding_count"`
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

// implementationResponse describes a stored implementation version; catalog
// is the organization's, whose newest declaration of the id gives its
// effects.
func implementationResponse(row *store.DependencyImplementation, catalog *dependencies.Catalog, deployment Deployment) (DependencyImplementationResponse, error) {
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
		Effects: deployedImplementationEffects(catalog, impl.ID, deployment),
	}, nil
}

// deployedImplementationEffects lists the effects the evaluator reads for an
// implementation id (effect-consent.md, "Effects across versions"): its
// newest declaration (Catalog.Newest), those whose where is the deployment's
// or empty, each with the hash agreements name. Whether a profile's
// properties switch one on is the launch's to say, so when doesn't filter.
func deployedImplementationEffects(catalog *dependencies.Catalog, id string, deployment Deployment) []DependencyImplementationEffect {
	out := []DependencyImplementationEffect{}
	if catalog == nil {
		return out
	}
	newest := catalog.Newest(id)
	if newest == nil {
		return out
	}
	for _, effect := range newest.Effects {
		if !effect.AppliesTo(string(deployment)) {
			continue
		}
		out = append(out, implementationEffect(effect))
	}
	return out
}

func implementationEffect(effect registry.Effect) DependencyImplementationEffect {
	return DependencyImplementationEffect{
		ID: effect.ID, Summary: effect.Summary, Where: effect.Where, When: effect.When,
		DeclarationSHA256: effect.DeclarationSHA256(),
	}
}

// dependencyOrg is the organization a dependency request is for. The
// organization the front end vouches for (X-Forge-Effective-Org) wins, and a
// request may not name another (403). A request without it is trusted with
// the organization it names (organization_id, else the local identity's)
// only in local identity mode, where its caller owns the host; outside local
// identity mode it is refused with 403, since nothing vouches for the
// organization it names.
func (s *Server) dependencyOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	return s.requestOrg(w, r, "")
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
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list dependency implementations")
			return
		}
		deployment := s.Deployment()
		out := make([]DependencyImplementationResponse, 0, len(rows))
		for i := range rows {
			if !implementationRowAccepted(&rows[i]) {
				continue
			}
			if resp, err := implementationResponse(&rows[i], catalog, deployment); err == nil {
				out = append(out, resp)
			}
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

// implementationRowAccepted reports whether this Forge lists a stored
// implementation version: its engines are met (compatibility-policy.md).
func implementationRowAccepted(row *store.DependencyImplementation) bool {
	impl, err := dependencies.FromRecord(row)
	return err == nil && impl.ForgeAccepts()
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
		if rows[i].ID == id && implementationRowAccepted(&rows[i]) && (newest == nil || app.CompareVersions(rows[i].Version, newest.Version) > 0) {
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
		chats, err := s.store.CountProfileChats(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to count the profiles' chats")
			return
		}
		bindings := map[string]int{}
		for _, binding := range catalog.Bindings {
			bindings[binding.ProfileID]++
		}
		out := make([]DependencyProfileListItem, 0, len(rows))
		for i := range rows {
			out = append(out, DependencyProfileListItem{
				DependencyProfileResponse: profileResponse(&rows[i], catalog.Profiles[rows[i].ID], catalog.Problems[rows[i].ID]),
				ChatCount:                 chats[rows[i].ID],
				BindingCount:              bindings[rows[i].ID],
			})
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
		defer s.dependencyWrites.lock(orgID)()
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
		if _, err := profile.ResolvedNeeds(); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		existing, err := s.store.GetDependencyProfile(orgID, profileID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profile")
			return
		}
		if existing != nil {
			row.CreatedAt = existing.CreatedAt
			if !s.checkProfileChange(w, r, existing, row, profile) {
				return
			}
		}
		// OAuth is activated before saving, so a profile the provider
		// catalog refuses is never stored.
		if err := s.activateProfileOAuth(profileID, profile.Requirements); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if err := s.keepPendingVersions(orgID, profileID); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		if err := s.store.SaveDependencyProfile(row); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		s.activateVersionsOAuth(orgID, profileID)
		code := http.StatusOK
		if existing == nil {
			code = http.StatusCreated
		}
		ReplyJSON(w, code, profileResponse(row, profile, ""))
	}
}

// checkProfileChange refuses replacing a stored profile with one its
// bindings can't use: one providing another type, one whose capabilities or
// resolver needs leave a need of the installed apps newly unbound (409), or
// one whose resolver package doesn't fit the installed apps that use it. It
// answers the request when it refuses.
func (s *Server) checkProfileChange(w http.ResponseWriter, r *http.Request, existing, nextRow *store.DependencyProfile, next *dependencies.Profile) bool {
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
	// Needs compare by the keys they're injected under: a property naming
	// one (key_from_property) moves the need as surely as a new version.
	nextNeeds, err := next.ResolvedNeeds()
	if err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, err.Error())
		return false
	}
	sameNeeds := false
	if current != nil {
		currentNeeds, err := current.ResolvedNeeds()
		sameNeeds = err == nil && sameImplementationNeeds(currentNeeds, nextNeeds)
	}
	capabilitiesChanged := current != nil && !sameCapabilities(current.Capabilities, next.Capabilities)
	if current != nil && current.Package == next.Package && sameNeeds && !capabilitiesChanged {
		return true
	}
	// After the change, each agent may be bound to another stored version
	// of the profile that fits its lock (implementation-version-per-launch.md).
	after := catalog.WithSavedProfile(nextRow, next)
	if capabilitiesChanged {
		// A need the profile was bound to may want a capability it no
		// longer has: every need of the installed apps must still bind.
		problems, err := s.newlyUnbound(catalog, after, "", nil)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
			return false
		}
		if len(problems) > 0 {
			ReplyError(w, http.StatusConflict, fmt.Sprintf("with these capabilities profile %q no longer binds needs its users have: %s; bind them to another profile first", next.ID, strings.Join(problems, "; ")))
			return false
		}
	} else if !sameNeeds && len(next.Needs) > 0 {
		// The resolver's own needs changed: they must still bind for every
		// installed app that uses the profile.
		problems, err := s.resolverNeedProblems(catalog, after, next.ID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the profile's needs: "+err.Error())
			return false
		}
		if len(problems) > 0 {
			ReplyError(w, http.StatusConflict, fmt.Sprintf("profile %q's resolver needs dependencies its users can't bind: %s; bind them first", next.ID, strings.Join(problems, "; ")))
			return false
		}
	}
	if current != nil && current.Package == next.Package && sameNeeds {
		return true // the same packages: nothing new to fit
	}
	return s.replyIfUnfit(w, r, after, next.ID, "")
}

// sameCapabilities reports whether two capability lists hold the same
// capabilities, in any order.
func sameCapabilities(a, b []string) bool {
	return len(dependencies.CapabilitiesBeyond(a, b)) == 0 && len(dependencies.CapabilitiesBeyond(b, a)) == 0
}

// sameImplementationNeeds reports whether two resolvers need the same
// dependencies, in any order.
func sameImplementationNeeds(a, b []dependencies.ImplementationNeed) bool {
	if len(a) != len(b) {
		return false
	}
	count := map[dependencies.ImplementationNeed]int{}
	for _, need := range a {
		count[need]++
	}
	for _, need := range b {
		if count[need] == 0 {
			return false
		}
		count[need]--
	}
	return true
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
// the preset's capabilities as well as the implementation's. Capabilities
// the request names must be among the implementation's and its preset's
// (422 otherwise).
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
	allowedCapabilities := append([]string{}, impl.Capabilities...)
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
		allowedCapabilities = append(allowedCapabilities, preset.Capabilities...)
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
	// A profile may narrow its implementation's capabilities (a model that
	// can't use tools), never claim one neither it nor its preset has.
	if extra := dependencies.CapabilitiesBeyond(capabilities, allowedCapabilities); len(extra) > 0 {
		source := "implementation " + impl.ID
		if req.Preset != "" {
			source += " and its preset " + req.Preset
		}
		return nil, nil, http.StatusUnprocessableEntity, fmt.Errorf("capabilities %s aren't %s's; a profile's capabilities must be among them (%s)",
			strings.Join(extra, ", "), source, strings.Join(allowedCapabilities, ", "))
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

// handleDeleteDependencyProfile deletes a profile no chat uses. The
// bindings that name it move to the profile rebind_to names, which must
// provide the same type, or are deleted without one; all in one store
// transaction, so a refusal changes nothing.
func (s *Server) handleDeleteDependencyProfile() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		defer s.dependencyWrites.lock(orgID)()
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		rebindTo := strings.TrimSpace(r.URL.Query().Get("rebind_to"))
		row, err := s.store.GetDependencyProfile(orgID, profileID)
		if err != nil {
			replyProfileReadError(w, err)
			return
		}
		if !s.replyIfChatsUseProfile(w, orgID, profileID) {
			return
		}
		if rebindTo != "" && !s.checkRebind(w, r, row, rebindTo) {
			return
		}
		switch err := s.store.DeleteDependencyProfileRebinding(orgID, profileID, rebindTo); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, store.ErrProfileInUse):
			// A chat started using it after the check above.
			if s.replyIfChatsUseProfile(w, orgID, profileID) {
				ReplyError(w, http.StatusConflict, "the profile is in use by a chat")
			}
		case errors.Is(err, store.ErrNotFound):
			ReplyError(w, http.StatusNotFound, "the profile, or the profile to rebind to, was removed meanwhile")
		default:
			ReplyError(w, http.StatusInternalServerError, "failed to delete dependency profile")
		}
	}
}

// replyIfChatsUseProfile answers 409 with the profile's uses, and returns
// false, when a chat uses it.
func (s *Server) replyIfChatsUseProfile(w http.ResponseWriter, orgID, profileID string) bool {
	usage, err := s.profileUsage(orgID, profileID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read the profile's uses")
		return false
	}
	if len(usage.Chats) > 0 {
		usage.Detail = profileInUseDetail(usage)
		ReplyJSON(w, http.StatusConflict, usage)
		return false
	}
	return true
}

// checkRebind refuses moving a profile's bindings to rebindTo unless it is
// another usable profile of the organization providing the same type, whose
// packages fit the installed apps the moved bindings serve. It answers the
// request when it refuses.
func (s *Server) checkRebind(w http.ResponseWriter, r *http.Request, row *store.DependencyProfile, rebindTo string) bool {
	if rebindTo == row.ID {
		ReplyError(w, http.StatusUnprocessableEntity, "rebind_to names the profile being deleted")
		return false
	}
	catalog, err := dependencies.LoadCatalog(s.store, row.OrgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return false
	}
	target, ok := catalog.Profiles[rebindTo]
	if !ok {
		problem := firstNonEmptyString(catalog.Problems[rebindTo], "it doesn't exist")
		ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("can't rebind to profile %q: %s", rebindTo, problem))
		return false
	}
	if current := catalog.Profiles[row.ID]; current != nil {
		if current.ProvidedType != target.ProvidedType {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q provides %s, but %q provides %s; rebind to a profile of the same type", rebindTo, target.ProvidedType, row.ID, current.ProvidedType))
			return false
		}
	} else if problem, err := s.implementationTypeProblem(row, target.ProvidedType); err != nil || problem != "" {
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
		} else {
			ReplyError(w, http.StatusUnprocessableEntity, problem)
		}
		return false
	}
	moved := false
	for i := range catalog.Bindings {
		if catalog.Bindings[i].ProfileID == row.ID {
			catalog.Bindings[i].ProfileID = rebindTo
			moved = true
		}
	}
	if !moved {
		return true
	}
	delete(catalog.Profiles, row.ID)
	return s.replyIfUnfit(w, r, catalog, rebindTo, "")
}

func profileInUseDetail(usage DependencyProfileUsageResponse) string {
	var parts []string
	for _, chat := range usage.Chats {
		name := firstNonEmptyString(chat.GuildName, chat.GuildID)
		if len(chat.AgentNames) > 0 {
			parts = append(parts, fmt.Sprintf("used by chat %q (%s)", name, strings.Join(chat.AgentNames, ", ")))
		} else {
			parts = append(parts, fmt.Sprintf("offered by chat %q", name))
		}
	}
	return "the profile is in use: " + strings.Join(parts, "; ") + "; remove those chats first"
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
		defer s.dependencyWrites.lock(orgID)()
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
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("no implementation %s %s is stored", row.ImplementationID, req.Version))
			return
		} else if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the dependency implementation")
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
		if !s.checkProfileChange(w, r, row, &updated, profile) {
			return
		}
		// As a save does: OAuth is activated before saving, so a version
		// whose credentials the provider catalog refuses is never stored.
		if err := s.activateProfileOAuth(profileID, profile.Requirements); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if err := s.keepPendingVersions(orgID, profileID); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		if err := s.store.SaveDependencyProfile(&updated); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		s.activateVersionsOAuth(orgID, profileID)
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
			return fmt.Sprintf("profile %q provides %s, and the new implementation provides %s; a profile keeps its type", row.ID, current.ProvidedType, providedType), nil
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
// provide the binding's type, when it names one; the installed apps it
// serves must be left with no need newly unbound (409); and its resolver
// package must fit the installed apps whose agents the binding would serve.
func (s *Server) handleSaveDependencyBinding() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		defer s.dependencyWrites.lock(orgID)()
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
		before := *catalog
		catalog.Bindings = withBinding(catalog.Bindings, row)
		// The binding may replace one a need relies on with a profile that
		// can't take it (it lacks a capability the need wants).
		problems, err := s.newlyUnbound(&before, catalog, req.AppID, nil)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
			return
		}
		if len(problems) > 0 {
			ReplyError(w, http.StatusConflict, fmt.Sprintf("binding %s leaves needs without a binding: %s", bindingLabel(row), strings.Join(problems, "; ")))
			return
		}
		if !s.replyIfUnfit(w, r, catalog, req.ProfileID, req.AppID) {
			return
		}
		if err := s.store.SaveDependencyBinding(&row); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusConflict, fmt.Sprintf("profile %q was deleted; bind another profile", req.ProfileID))
				return
			}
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
		defer s.dependencyWrites.lock(orgID)()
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
// profiles pin versions. A profile's saved version moves only when the admin
// moves it; the new version can be bound for a chat whose lock the saved
// version doesn't fit once it passes the checks for new versions
// (implementation-version-per-launch.md, "New versions"), which start here.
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
		// A version, older or newer, may not declare effects beyond the
		// newest stored version's (effect-consent.md, "Effects across
		// versions"; implementation-version-per-launch.md).
		if impl, err := dependencies.FromRecord(row); err == nil {
			var dropped *dependencies.EffectDropError
			if err := dependencies.CheckEffectsKept(s.store, orgID, impl); errors.As(err, &dropped) {
				ReplyError(w, http.StatusUnprocessableEntity, err.Error())
				return
			} else if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to read the stored implementations")
				return
			}
		}
		if err := s.store.AddDependencyImplementation(row); err != nil {
			if errors.Is(err, store.ErrConflict) {
				ReplyError(w, http.StatusConflict, err.Error()+"; a changed implementation needs a new version")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to store the implementation")
			return
		}
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the stored implementations")
			return
		}
		s.startVersionChecks(orgID)
		resp, err := implementationResponse(row, catalog, s.Deployment())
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
	if !entry.ForgeAccepts(version.Version) {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("%s %s needs Forge %s; this is %s", entry.ID, entry.Version, entry.Engines[app.EngineForge], version.Version)
	}
	data, err := s.appStores().client.Download(r.Context(), entry.URL, entry.Size, entry.SHA256)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("download the implementation: %w", err)
	}
	pkg, err := dependencies.ReadDepPackage(data)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	if !pkg.Implementation.ForgeAccepts() {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("%s %s needs Forge %s; this is %s", pkg.Manifest.ID, pkg.Manifest.Version, pkg.Implementation.Engines[dependencies.EngineForge], version.Version)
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

// orgLocks holds one mutex per organization.
type orgLocks struct{ locks sync.Map }

// lock locks the organization's mutex and returns its unlock.
func (l *orgLocks) lock(orgID string) func() {
	value, _ := l.locks.LoadOrStore(orgID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}
