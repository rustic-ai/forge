package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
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
	// OwnRequirements are the profile's own requirements, before its
	// implementation's are merged in: what an edit shows and sends back.
	OwnRequirements protocol.CredentialRequirements `json:"own_requirements"`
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
	Level string `json:"level"`
	AppID string `json:"app_id,omitempty"`
	// Match is "key" (the default), a key default, "type", a type default:
	// it names no key and serves every need of ProvidedType, or "agent", an
	// agent default: one agent's need of an app, by its key and type
	// (agent-and-personal-defaults.md).
	Match string `json:"match,omitempty"`
	// AgentID names the agent of an agent default.
	AgentID      string `json:"agent_id,omitempty"`
	Key          string `json:"key,omitempty"`
	ProvidedType string `json:"provided_type,omitempty"`
	ProfileID    string `json:"profile_id"`
}

// DeleteDependencyProfileResponse says what went with a deleted profile:
// the people's own defaults that named it, which never block the delete.
type DeleteDependencyProfileResponse struct {
	PersonalDefaultsRemoved int64 `json:"personal_defaults_removed"`
}

// DependencyBindingResponse is a stored binding.
type DependencyBindingResponse struct {
	Level        string    `json:"level"`
	AppID        string    `json:"app_id,omitempty"`
	Match        string    `json:"match"`
	AgentID      string    `json:"agent_id,omitempty"`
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
		Properties: map[string]interface{}{}, Requirements: protocol.NewCredentialRequirements(),
		OwnRequirements: ownRequirements(row), UpdatedAt: row.UpdatedAt,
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
		userID := s.callerID(r, "")
		for i := range rows {
			// A profile is listed only for people who can see every provider
			// it signs in with.
			if profile := catalog.Profiles[rows[i].ID]; profile != nil && !s.signInsVisible(profile.Requirements, orgID, userID) {
				continue
			}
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
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
		profileID := strings.TrimSpace(r.PathValue("profile_id"))
		if profileID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "profile_id is required")
			return
		}
		var req SaveDependencyProfileRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		check := profileSaveCheck{s: s, orgID: orgID, userID: s.callerID(r, ""), admin: s.holdsOrgPermission(r, PermissionOrgDependenciesManage)}
		row, profile, status, err := s.buildProfile(orgID, profileID, req, check)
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
			// Changing a profile changes what every need bound to it
			// gets; any member may set one up (a launch's requirements
			// step does), but only an admin changes one.
			if !s.orgPermission(w, r, PermissionOrgDependenciesManage, "only an organization admin can change the organization's profiles") {
				return
			}
			row.CreatedAt = existing.CreatedAt
			if !s.checkProfileChange(w, r, existing, row, profile) {
				return
			}
		} else if !s.checkNewProfileID(w, r, orgID, row) {
			return
		}
		// OAuth is activated before saving, so a profile the provider
		// catalog refuses is never stored.
		if err := s.activateProfileOAuth(orgID, profileID, profile.Requirements); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if !write.lock(w) {
			return
		}
		if err := s.keepPendingVersions(orgID, profileID); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		if existing == nil {
			// A launch stores a system default's profile without this lock
			// (dependencies.StoreVirtualProfiles): a new profile is only
			// created, never written over one that appeared meanwhile, whose
			// chats the checks above never saw.
			if !s.createNewProfile(w, row) {
				return
			}
		} else if err := s.store.SaveDependencyProfile(row); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
			return
		}
		if !write.finish(w) {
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

// createNewProfile stores a profile the save found missing, answering 409
// when another one of its id, with other settings, was stored meanwhile. It
// answers the request when it refuses.
func (s *Server) createNewProfile(w http.ResponseWriter, row *store.DependencyProfile) bool {
	if err := s.store.CreateDependencyProfile(row); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to save dependency profile")
		return false
	}
	stored, err := s.store.GetDependencyProfile(row.OrgID, row.ID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profile")
		return false
	}
	if stored.ImplementationID != row.ImplementationID || stored.ImplementationVersion != row.ImplementationVersion ||
		!jsonEqual(stored.Properties, row.Properties) || !jsonEqual(stored.Requirements, row.Requirements) {
		ReplyError(w, http.StatusConflict, fmt.Sprintf("profile %q was created meanwhile; read it again before changing it", row.ID))
		return false
	}
	return true
}

func jsonEqual(left, right store.RawJSON) bool {
	var a, b interface{}
	_ = json.Unmarshal(left, &a)
	_ = json.Unmarshal(right, &b)
	return reflect.DeepEqual(a, b)
}

