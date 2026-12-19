package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// OAuth providers an organization's admin adds by their URL
// (oauth-providers.md §3–§5). They live in the oauth_providers table, keyed
// by organization and id; the manager reads them through oauthProviderSource.

// oauthProviderSource is the database as the OAuth manager reads stored
// providers.
type oauthProviderSource struct {
	db store.OAuthProviderStore
}

func (p oauthProviderSource) GetOAuthProvider(orgID, id string) (*oauth.StoredProvider, error) {
	row, err := p.db.GetOAuthProvider(orgID, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, oauth.ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	sp := storedProviderOf(row)
	return &sp, nil
}

func (p oauthProviderSource) ListOAuthProviders(orgID string) ([]oauth.StoredProvider, error) {
	rows, err := p.db.ListOAuthProviders(orgID)
	if err != nil {
		return nil, err
	}
	out := make([]oauth.StoredProvider, 0, len(rows))
	for i := range rows {
		out = append(out, storedProviderOf(&rows[i]))
	}
	return out, nil
}

func storedProviderOf(row *store.OAuthProvider) oauth.StoredProvider {
	return oauth.StoredProvider{
		OrgID: row.OrgID, ID: row.ID, Name: row.Name, URL: row.URL, Scopes: append([]string{}, row.Scopes...),
		AuthURL: row.AuthURL, TokenURL: row.TokenURL, UsePKCE: row.UsePKCE, ClientID: row.ClientID,
		Revision: row.Revision, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt,
	}
}

func rowOf(sp *oauth.StoredProvider) *store.OAuthProvider {
	return &store.OAuthProvider{
		OrgID: sp.OrgID, ID: sp.ID, Name: sp.Name, URL: sp.URL, Scopes: store.JSONBStringList(append([]string{}, sp.Scopes...)),
		AuthURL: sp.AuthURL, TokenURL: sp.TokenURL, UsePKCE: sp.UsePKCE, ClientID: sp.ClientID,
		CreatedBy: sp.CreatedBy, CreatedAt: sp.CreatedAt,
	}
}

// OAuthProviderRequest adds or edits a stored provider. Only these fields are
// taken; any other, such as redirectUrl, authParams or visibility, is refused.
type OAuthProviderRequest struct {
	ID     string   `json:"id,omitempty"`
	Name   string   `json:"name"`
	URL    string   `json:"url"`
	Scopes []string `json:"scopes,omitempty"`
	// AuthURL and TokenURL are for a URL that publishes no metadata.
	AuthURL  string `json:"authUrl,omitempty"`
	TokenURL string `json:"tokenUrl,omitempty"`
	// UsePKCE is the PKCE switch for a URL that publishes no metadata
	// (default true). With metadata, Forge reads it from the metadata.
	UsePKCE *bool `json:"usePkce,omitempty"`
	// ClientID is for a provider that doesn't register clients itself.
	ClientID string `json:"clientId,omitempty"`
}

// refusedProviderFields are fields a stored provider never takes
// (oauth-providers.md §3, "Rules"), by every spelling a caller might use.
var refusedProviderFields = map[string]string{
	"redirectUrl": "redirectUrl", "redirect_url": "redirectUrl",
	"authParams": "authParams", "auth_params": "authParams",
	"visibility": "visibility", "organizations": "organizations", "owner": "owner",
	"signIn": "signIn", "sign_in": "signIn",
	"resourceUrl": "resourceUrl", "resource_url": "resourceUrl",
	"useDcrp": "useDcrp", "use_dcrp": "useDcrp",
	"clientSecret": "clientSecret", "client_secret": "clientSecret",
}

// decodeProviderRequest reads an add or edit, refusing with 422 a field a
// stored provider never takes and any field it doesn't know.
func decodeProviderRequest(w http.ResponseWriter, r *http.Request) (*OAuthProviderRequest, bool) {
	var raw map[string]json.RawMessage
	body, err := readLimitedBody(r)
	if err == nil {
		err = json.Unmarshal(body, &raw)
	}
	if err != nil || raw == nil {
		ReplyError(w, http.StatusUnprocessableEntity, "the request body must be a JSON object")
		return nil, false
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if field, refused := refusedProviderFields[name]; refused {
			if field == "clientSecret" {
				ReplyError(w, http.StatusUnprocessableEntity, "a client secret is never stored; it is asked for at each Connect")
				return nil, false
			}
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("a provider added here can't set %s", field))
			return nil, false
		}
	}
	var req OAuthProviderRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, "invalid provider: "+err.Error())
		return nil, false
	}
	return &req, true
}