// checkNewProfileID refuses a new profile at an id a system default gives
// or names to anyone without the manage permission: its settings would be
// what every launch falling to the default gets, which only an admin sets
// (dependency-defaults.md, "Who writes defaults"). It refuses one that takes
// a virtual profile's id with another implementation to everyone: the launch
// that uses the default would find it and stop ("System defaults"). It
// answers the request when it refuses.
func (s *Server) checkNewProfileID(w http.ResponseWriter, r *http.Request, orgID string, row *store.DependencyProfile) bool {
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return false
	}
	if catalog.NamedBySystemDefault(row.ID) &&
		!s.orgPermission(w, r, PermissionOrgDependenciesManage, fmt.Sprintf("profile id %q is a system default's; only an organization admin can create it", row.ID)) {
		return false
	}
	if virtual := catalog.Virtual[row.ID]; virtual != nil && virtual.ImplementationID != row.ImplementationID {
		ReplyError(w, http.StatusConflict, fmt.Sprintf("profile id %q is the system default for %s, from %s; choose another id", row.ID, virtual.ProvidedType, virtual.ImplementationID))
		return false
	}
	return true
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
//
// check applies the profile schema's rules (profile-schema.md): who may set
// the provider, keys and sign-ins, the variables they use, and their labels.
func (s *Server) buildProfile(orgID, profileID string, req SaveDependencyProfileRequest, check profileSaveCheck) (*store.DependencyProfile, *dependencies.Profile, int, error) {
	impl, status, err := s.requestedImplementation(orgID, req)
	if err != nil {
		return nil, nil, status, err
	}
	row := &store.DependencyProfile{
		OrgID: orgID, ID: profileID, DisplayName: req.DisplayName, Description: req.Description, Provider: req.Provider,
		ImplementationID: impl.ID, ImplementationVersion: impl.Version,
	}
	properties, capabilities, aliases := req.Properties, req.Capabilities, req.Aliases
	allowedCapabilities := dependencies.AllowedCapabilities(impl)
	baseProvider, base := "", protocol.NewCredentialRequirements()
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
		baseProvider, base = preset.Provider, preset.Requirements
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
	// The profile schema's rules first, so a refusal is in the words people
	// see; then the requirements' own checks.
	if err := check.check(impl, row, &requirements, baseProvider, base); err != nil {
		var refused *refusal
		if errors.As(err, &refused) {
			return nil, nil, refused.status, err
		}
		return nil, nil, http.StatusUnprocessableEntity, err
	}
	if err := requirements.Validate(); err != nil {
		return nil, nil, http.StatusUnprocessableEntity, fmt.Errorf("requirements: %w", err)
	}
	if capabilities == nil {
		capabilities = impl.Capabilities
	}
	// A profile may narrow its implementation's capabilities (a model that
	// can't use tools), never claim one neither it nor its preset has.
	if extra := dependencies.CapabilitiesBeyond(capabilities, allowedCapabilities); len(extra) > 0 {
		source := "implementation " + impl.ID + " and its presets"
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
		if !s.orgPermission(w, r, PermissionOrgDependenciesManage, "only an organization admin can remove the organization's profiles") {
			return
		}
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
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
		if !s.checkProfileRemoval(w, orgID, profileID, rebindTo) {
			return
		}
		if !write.lock(w) {
			return
		}
		removed, err := s.store.DeleteDependencyProfileRebinding(orgID, profileID, rebindTo)
		switch {
		case err == nil:
			if write.finish(w) {
				ReplyJSON(w, http.StatusOK, DeleteDependencyProfileResponse{PersonalDefaultsRemoved: removed})
			}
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
// checkProfileRemoval refuses, 409, removing a profile when that leaves an
// installed app's need unbound: its bindings go (or move to rebindTo), and a
// system default naming it no longer applies (dependency-defaults.md,
// "Integrity"). It answers the request when it refuses.
func (s *Server) checkProfileRemoval(w http.ResponseWriter, orgID, profileID, rebindTo string) bool {
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return false
	}
	after := catalog.Clone()
	bindings := after.Bindings[:0]
	for _, binding := range after.Bindings {
		if binding.ProfileID == profileID {
			if rebindTo == "" {
				continue
			}
			binding.ProfileID = rebindTo
		}
		bindings = append(bindings, binding)
	}
	after.Bindings = bindings
	delete(after.Profiles, profileID)
	after.RefreshSystemDefaults()
	problems, err := s.newlyUnbound(catalog, after, "", nil)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
		return false
	}
	if len(problems) > 0 {
		ReplyError(w, http.StatusConflict, fmt.Sprintf("removing profile %q leaves needs without a binding: %s", profileID, strings.Join(problems, "; ")))
		return false
	}
	return true
}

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
	switch {
	case binding.Key == "":
		label = "every " + binding.ProvidedType
	case binding.ProvidedType != "":
		label += " (" + binding.ProvidedType + ")"
	}
	if binding.AgentID != "" {
		label += " of agent " + binding.AgentID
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
		if !s.orgPermission(w, r, PermissionOrgDependenciesManage, "only an organization admin can change the organization's profiles") {
			return
		}
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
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
		if err := s.activateProfileOAuth(orgID, profileID, profile.Requirements); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if !write.lock(w) {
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
		if !write.finish(w) {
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
	match := dependencies.MatchKey
	switch {
	case row.AgentID != "":
		match = dependencies.MatchAgent
	case row.Key == "":
		match = dependencies.MatchType
	}
	return DependencyBindingResponse{Level: row.Level, AppID: row.AppID, Match: match, AgentID: row.AgentID, Key: row.Key, ProvidedType: row.Type, ProfileID: row.ProfileID, UpdatedAt: row.UpdatedAt}
}

// SystemDependencyDefaultResponse is a type's system default, as the admin
// console shows it (dependency-defaults.md, "Admin").
type SystemDependencyDefaultResponse struct {
	ProvidedType     string `json:"provided_type"`
	Source           string `json:"source"`
	ProfileID        string `json:"profile_id,omitempty"`
	ProfileName      string `json:"profile_name,omitempty"`
	ImplementationID string `json:"implementation_id,omitempty"`
	Preset           string `json:"preset,omitempty"`
	Stored           bool   `json:"stored"`
	Problem          string `json:"problem,omitempty"`
}

// DependencyDefaultsResponse is the system defaults by type, the needs of
// the organization's installed apps that nothing binds, and each app's needs
// with what they resolve to.
type DependencyDefaultsResponse struct {
	System  []SystemDependencyDefaultResponse `json:"system"`
	Unbound []string                          `json:"unbound"`
	Apps    []AppNeedsResolution              `json:"apps"`
	// UnusedAgentDefaults are the agent defaults no installed app version
	// uses, each with why (agent-and-personal-defaults.md, "Agent
	// defaults").
	UnusedAgentDefaults []UnusedAgentDefault `json:"unused_agent_defaults"`
}

// UnusedAgentDefault is an agent default that serves no installed app
// version: its agent is gone, has no such need, or shares it.
type UnusedAgentDefault struct {
	AppID   string `json:"app_id"`
	AgentID string `json:"agent_id"`
	// AgentName is the agent's name, when an installed version has it.
	AgentName    string `json:"agent_name,omitempty"`
	Key          string `json:"key"`
	ProvidedType string `json:"provided_type"`
	ProfileID    string `json:"profile_id"`
	Reason       string `json:"reason"`
}

// AppNeedsResolution is an installed app version's needs, its resolvers'
// included, each with what it resolves to (dependency-defaults.md, "Admin").
type AppNeedsResolution struct {
	AppID   string           `json:"app_id"`
	Version string           `json:"version"`
	Needs   []NeedResolution `json:"needs"`
}

// NeedResolution is one need of an app, by key and type: the profile it gets
// when nothing is chosen at launch, its level and how it matched, or none,
// with why each binding was passed over.
//
// A need whose agents resolve differently has a row per agent, each naming
// its agent (agent-and-personal-defaults.md, "Forge's answer").
type NeedResolution struct {
	Key          string   `json:"key"`
	ProvidedType string   `json:"provided_type"`
	AgentNames   []string `json:"agent_names"`
	// AgentIDs are the row's agents, as AgentNames names them.
	AgentIDs []string `json:"agent_ids"`
	// Shared is set on a need the agents share: no agent default sets it.
	Shared bool `json:"shared,omitempty"`
	// AgentDefaultIDs are the row's agents an agent default can be set for:
	// those the app names by an explicit id, for a need they don't share.
	AgentDefaultIDs []string `json:"agent_default_ids"`
	// Via names the profiles whose resolvers need it.
	Via         []string `json:"via"`
	ProfileID   string   `json:"profile_id,omitempty"`
	ProfileName string   `json:"profile_name,omitempty"`
	Level       string   `json:"level,omitempty"`
	Match       string   `json:"match,omitempty"`
	Reasons     []string `json:"reasons,omitempty"`
}

func (s *Server) handleListDependencyDefaults() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
			return
		}
		out := DependencyDefaultsResponse{System: []SystemDependencyDefaultResponse{}, Unbound: []string{}}
		types := make([]string, 0, len(catalog.System))
		for providedType := range catalog.System {
			types = append(types, providedType)
		}
		sort.Strings(types)
		for _, providedType := range types {
			def := catalog.System[providedType]
			entry := SystemDependencyDefaultResponse{
				ProvidedType: providedType, Source: def.Source, ProfileID: def.ProfileID,
				ImplementationID: def.ImplementationID, Preset: def.Preset, Problem: def.Problem,
			}
			if profile := catalog.Lookup(def.ProfileID); profile != nil {
				entry.ProfileName = profile.DisplayName
				entry.Stored = !profile.Virtual
			}
			out.System = append(out.System, entry)
		}
		problems, err := s.newlyUnbound(nil, catalog, "", nil)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
			return
		}
		out.Unbound = append(out.Unbound, problems...)
		apps, err := s.appNeedResolutions(catalog)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
			return
		}
		out.Apps = apps
		if out.UnusedAgentDefaults, err = s.unusedAgentDefaults(catalog, apps); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the app's blueprints")
			return
		}
		ReplyJSON(w, http.StatusOK, out)
	}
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
		// Agent defaults only for a client that asks: an older Studio
		// would show one as the app's key default, and its delete, naming
		// no agent, would remove that instead.
		withAgents := r.URL.Query().Get("agent_defaults") == "true"
		out := make([]DependencyBindingResponse, 0, len(rows))
		for _, row := range rows {
			if row.AgentID != "" && !withAgents {
				continue
			}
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
	req.AppID, req.ProfileID, req.AgentID = strings.TrimSpace(req.AppID), strings.TrimSpace(req.ProfileID), strings.TrimSpace(req.AgentID)
	if status, err := checkBindingMatch(req.Match, req.Level, req.AgentID, req.Key, req.ProvidedType); err != nil {
		return status, err
	}
	if req.ProfileID == "" {
		return http.StatusUnprocessableEntity, fmt.Errorf("profile_id is required")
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
// checkBindingMatch checks a binding's match against its key and type: a key
// default names a key, a type default names a type and no key, and an agent
// default names an app's agent, a key and a type. Only an agent default
// names an agent.
func checkBindingMatch(match, level, agentID, key, providedType string) (int, error) {
	if match != dependencies.MatchAgent && agentID != "" {
		return http.StatusUnprocessableEntity, fmt.Errorf(`only an agent default (match "agent") names an agent_id`)
	}
	switch match {
	case dependencies.MatchAgent:
		if level != store.BindingLevelApp {
			return http.StatusUnprocessableEntity, fmt.Errorf("an agent default is set for one app: level app")
		}
		if agentID == "" || key == "" || providedType == "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("an agent default names its agent_id, key and provided_type")
		}
	case "", dependencies.MatchKey:
		if key == "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("a key default names its key")
		}
	case dependencies.MatchType:
		if key != "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("a type default names no key")
		}
		if providedType == "" {
			return http.StatusUnprocessableEntity, fmt.Errorf("a type default names its provided_type")
		}
	default:
		return http.StatusUnprocessableEntity, fmt.Errorf(`match must be "key", "type" or "agent"`)
	}
	return http.StatusOK, nil
}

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
		if !s.orgPermission(w, r, PermissionOrgDependenciesManage, "only an organization admin can set the organization's dependency defaults") {
			return
		}
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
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
		// A profile that signs in with a provider private to one person is
		// that person's: it can be their own default, never the
		// organization's or an app's (profile-schema.md, "Who can see an
		// OAuth provider").
		if provider := s.privateSignIn(orgID, profile.Requirements); provider != "" {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q signs in with %s, which is private to one person; it can only be their own default", req.ProfileID, provider))
			return
		}
		if req.AgentID != "" {
			if status, err := s.checkAgentDefault(catalog, req.AppID, req.AgentID, req.Key, req.ProvidedType); err != nil {
				ReplyError(w, status, err.Error())
				return
			}
		}
		row := store.DependencyBinding{OrgID: orgID, Level: req.Level, AppID: req.AppID, AgentID: req.AgentID, Key: req.Key, Type: req.ProvidedType, ProfileID: req.ProfileID}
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
		if !write.lock(w) {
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
		if !write.finish(w) {
			return
		}
		ReplyJSON(w, http.StatusOK, bindingResponse(row))
	}
}