// readLimitedBody reads a request body of at most 64 KiB.
func readLimitedBody(r *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	n, err := buf.ReadFrom(http.MaxBytesReader(nil, r.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("request body required")
	}
	return buf.Bytes(), nil
}

// OAuthProviderDefinition is a stored provider as the API returns it.
type OAuthProviderDefinition struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	URL      string   `json:"url"`
	Scopes   []string `json:"scopes"`
	AuthURL  string   `json:"authUrl,omitempty"`
	TokenURL string   `json:"tokenUrl,omitempty"`
	UsePKCE  bool     `json:"usePkce"`
	ClientID string   `json:"clientId,omitempty"`
	// Discovered: the endpoints come from the URL's metadata.
	Discovered bool `json:"discovered"`
	// RequiresClientSecret: the secret is asked for at each Connect.
	RequiresClientSecret bool `json:"requiresClientSecret"`
	// Replaced: the host file now defines the id and wins; this one may only
	// be removed.
	Replaced  bool      `json:"replaced"`
	Revision  int64     `json:"revision"`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (s *Server) providerDefinition(row *store.OAuthProvider) OAuthProviderDefinition {
	sp := storedProviderOf(row)
	return OAuthProviderDefinition{
		ID: row.ID, Name: row.Name, URL: row.URL, Scopes: append([]string{}, sp.Scopes...),
		AuthURL: row.AuthURL, TokenURL: row.TokenURL, UsePKCE: row.UsePKCE, ClientID: row.ClientID,
		Discovered:           sp.Discovered(),
		RequiresClientSecret: row.ClientID != "" && !row.UsePKCE,
		Replaced:             s.oauthManager.HostDefines(row.ID),
		Revision:             row.Revision, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// OAuthProviderRefusal is a 409 for a provider id that is taken, an edit of
// a replaced provider, or a remove or scope drop refused while something
// needs the provider, in the shape of ServiceRequiredError.
type OAuthProviderRefusal struct {
	// Code is provider_id_taken, provider_replaced, provider_in_use or
	// scope_in_use.
	Code       string                `json:"code"`
	Detail     string                `json:"detail"`
	RequiredBy []OAuthProviderNeeder `json:"required_by,omitempty"`
}

// OAuthProviderNeeder is something that needs a provider: a profile whose
// requirements name it, or a running chat whose agents do.
type OAuthProviderNeeder struct {
	// Kind is profile or chat.
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// providerOrg is oauthOrg for the provider routes, which also need the
// database and org.integrations.manage.
func (s *Server) providerOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	orgID, ok := s.oauthOrg(w, r)
	if !ok {
		return "", false
	}
	if s.store == nil {
		ReplyError(w, http.StatusNotFound, "stored OAuth providers need Forge's database")
		return "", false
	}
	if !s.orgPermission(w, r, PermissionOrgIntegrationsManage, "only an organization admin can add, edit or remove the organization's OAuth providers") {
		return "", false
	}
	return orgID, true
}

// OAuthDiscoverRequest is the URL to check.
type OAuthDiscoverRequest struct {
	URL string `json:"url"`
}

// OAuthDiscoverResponse is what a provider's URL publishes and what the form
// still needs (oauth-providers.md §3, "What the form then asks for").
type OAuthDiscoverResponse struct {
	URL string `json:"url"`
	// Status is found, no_metadata (the URL answered without usable
	// metadata) or unreachable (it never answered, or is an address this
	// Forge doesn't connect to).
	Status string `json:"status"`
	// Detail says why there is no metadata; never a response body.
	Detail string `json:"detail,omitempty"`
	// Kind is protected_resource, authorization_server or openid_connect.
	Kind                  string   `json:"kind,omitempty"`
	Issuer                string   `json:"issuer,omitempty"`
	AuthorizationEndpoint string   `json:"authorizationEndpoint,omitempty"`
	TokenEndpoint         string   `json:"tokenEndpoint,omitempty"`
	SupportsDCR           bool     `json:"supportsDcr"`
	SupportsPKCE          bool     `json:"supportsPkce"`
	ScopesSupported       []string `json:"scopesSupported"`
	// NeedsEndpoints: the form asks for the authorization and token URLs and
	// the PKCE switch.
	NeedsEndpoints bool `json:"needsEndpoints"`
	// NeedsClientID: the form asks for the Client ID.
	NeedsClientID bool `json:"needsClientId"`
	// RequiresClientSecret: with what was found, the secret will be asked for
	// at each Connect when a Client ID is given (no S256 listed). Without
	// metadata it follows the form's PKCE switch.
	RequiresClientSecret bool `json:"requiresClientSecret"`
}

// handleDiscoverOAuthProvider is POST
// /oauth/organizations/{org_id}/providers/discover.
func (s *Server) handleDiscoverOAuthProvider() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.providerOrg(w, r)
		if !ok {
			return
		}
		body, err := readLimitedBody(r)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "the request body must be a JSON object of at most 64 KiB")
			return
		}
		var req OAuthDiscoverRequest
		if err := json.Unmarshal(body, &req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "the request body must be a JSON object")
			return
		}
		rawURL := strings.TrimSpace(req.URL)
		if err := oauth.CheckProviderURL(rawURL, s.oauthManager.AllowsPrivateAddresses()); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		// Each check fetches up to four documents from the address typed.
		if !s.discoverLimits.allow(orgID) {
			w.Header().Set("Retry-After", "60")
			ReplyError(w, http.StatusTooManyRequests, "too many provider checks; wait a minute and try again")
			return
		}
		ReplyJSON(w, http.StatusOK, discoverResponse(rawURL, s.discover(r, rawURL)))
	}
}