// withBinding returns bindings with row in place of the one it replaces.
// withoutBinding is bindings without the one at row's level, app, key and
// type.
func withoutBinding(bindings []store.DependencyBinding, row store.DependencyBinding) []store.DependencyBinding {
	out := make([]store.DependencyBinding, 0, len(bindings))
	for _, binding := range bindings {
		if binding.Level == row.Level && binding.AppID == row.AppID && binding.AgentID == row.AgentID && binding.Key == row.Key && binding.Type == row.Type {
			continue
		}
		out = append(out, binding)
	}
	return out
}

func withBinding(bindings []store.DependencyBinding, row store.DependencyBinding) []store.DependencyBinding {
	out := make([]store.DependencyBinding, 0, len(bindings)+1)
	for _, binding := range bindings {
		if binding.Level == row.Level && binding.AppID == row.AppID && binding.AgentID == row.AgentID && binding.Key == row.Key && binding.Type == row.Type {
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
		if !s.orgPermission(w, r, PermissionOrgDependenciesManage, "only an organization admin can remove the organization's dependency defaults") {
			return
		}
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
		q := r.URL.Query()
		level, appID, key, providedType := q.Get("level"), q.Get("app_id"), strings.TrimSpace(q.Get("key")), strings.TrimSpace(q.Get("provided_type"))
		agentID := strings.TrimSpace(q.Get("agent_id"))
		if status, err := checkBindingMatch(q.Get("match"), level, agentID, key, providedType); err != nil {
			ReplyError(w, status, err.Error())
			return
		}
		// Removing a default may leave an installed app's need unbound, as
		// replacing one may (dependency-defaults.md, "Integrity").
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
			return
		}
		after := catalog.Clone()
		after.Bindings = withoutBinding(after.Bindings, store.DependencyBinding{Level: level, AppID: appID, AgentID: agentID, Key: key, Type: providedType})
		problems, err := s.newlyUnbound(catalog, after, appID, nil)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
			return
		}
		if len(problems) > 0 {
			label := bindingLabel(store.DependencyBinding{Level: level, AppID: appID, AgentID: agentID, Key: key, Type: providedType})
			ReplyError(w, http.StatusConflict, fmt.Sprintf("removing %s leaves needs without a binding: %s", label, strings.Join(problems, "; ")))
			return
		}
		if !write.lock(w) {
			return
		}
		err = s.store.DeleteDependencyBinding(orgID, level, appID, agentID, key, providedType)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "dependency binding not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to delete dependency binding")
			return
		}
		if !write.finish(w) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// mayChangeSystemDefaults refuses, 403, adding impl when it changes a type's