// discoverLimitPerMinute caps an organization's provider URL checks.
const discoverLimitPerMinute = 30

// orgRateLimiter allows each organization a number of calls per window.
type orgRateLimiter struct {
	limit  int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	windows map[string]rateWindow
}

type rateWindow struct {
	start time.Time
	count int
}

func newOrgRateLimiter(limit int, window time.Duration) *orgRateLimiter {
	return &orgRateLimiter{limit: limit, window: window, now: time.Now, windows: map[string]rateWindow{}}
}

// allow counts a call for orgID and reports whether it is within the limit.
func (l *orgRateLimiter) allow(orgID string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for org, w := range l.windows {
		if now.Sub(w.start) >= l.window {
			delete(l.windows, org)
		}
	}
	w := l.windows[orgID]
	if w.count == 0 {
		w.start = now
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	l.windows[orgID] = w
	return true
}

type discoverOutcome struct {
	found *oauth.Discovery
	err   error
}

func (s *Server) discover(r *http.Request, rawURL string) discoverOutcome {
	found, err := s.oauthManager.DiscoverProvider(r.Context(), rawURL)
	return discoverOutcome{found: found, err: err}
}

func discoverResponse(rawURL string, outcome discoverOutcome) OAuthDiscoverResponse {
	resp := OAuthDiscoverResponse{URL: rawURL, ScopesSupported: []string{}}
	if outcome.err != nil {
		resp.NeedsEndpoints, resp.NeedsClientID = true, true
		switch {
		case errors.Is(outcome.err, oauth.ErrAddressRefused):
			resp.Status, resp.Detail = "unreachable", "Forge does not connect to loopback, private or link-local addresses"
		case errors.Is(outcome.err, oauth.ErrNoMetadata):
			resp.Status, resp.Detail = "no_metadata", outcome.err.Error()
		default:
			resp.Status, resp.Detail = "unreachable", "the address could not be reached"
		}
		return resp
	}
	d := outcome.found
	resp.Status = "found"
	resp.Kind = string(d.Kind)
	resp.Issuer = d.Issuer
	resp.AuthorizationEndpoint, resp.TokenEndpoint = d.AuthorizationEndpoint, d.TokenEndpoint
	resp.SupportsDCR, resp.SupportsPKCE = d.SupportsDCR(), d.SupportsPKCE
	if d.ScopesSupported != nil {
		resp.ScopesSupported = d.ScopesSupported
	}
	resp.NeedsClientID = !d.SupportsDCR()
	resp.RequiresClientSecret = resp.NeedsClientID && !d.SupportsPKCE
	return resp
}

// storedProviderFrom builds the provider an add or edit asks for, for
// orgID. existing is the provider an edit changes.
func storedProviderFrom(req *OAuthProviderRequest, orgID, id string, existing *oauth.StoredProvider) *oauth.StoredProvider {
	sp := &oauth.StoredProvider{
		OrgID: orgID, ID: id, Name: req.Name, URL: req.URL, Scopes: req.Scopes,
		AuthURL: req.AuthURL, TokenURL: req.TokenURL, ClientID: req.ClientID, UsePKCE: true,
	}
	if existing != nil {
		sp.UsePKCE = existing.UsePKCE
	}
	if req.UsePKCE != nil {
		sp.UsePKCE = *req.UsePKCE
	}
	sp.Normalize()
	return sp
}

// completeFromMetadata fills in what a provider's metadata says: PKCE from
// whether S256 is listed, and whether a Client ID is needed. A provider with
// typed endpoints keeps the form's PKCE switch. It answers the request when
// it refuses.
func (s *Server) completeFromMetadata(w http.ResponseWriter, r *http.Request, sp *oauth.StoredProvider) bool {
	if !sp.Discovered() {
		return true
	}
	found, err := s.oauthManager.DiscoverProvider(r.Context(), sp.URL)
	if err != nil {
		resp := discoverResponse(sp.URL, discoverOutcome{err: err})
		ReplyError(w, http.StatusUnprocessableEntity, "url: "+resp.Detail+"; enter the authorization and token URLs and the Client ID")
		return false
	}
	sp.UsePKCE = found.SupportsPKCE
	if sp.ClientID == "" && !found.SupportsDCR() {
		ReplyError(w, http.StatusUnprocessableEntity, "this provider needs a Client ID: it doesn't register clients itself")
		return false
	}
	return true
}

// handleCreateOAuthProvider is POST /oauth/organizations/{org_id}/providers.
func (s *Server) handleCreateOAuthProvider() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.providerOrg(w, r)
		if !ok {
			return
		}
		req, ok := decodeProviderRequest(w, r)
		if !ok {
			return
		}
		sp := storedProviderFrom(req, orgID, req.ID, nil)
		if err := sp.Validate(s.oauthManager.AllowsPrivateAddresses()); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if s.oauthManager.HostDefines(sp.ID) {
			ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{Code: "provider_id_taken", Detail: "another provider already uses this id"})
			return
		}
		if _, err := s.store.GetOAuthProvider(orgID, sp.ID); err == nil {
			ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{Code: "provider_id_taken", Detail: "another provider already uses this id"})
			return
		}
		if !s.completeFromMetadata(w, r, sp) {
			return
		}
		sp.CreatedBy = s.callerID(r, "")
		row := rowOf(sp)
		err := s.store.CreateOAuthProvider(row)
		s.oauthManager.InvalidateStoredProviders(orgID)
		if errors.Is(err, store.ErrConflict) {
			ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{Code: "provider_id_taken", Detail: "another provider already uses this id"})
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save the OAuth provider")
			return
		}
		// A client registered under an earlier provider at this id is not
		// this one's.
		s.oauthManager.ForgetStoredClient(orgID, sp.ID)
		ReplyJSON(w, http.StatusCreated, s.providerDefinition(row))
	}
}