// system default and the caller isn't an organization admin. A member may
// add an implementation, to use it at a launch, but not one that sets what
// every launch falling to a system default gets (dependency-defaults.md,
// "Who writes defaults"). It answers the request when it refuses.
func (s *Server) mayChangeSystemDefaults(w http.ResponseWriter, r *http.Request, before, after *dependencies.Catalog, impl *dependencies.Implementation) bool {
	changed := before.SystemDefaultsChangedIn(after)
	if len(changed) == 0 {
		return true
	}
	return s.orgPermission(w, r, PermissionOrgDependenciesManage,
		fmt.Sprintf("adding %s %s changes the system default for %s; only an organization admin can add it", impl.ID, impl.Version, strings.Join(changed, ", ")))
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
		// A new implementation can change a type's system default (its
		// preset's mark, or a lower id among marks), which may leave an
		// installed app's need unbound (dependency-defaults.md, "Integrity").
		write, ok := s.beginDependencyWrite(w, orgID)
		if !ok {
			return
		}
		defer write.release()
		if impl, err := dependencies.FromRecord(row); err == nil {
			before, err := dependencies.LoadCatalog(s.store, orgID)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
				return
			}
			after := before.WithImplementation(impl)
			if !s.mayChangeSystemDefaults(w, r, before, after, impl) {
				return
			}
			problems, err := s.newlyUnbound(before, after, "", nil)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to resolve the installed apps' needs: "+err.Error())
				return
			}
			if len(problems) > 0 {
				ReplyError(w, http.StatusConflict, fmt.Sprintf("adding %s %s changes a system default and leaves needs without a binding: %s; set a default for them first", impl.ID, impl.Version, strings.Join(problems, "; ")))
				return
			}
		}
		if !write.lock(w) {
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
		if !write.finish(w) {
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

// lock takes the organization's mutex in this process, then its lock in the
// database, which every Forge node sharing it takes too, refusing with
// store.ErrDependencyWriteConflict when a write committed after expected
// was read (-1 doesn't compare). It returns the commit, which releases both.
func (l *orgLocks) lock(db store.DependencyStore, orgID string, expected int64) (func() error, error) {
	value, _ := l.locks.LoadOrStore(orgID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	commit, err := db.LockDependencyWrites(orgID, expected)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	return func() error {
		defer mu.Unlock()
		return commit()
	}, nil
}

// dependencyWrite is one change to an organization's dependency settings.
// Its checks run without a lock, against the settings as of the version
// read when it began; the lock is taken only around its writes, and refused
// when another write committed meanwhile (dependency-defaults.md,
// "Integrity"). Checks that resolve installed apps or check fits can take a
// long time; no other node waits for them.
type dependencyWrite struct {
	s       *Server
	orgID   string
	version int64
	commit  func() error
}

// beginDependencyWrite reads the version a write's checks run against,
// answering 500 when it can't.
func (s *Server) beginDependencyWrite(w http.ResponseWriter, orgID string) (*dependencyWrite, bool) {
	version, err := s.store.DependencyWriteVersion(orgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read the organization's dependency settings: "+err.Error())
		return nil, false
	}
	return &dependencyWrite{s: s, orgID: orgID, version: version}, true
}

// lock takes the write lock before the writes, answering 409 when another
// write committed after the checks read the settings, and 500 when it can't
// lock. The caller defers release, and calls finish before it answers.
func (d *dependencyWrite) lock(w http.ResponseWriter) bool {
	commit, err := d.s.dependencyWrites.lock(d.s.store, d.orgID, d.version)
	switch {
	case errors.Is(err, store.ErrDependencyWriteConflict):
		ReplyError(w, http.StatusConflict, err.Error())
		return false
	case err != nil:
		ReplyError(w, http.StatusInternalServerError, "failed to lock the organization's dependency settings: "+err.Error())
		return false
	}
	d.commit = commit
	return true
}

// finish commits the lock once the writes are done, answering 500 when the
// commit fails: the writes are stored, but other nodes may not have seen
// the count change, so the caller reports it rather than success.
func (d *dependencyWrite) finish(w http.ResponseWriter) bool {
	if d.commit == nil {
		return true
	}
	commit := d.commit
	d.commit = nil
	if err := commit(); err != nil {
		slog.Error("dependency write lock commit failed", "org", d.orgID, "error", err)
		ReplyError(w, http.StatusInternalServerError, "the change was stored, but releasing the organization's dependency lock failed: "+err.Error())
		return false
	}
	return true
}

// release commits the lock if finish didn't, for a write that stopped after
// locking. The commit then counts a write that may have changed nothing,
// which only makes a concurrent write check again.
func (d *dependencyWrite) release() {
	if d.commit == nil {
		return
	}
	commit := d.commit
	d.commit = nil
	if err := commit(); err != nil {
		slog.Error("dependency write lock release failed", "org", d.orgID, "error", err)
	}
}

// StartDependencyIntegrityCheck resolves the needs of every organization's
// installed apps as a launch that chooses nothing would, and logs each need
// left unbound: a change to Forge's configuration or to the implementations
// it ships can change system defaults while it is stopped
// (dependency-defaults.md, "Integrity"). The admin console shows the same
// needs from GET /catalog/dependency-defaults. Only the leader runs it, once
// each time this process becomes leader: a distributed Forge's leader is
// usually elected after start, and a failover leader checks too.
func (s *Server) StartDependencyIntegrityCheck(ctx context.Context) {
	ticker := time.NewTicker(s.upgradeTimes().RecoveryEvery)
	go func() {
		defer ticker.Stop()
		runEachLeadershipTerm(ctx, s.leads, ticker.C, func() { s.checkDependencyIntegrity(ctx) })
	}()
}

// runEachLeadershipTerm runs run once at the start of each term this process
// leads: now if it leads, and at each tick it has become leader since the
// last. It returns when ctx is done.
func runEachLeadershipTerm(ctx context.Context, leads func() bool, ticks <-chan time.Time, run func()) {
	var term leadershipTerm
	check := func() {
		if term.began(leads()) {
			run()
		}
	}
	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			check()
		}
	}
}

// leadershipTerm tells when this process becomes leader.
type leadershipTerm struct{ leading bool }

// began says whether leading now starts a term: leading, after not leading.
func (t *leadershipTerm) began(leading bool) bool {
	began := leading && !t.leading
	t.leading = leading
	return began
}

func (s *Server) checkDependencyIntegrity(ctx context.Context) {
	orgs, err := s.store.ListAppInstallOrgs()
	if err != nil {
		slog.Warn("dependency integrity check could not list organizations", "error", err)
		return
	}
	for _, orgID := range orgs {
		if ctx.Err() != nil {
			return
		}
		for _, problem := range s.unboundInstalledNeeds(orgID) {
			slog.Warn("an installed app has a need nothing binds", "org_id", orgID, "problem", problem)
		}
	}
}

// unboundInstalledNeeds describes the needs of an organization's installed
// app versions that a launch choosing nothing would leave unbound.
func (s *Server) unboundInstalledNeeds(orgID string) []string {
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		return []string{"dependency profiles can't be read: " + err.Error()}
	}
	installs, err := s.store.ListOrgAppInstalls(orgID, "")
	if err != nil {
		return []string{"installed apps can't be listed: " + err.Error()}
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return []string{"agent registry can't be read: " + err.Error()}
	}
	var out []string
	for i := range installs {
		install := &installs[i]
		input, _, _, err := s.installInput(reg, catalog, install)
		if err != nil {
			continue
		}
		plan, err := dependencies.Resolve(catalog, input)
		if err == nil {
			err = plan.Error()
		}
		if err != nil {
			out = append(out, fmt.Sprintf("%s %s: %v", install.Install.AppID, install.Install.Version, err))
		}
	}
	return out
}