// handleGetOAuthProvider is GET
// /oauth/organizations/{org_id}/providers/{provider_id}/definition.
func (s *Server) handleGetOAuthProvider() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.oauthOrg(w, r)
		if !ok {
			return
		}
		if s.store == nil {
			ReplyError(w, http.StatusNotFound, "stored OAuth providers need Forge's database")
			return
		}
		row, err := s.store.GetOAuthProvider(orgID, strings.TrimSpace(r.PathValue("provider_id")))
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "the organization has no provider with this id")
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the OAuth provider")
			return
		}
		ReplyJSON(w, http.StatusOK, s.providerDefinition(row))
	}
}

// errProviderEditedMeanwhile cancels an edit of a provider another edit
// changed after it was read.
var errProviderEditedMeanwhile = errors.New("the provider was edited meanwhile")

// handleUpdateOAuthProvider is PUT
// /oauth/organizations/{org_id}/providers/{provider_id}/definition. An edit
// of anything but the name raises the revision, so the organization connects
// again; one that drops a scope a profile's requirements use is refused.
func (s *Server) handleUpdateOAuthProvider() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.providerOrg(w, r)
		if !ok {
			return
		}
		providerID := strings.TrimSpace(r.PathValue("provider_id"))
		req, ok := decodeProviderRequest(w, r)
		if !ok {
			return
		}
		if id := strings.TrimSpace(req.ID); id != "" && id != providerID {
			ReplyError(w, http.StatusUnprocessableEntity, "a provider's id can't change; remove it and add it again")
			return
		}
		row, err := s.store.GetOAuthProvider(orgID, providerID)
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "the organization has no provider with this id")
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the OAuth provider")
			return
		}
		if s.oauthManager.HostDefines(providerID) {
			ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{Code: "provider_replaced", Detail: "the host now provides this provider; this one can only be removed"})
			return
		}
		existing := storedProviderOf(row)
		sp := storedProviderFrom(req, orgID, providerID, &existing)
		if err := sp.Validate(s.oauthManager.AllowsPrivateAddresses()); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		// The metadata is read again when the URL or the Client ID changes,
		// or the provider stops having typed endpoints.
		if sp.Discovered() && (sp.URL != existing.URL || sp.ClientID != existing.ClientID || !existing.Discovered()) {
			if !s.completeFromMetadata(w, r, sp) {
				return
			}
		} else if sp.Discovered() {
			sp.UsePKCE = existing.UsePKCE
		}
		if dropped := droppedScopes(existing.Scopes, sp.Scopes); len(dropped) > 0 {
			users, err := s.profilesUsingScopes(orgID, providerID, dropped)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to read the organization's profiles")
				return
			}
			if len(users) > 0 {
				ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{
					Code: "scope_in_use", RequiredBy: users,
					Detail: fmt.Sprintf("profiles' requirements use %s; change them first", strings.Join(dropped, ", ")),
				})
				return
			}
		}
		// The checks above and whether the revision rises were decided
		// against the row read at the start; the write goes ahead only if the
		// stored row, locked, is still that one, so a concurrent edit can't
		// slip between them.
		updated := rowOf(sp)
		raise := !sp.SameDefinition(&existing)
		err = s.store.UpdateOAuthProvider(updated, func(current *store.OAuthProvider) (bool, error) {
			stored := storedProviderOf(current)
			if stored.Revision != existing.Revision || !stored.SameDefinition(&existing) || stored.UsePKCE != existing.UsePKCE {
				return false, errProviderEditedMeanwhile
			}
			return raise, nil
		})
		s.oauthManager.InvalidateStoredProviders(orgID)
		switch {
		case errors.Is(err, errProviderEditedMeanwhile):
			ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{Code: "provider_changed", Detail: "the provider was changed while this edit was made; reload it and try again"})
			return
		case errors.Is(err, store.ErrNotFound):
			ReplyError(w, http.StatusNotFound, "the organization has no provider with this id")
			return
		case err != nil:
			ReplyError(w, http.StatusInternalServerError, "failed to save the OAuth provider")
			return
		}
		if raise {
			s.oauthManager.ForgetStoredClient(orgID, providerID)
		}
		ReplyJSON(w, http.StatusOK, s.providerDefinition(updated))
	}
}

// handleDeleteOAuthProvider is DELETE
// /oauth/organizations/{org_id}/providers/{provider_id}/definition. It is
// refused while a profile's requirements or a running chat's agents need the
// provider. Otherwise the provider is removed, its revision ends, and its
// registered client and the organization's connection are deleted.
func (s *Server) handleDeleteOAuthProvider() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.providerOrg(w, r)
		if !ok {
			return
		}
		providerID := strings.TrimSpace(r.PathValue("provider_id"))
		if _, err := s.store.GetOAuthProvider(orgID, providerID); errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "the organization has no provider with this id")
			return
		} else if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the OAuth provider")
			return
		}
		// A replaced provider serves nothing: the host's has its id.
		replaced := s.oauthManager.HostDefines(providerID)
		if !replaced {
			needers, err := s.providerNeeders(orgID, providerID)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to check what needs the provider")
				return
			}
			if len(needers) > 0 {
				ReplyJSON(w, http.StatusConflict, OAuthProviderRefusal{
					Code: "provider_in_use", RequiredBy: needers,
					Detail: "this provider can't be removed while these need it",
				})
				return
			}
		}
		err := s.store.RemoveOAuthProvider(orgID, providerID)
		s.oauthManager.InvalidateStoredProviders(orgID)
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "the organization has no provider with this id")
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to remove the OAuth provider")
			return
		}
		s.oauthManager.ForgetStoredClient(orgID, providerID)
		if !replaced {
			s.oauthManager.Disconnect(orgID, providerID)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func droppedScopes(before, after []string) []string {
	var out []string
	for _, scope := range before {
		if !slices.Contains(after, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// profileOAuthRequirements is every set of requirements a profile may launch
// with: its saved version's and each other usable version's.
func profileOAuthRequirements(catalog *dependencies.Catalog, profileID string) []protocol.OAuthNeed {
	var out []protocol.OAuthNeed
	if saved := catalog.Profiles[profileID]; saved != nil {
		out = append(out, saved.Requirements.OAuth...)
	}
	for _, ver := range catalog.UsableVersions(profileID) {
		if profile := catalog.ProfileAt(profileID, ver); profile != nil {
			out = append(out, profile.Requirements.OAuth...)
		}
	}
	return out
}

// profilesUsingScopes lists the organization's profiles whose requirements
// ask a provider for any of scopes; with no scopes, those that name it at
// all.
func (s *Server) profilesUsingScopes(orgID, providerID string, scopes []string) ([]OAuthProviderNeeder, error) {
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		return nil, err
	}
	out := []OAuthProviderNeeder{}
	for _, id := range slices.Sorted(maps.Keys(catalog.Profiles)) {
		profile := catalog.Profiles[id]
		if profile == nil || profile.Virtual {
			continue
		}
		uses := false
		for _, need := range profileOAuthRequirements(catalog, id) {
			if need.Provider != providerID {
				continue
			}
			if scopes == nil || slices.ContainsFunc(need.Scopes, func(scope string) bool { return slices.Contains(scopes, strings.TrimSpace(scope)) }) {
				uses = true
				break
			}
		}
		if uses {
			out = append(out, OAuthProviderNeeder{Kind: "profile", ID: id, Name: firstNonBlank(profile.DisplayName, id)})
		}
	}
	return out, nil
}

// providerNeeders lists what needs an organization's provider: its profiles
// whose requirements name it, and its running chats with an agent whose
// requirements do.
func (s *Server) providerNeeders(orgID, providerID string) ([]OAuthProviderNeeder, error) {
	out, err := s.profilesUsingScopes(orgID, providerID, nil)
	if err != nil {
		return nil, err
	}
	if s.credentialRegistry == nil {
		return out, nil
	}
	guilds, err := s.store.ListGuilds()
	if err != nil {
		return nil, err
	}
	for i := range guilds {
		gm := &guilds[i]
		if gm.OrganizationID != orgID {
			continue
		}
		// Only a chat that is running or starting needs the provider: a
		// stopped, failed or never launched one resolves its requirements
		// again at its next launch, and preflight names the provider then.
		switch gm.Status {
		case store.GuildStatusRequested, store.GuildStatusStarting, store.GuildStatusRunning,
			store.GuildStatusWarning, store.GuildStatusBacklogged:
		default:
			continue
		}
		guildMap := store.ToGuildSpec(gm).DependencyMap
		for j := range gm.Agents {
			agent := &gm.Agents[j]
			requirements, err := s.ResolveAgentCredentialRequirements(store.ToAgentSpec(agent), guildMap, agent.LaunchDependencyProfiles(), orgID)
			// An agent whose class no installed app or host entry defines, or
			// that selects a dependency profile the organization doesn't have,
			// can't be launched here at all, so no launch can ask for the
			// provider; a status left "running" from before a restart, or an
			// app or profile since removed, would otherwise block every removal.
			if errors.Is(err, registry.ErrAgentClassNotFound) || errors.Is(err, errDependencyProfileMissing) {
				slog.Info("an agent can't be launched here; it doesn't block a provider removal",
					"guild", gm.ID, "agent", agent.ID, "error", err)
				continue
			}
			// Any other agent whose requirements can't be read may need the
			// provider: the removal is refused (fail closed).
			if err != nil {
				slog.Warn("could not resolve an agent's credential requirements to check a provider removal; refusing it",
					"guild", gm.ID, "agent", agent.ID, "error", err)
				out = append(out, OAuthProviderNeeder{Kind: "chat", ID: gm.ID, Name: firstNonBlank(gm.Name, gm.ID)})
				break
			}
			if slices.ContainsFunc(requirements.OAuth, func(need protocol.OAuthNeed) bool { return need.Provider == providerID }) {
				out = append(out, OAuthProviderNeeder{Kind: "chat", ID: gm.ID, Name: firstNonBlank(gm.Name, gm.ID)})
				break
			}
		}
	}
	return out, nil
}