// appNeedResolutions resolves each installed app version's needs as a launch
// that chooses nothing would. An install whose needs can't be read is left
// out: launch reports it.
func (s *Server) appNeedResolutions(catalog *dependencies.Catalog) ([]AppNeedsResolution, error) {
	out := []AppNeedsResolution{}
	installs, err := s.store.ListOrgAppInstalls(catalog.OrgID, "")
	if err != nil || len(installs) == 0 {
		return out, err
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return nil, err
	}
	for i := range installs {
		install := &installs[i]
		input, _, _, err := s.installInput(reg, catalog, install)
		if err != nil {
			continue
		}
		plan, err := dependencies.Resolve(catalog, input)
		if err != nil {
			continue
		}
		explicit, err := s.explicitAgentIDs([]store.OrgAppInstall{*install})
		if err != nil {
			return nil, err
		}
		app := AppNeedsResolution{AppID: install.Install.AppID, Version: install.Install.Version, Needs: []NeedResolution{}}
		app.Needs = needRows(plan, input, catalog, explicit)
		out = append(out, app)
	}
	return out, nil
}

// agentResult is what one agent's need resolves to.
type agentResult struct {
	agentID, name           string
	profileID, level, match string
	via                     []string
	reasons                 []string
	shared                  bool
}

// needRows lists an app version's needs, by key and type in the order the
// resolution meets them: one row for a need every agent of it resolves
// alike, else a row per agent.
func needRows(plan *dependencies.Resolution, input dependencies.Input, catalog *dependencies.Catalog, explicit map[string]bool) []NeedResolution {
	names := map[string]string{}
	for _, agent := range input.Agents {
		names[agent.ID] = agent.Name
	}
	var order []string
	results := map[string][]*agentResult{}
	result := func(key, providedType, agentID string) *agentResult {
		id := key + "\x00" + providedType
		if _, ok := results[id]; !ok {
			order = append(order, id)
		}
		for _, existing := range results[id] {
			if existing.agentID == agentID {
				return existing
			}
		}
		entry := &agentResult{agentID: agentID, name: names[agentID]}
		results[id] = append(results[id], entry)
		return entry
	}
	for _, bound := range plan.Bound {
		entry := result(bound.Need.Key, bound.Need.Type, bound.AgentID)
		entry.profileID, entry.level, entry.match = bound.ProfileID, bound.Level, bound.Match
		entry.shared = entry.shared || bound.Need.Shared()
		if bound.Via != "" && !containsString(entry.via, bound.Via) {
			entry.via = append(entry.via, bound.Via)
		}
	}
	for _, unbound := range plan.Unbound {
		for _, agentID := range unbound.AgentIDs {
			entry := result(unbound.Need.Key, unbound.Need.Type, agentID)
			entry.shared = entry.shared || unbound.Need.Shared()
			for _, via := range unbound.Via {
				if !containsString(entry.via, via) {
					entry.via = append(entry.via, via)
				}
			}
			entry.reasons = append(entry.reasons, unbound.Reasons...)
		}
	}
	rows := []NeedResolution{}
	for _, id := range order {
		key, providedType, _ := strings.Cut(id, "\x00")
		agents := results[id]
		alike := true
		for _, agent := range agents[1:] {
			if agent.profileID != agents[0].profileID || agent.level != agents[0].level || agent.match != agents[0].match {
				alike = false
				break
			}
		}
		groups := [][]*agentResult{agents}
		if !alike {
			groups = nil
			for _, agent := range agents {
				groups = append(groups, []*agentResult{agent})
			}
		}
		for _, group := range groups {
			row := NeedResolution{Key: key, ProvidedType: providedType, AgentNames: []string{}, AgentIDs: []string{}, Via: []string{}, AgentDefaultIDs: []string{}}
			first := group[0]
			row.ProfileID, row.Level, row.Match = first.profileID, first.level, first.match
			if profile := catalog.Lookup(first.profileID); profile != nil && first.profileID != "" {
				row.ProfileName = profile.DisplayName
			}
			for _, agent := range group {
				// By id: two agents may share a name, or have none.
				if !containsString(row.AgentIDs, agent.agentID) {
					name := agent.name
					if name == "" {
						name = agent.agentID
					}
					row.AgentNames = append(row.AgentNames, name)
					row.AgentIDs = append(row.AgentIDs, agent.agentID)
				}
				row.Shared = row.Shared || agent.shared
				for _, via := range agent.via {
					if !containsString(row.Via, via) {
						row.Via = append(row.Via, via)
					}
				}
				for _, reason := range agent.reasons {
					if !containsString(row.Reasons, reason) {
						row.Reasons = append(row.Reasons, reason)
					}
				}
			}
			if !row.Shared {
				for _, agentID := range row.AgentIDs {
					if explicit[agentID] {
						row.AgentDefaultIDs = append(row.AgentDefaultIDs, agentID)
					}
				}
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// agentLabel names an agent in a reason: by its name, else its id.
func agentLabel(name, id string) string {
	if name != "" {
		return name
	}
	return fmt.Sprintf("agent %q", id)
}

// unusedAgentDefaults lists the agent defaults no installed version of
// their app uses, with why.
func (s *Server) unusedAgentDefaults(catalog *dependencies.Catalog, apps []AppNeedsResolution) ([]UnusedAgentDefault, error) {
	out := []UnusedAgentDefault{}
	for _, binding := range catalog.Bindings {
		if binding.AgentID == "" {
			continue
		}
		used, hasNeed, shared := false, false, false
		for _, app := range apps {
			if app.AppID != binding.AppID {
				continue
			}
			for _, need := range app.Needs {
				if need.Key != binding.Key || need.ProvidedType != binding.Type || !containsString(need.AgentIDs, binding.AgentID) {
					continue
				}
				hasNeed = true
				shared = shared || need.Shared
				if need.Match == dependencies.MatchAgent && need.Level == dependencies.LevelApp && need.ProfileID == binding.ProfileID {
					used = true
				}
			}
		}
		if used {
			continue
		}
		installs, err := s.store.ListOrgAppInstalls(catalog.OrgID, binding.AppID)
		if err != nil {
			return nil, err
		}
		explicit, err := s.explicitAgentIDs(installs)
		if err != nil {
			return nil, err
		}
		name := s.appAgentNames(catalog.OrgID, []string{binding.AppID})[binding.AppID][binding.AgentID]
		var reason string
		switch {
		case !explicit[binding.AgentID]:
			reason = fmt.Sprintf("no installed version of the app has an agent with the id %q", binding.AgentID)
		case !hasNeed:
			reason = fmt.Sprintf("%s has no need %s (%s)", agentLabel(name, binding.AgentID), binding.Key, binding.Type)
		case shared:
			reason = fmt.Sprintf("%s is shared by the app's agents, so one agent's default can't set it", binding.Key)
		default:
			reason = "the profile doesn't fit the need; the need's reasons say why"
		}
		out = append(out, UnusedAgentDefault{AppID: binding.AppID, AgentID: binding.AgentID, AgentName: name, Key: binding.Key,
			ProvidedType: binding.Type, ProfileID: binding.ProfileID, Reason: reason})
	}
	return out, nil
}
