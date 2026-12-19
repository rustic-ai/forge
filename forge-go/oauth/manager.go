package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/endpoints"
)

// builtinEndpoints maps provider IDs to endpoints published by
// golang.org/x/oauth2 so we don't maintain our own copies of these URLs.
//
// These endpoints are hardcoded (not auto-discovered) on purpose. Some of these
// providers publish no OAuth metadata at all; others (e.g. Slack) publish an
// OpenID Connect discovery document whose endpoints are the *login* surface
// (openid/profile/email only) and differ from the OAuth API endpoints used here
// (chat:write, channels:read, ...). Discovering them would resolve the wrong,
// narrower surface. Providers not listed here must set auth_url/token_url
// explicitly, or use use_dcrp for RFC 9728/8414 auto-discovery.
var builtinEndpoints = map[string]oauth2.Endpoint{
	"github":       endpoints.GitHub,
	"google":       endpoints.Google,
	"google-drive": endpoints.Google,
	"slack":        endpoints.Slack,
	// AzureAD("common") is the Azure AD v2.0 endpoint that handles both work and
	// personal accounts — not the legacy consumer endpoints.Microsoft.
	"microsoft": endpoints.AzureAD("common"),
}

// resolveEndpoint returns the OAuth2 endpoint for a static (non-discovery)
// provider: an explicit auth_url/token_url pair from config takes precedence,
// otherwise a built-in endpoint is used if the provider ID is known.
func resolveEndpoint(providerID string, cfg ProviderConfig) (oauth2.Endpoint, error) {
	if cfg.AuthURL != "" && cfg.TokenURL != "" {
		return oauth2.Endpoint{AuthURL: cfg.AuthURL, TokenURL: cfg.TokenURL}, nil
	}
	if ep, ok := builtinEndpoints[providerID]; ok {
		return ep, nil
	}
	return oauth2.Endpoint{}, fmt.Errorf(
		"provider %q has no known endpoints; set auth_url and token_url, or use_dcrp with resource_url for auto-discovery", providerID,
	)
}

// ErrNotConnected is returned by GetAccessToken when no token exists for the
// given (orgID, providerID) pair.
var ErrNotConnected = errors.New("oauth: provider not connected")

// ErrRefreshFailed is returned by GetAccessToken when a stored token has expired and the
// provider refused to renew it: the connection has to be made again.
var ErrRefreshFailed = errors.New("oauth: token expired and could not be refreshed")

var ErrScopeReduction = errors.New("oauth: requested scopes would drop existing access")
var ErrUndeclaredScope = errors.New("oauth: requested scope is not declared by the provider")

// ErrProviderChanged is a callback for a flow started under an older
// revision of the provider: the admin edited it meanwhile.
var ErrProviderChanged = errors.New("oauth: the provider changed while connecting; connect again")

// storedListTTL is how long a node keeps an organization's stored providers
// for listing (Integrations, the profile schema). Every other read goes to
// the table (oauth-providers.md §4, "Reads").
const storedListTTL = 30 * time.Second

// pendingFlow holds in-progress OAuth state between authorize and callback.
type pendingFlow struct {
	orgID        string
	providerID   string
	clientID     string
	clientSecret string
	codeVerifier string
	redirectURL  string
	// endpoint is captured at authorize time so the callback exchange uses the
	// same (possibly discovered) endpoints without re-resolving.
	endpoint oauth2.Endpoint
	// resource is the RFC 8707 resource indicator sent with the authorization
	// request; the token exchange must repeat it. Empty when unconfigured.
	resource  string
	scopes    []string
	expiresAt time.Time
	// revision is the provider's revision when the flow started; stored marks
	// a stored provider, whose addresses are fetched through the guarded
	// client.
	revision int64
	stored   bool
}

// tokenEntry stores a connected provider's live tokens.
type tokenEntry struct {
	token        *oauth2.Token
	clientID     string
	clientSecret string
	endpoint     oauth2.Endpoint
	scopes       []string
	// resource is the RFC 8707 resource indicator the token was issued for. It
	// is repeated on refresh so the new token keeps the same audience.
	resource string
	// revision is the provider revision the token was issued under.
	revision int64
}

// ProviderStatus is the public view of a provider's connection state.
type ProviderStatus struct {
	ID          string     `json:"id"`
	DisplayName string     `json:"displayName"`
	Description string     `json:"description,omitempty"`
	Connected   bool       `json:"isConnected"`
	Scopes      []string   `json:"scopes"`
	CallbackURL string     `json:"callbackUrl"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	// RequiresClientCredentials tells the UI whether to prompt for a
	// client_id (and a client_secret unless the provider uses PKCE). False
	// for providers using Dynamic Client Registration and for those with a
	// configured client_id.
	RequiresClientCredentials bool `json:"requiresClientCredentials"`
	// RequiresClientSecret tells the UI the secret is required at connect:
	// the provider has no client of its own from DCR, and doesn't use PKCE
	// (oauth-providers.md §2). A stored provider with a Client ID and PKCE
	// off requires only the secret.
	RequiresClientSecret bool `json:"requiresClientSecret"`
	// SignIn is whose sign-in the token is: "organization" or "person".
	SignIn string `json:"signIn"`
	// Stored: the organization added this provider, so it may be edited and
	// removed. Replaced: the organization added it, but the host file now
	// defines its id and wins, so it may only be removed.
	Stored   bool `json:"stored"`
	Replaced bool `json:"replaced"`
}

// Manager handles OAuth2 flows and token storage for all configured providers.
type Manager struct {
	mu              sync.Mutex
	providers       map[string]ProviderConfig
	activeProviders map[string]struct{}
	pendingFlows    map[string]*pendingFlow
	store           TokenStore
	credStore       ClientCredentialsStore
	disco           *discoverer
	httpClient      *http.Client
	// clientName and clientURI are sent as client_name and client_uri during
	// Dynamic Client Registration.
	clientName string
	clientURI  string

	// stored reads the organizations' stored providers; nil without a
	// database.
	stored ProviderStore
	// allowPrivate lets a stored provider's addresses be loopback, private
	// or link-local (AllowPrivateAddressesEnv).
	allowPrivate bool
	// guardedBase supplies TLS settings for the guarded client (tests).
	guardedBase *http.Transport
	// guarded fetches a stored provider's addresses; storedDisco discovers
	// through it.
	guarded     *http.Client
	storedDisco *discoverer
	// listCache holds each organization's stored providers for listing.
	listCache map[string]storedList
	// listGen counts each organization's invalidations, so a list read that
	// started before one doesn't fill the cache after it.
	listGen map[string]uint64
	now     func() time.Time
	// refreshMu serializes token reads, so two refreshes of one token never
	// race (a provider may rotate the refresh token).
	refreshMu sync.Mutex
}

type storedList struct {
	at   time.Time
	rows []StoredProvider
}

// NewManager constructs a Manager using the default in-memory token store.
func NewManager(cfg *ProvidersConfig) *Manager {
	return NewManagerWithStore(cfg, NewInMemoryTokenStore())
}

// NewManagerWithStore constructs a Manager with a custom token store and the
// default in-memory client credentials store.
func NewManagerWithStore(cfg *ProvidersConfig, store TokenStore, opts ...ManagerOption) *Manager {
	return NewManagerWithStores(cfg, store, NewInMemoryClientCredentialsStore(), opts...)
}

// ManagerOption configures optional Manager behaviour.
type ManagerOption func(*Manager)

// WithDynamicClient sets the client_name and client_uri sent to the provider
// during Dynamic Client Registration (RFC 7591). client_uri is a URL of a page
// with information about the client, which providers may show on the consent
// screen. Empty values are ignored: the name keeps its default ("Forge") and
// the uri stays omitted from the registration request.
func WithDynamicClient(name, uri string) ManagerOption {
	return func(m *Manager) {
		if name != "" {
			m.clientName = name
		}
		if uri != "" {
			m.clientURI = uri
		}
	}
}

// WithProviderStore makes the organizations' stored providers available
// (oauth-providers.md §4).
func WithProviderStore(store ProviderStore) ManagerOption {
	return func(m *Manager) { m.stored = store }
}

// WithAllowPrivateAddresses lets a stored provider's addresses be loopback,
// private or link-local, as AllowPrivateAddressesEnv does.
func WithAllowPrivateAddresses(allow bool) ManagerOption {
	return func(m *Manager) { m.allowPrivate = allow }
}

// WithStoredProviderTransport sets the transport the guarded client starts
// from, for its TLS settings: tests trust their own servers through it.
func WithStoredProviderTransport(base *http.Transport) ManagerOption {
	return func(m *Manager) { m.guardedBase = base }
}

// NewManagerWithStores constructs a Manager with custom token and client
// credentials stores.
func NewManagerWithStores(cfg *ProvidersConfig, store TokenStore, credStore ClientCredentialsStore, opts ...ManagerOption) *Manager {
	hc := &http.Client{Timeout: 30 * time.Second}
	providers := cfg.Providers
	if providers == nil {
		providers = map[string]ProviderConfig{}
	}
	m := &Manager{
		providers:       providers,
		activeProviders: make(map[string]struct{}),
		pendingFlows:    make(map[string]*pendingFlow),
		store:           store,
		credStore:       credStore,
		disco:           newDiscoverer(hc),
		httpClient:      hc,
		clientName:      "Forge",
		listCache:       map[string]storedList{},
		listGen:         map[string]uint64{},
		now:             time.Now,
	}
	for _, opt := range opts {
		opt(m)
	}
	m.guarded = newGuardedClient(m.guardedBase, m.allowPrivate, 30*time.Second)
	m.storedDisco = newDiscoverer(m.guarded)
	return m
}

// orgOf is the organization a subject (an organization, or an organization
// and a person) is in.
func orgOf(subject string) string {
	org, _, _ := strings.Cut(subject, personSeparator)
	return org
}

// storedClientKey is what a stored provider's registered client is kept
// under: per organization, so organizations never share one.
func storedClientKey(orgID, providerID string) string {
	return orgID + "|" + providerID
}

// provider is a provider as an organization sees it: the host file's, or the
// organization's stored one.
type provider struct {
	id     string
	cfg    ProviderConfig
	stored *StoredProvider
	// active: a host provider some requirement activated; a stored provider
	// always is.
	active bool
}

func (p provider) revision() int64 {
	if p.stored != nil {
		return p.stored.Revision
	}
	return 0
}

func (p provider) displayName() string {
	return firstNonEmpty(p.cfg.DisplayName, p.id)
}

func fromStored(sp *StoredProvider) provider {
	return provider{id: sp.ID, cfg: sp.config(), stored: sp, active: true}
}

func (m *Manager) hostProvider(id string) (provider, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, ok := m.providers[id]
	_, active := m.activeProviders[id]
	return provider{id: id, cfg: cfg, active: active}, ok
}

// resolve finds the provider an organization means by id, reading the table:
// the host file's, which wins, else the organization's stored one. subject
// may be an organization or a person in one.
func (m *Manager) resolve(subject, id string) (provider, bool, error) {
	if p, ok := m.hostProvider(id); ok {
		return p, true, nil
	}
	org := orgOf(subject)
	if m.stored == nil || org == "" || !ValidProviderID(id) {
		return provider{id: id}, false, nil
	}
	sp, err := m.stored.GetOAuthProvider(org, id)
	if errors.Is(err, ErrProviderNotFound) {
		return provider{id: id}, false, nil
	}
	if err != nil {
		return provider{id: id}, false, fmt.Errorf("reading OAuth provider %q: %w", id, err)
	}
	return fromStored(sp), true, nil
}

// find is resolve for the lookups that answer yes or no: a failed read is
// logged and reads as no such provider.
func (m *Manager) find(subject, id string) (provider, bool) {
	p, ok, err := m.resolve(subject, id)
	if err != nil {
		slog.Warn("could not read a stored OAuth provider", "org_id", orgOf(subject), "provider", id, "error", err)
		return provider{id: id}, false
	}
	return p, ok
}

// listStored lists an organization's stored providers for listing, from this
// node's cache for up to storedListTTL.
func (m *Manager) listStored(orgID string) ([]StoredProvider, error) {
	if m.stored == nil || orgID == "" {
		return nil, nil
	}
	m.mu.Lock()
	cached, ok := m.listCache[orgID]
	gen := m.listGen[orgID]
	m.mu.Unlock()
	if ok && m.now().Sub(cached.at) < storedListTTL {
		return cached.rows, nil
	}
	rows, err := m.stored.ListOAuthProviders(orgID)
	if err != nil {
		return nil, fmt.Errorf("listing stored OAuth providers: %w", err)
	}
	m.mu.Lock()
	if m.listGen[orgID] == gen {
		m.listCache[orgID] = storedList{at: m.now(), rows: rows}
	}
	m.mu.Unlock()
	return rows, nil
}

// InvalidateStoredProviders drops this node's listing cache for an
// organization, after this node writes one of its providers.
func (m *Manager) InvalidateStoredProviders(orgID string) {
	m.mu.Lock()
	delete(m.listCache, orgID)
	m.listGen[orgID]++
	m.mu.Unlock()
}

// loadToken reads a subject's token for a provider. A token issued under
// another revision of the provider reads as not connected, and one older than
// the provider's is deleted (oauth-providers.md §4, "Revisions"). A token of
// a provider no one defines any more is kept as is when it carries no
// revision (a host provider's), and deleted when it does (a removed stored
// provider's).
func (m *Manager) loadToken(subject, id string, p provider, known bool) (*tokenEntry, bool, error) {
	entry, ok, err := m.store.Load(subject, id)
	if err != nil || !ok {
		return nil, false, err
	}
	switch {
	case known && entry.revision == p.revision():
		return entry, true, nil
	case !known && entry.revision == 0:
		return entry, true, nil
	case !known || entry.revision < p.revision():
		m.store.Delete(subject, id)
	}
	return nil, false, nil
}

// GetAuthURL begins an OAuth2 PKCE flow for the given provider. It returns the
// authorization URL to open in the browser and the opaque state token.
//
// For providers using Dynamic Client Registration (UseDCRP), clientID and
// clientSecret may be empty: endpoints are discovered from the provider's
// resource URL and a client is registered on demand. For a provider using PKCE,
// clientSecret may be empty: the client is a public one (see
// CheckClientCredentials).
func (m *Manager) GetAuthURL(ctx context.Context, orgID, providerID, clientID, clientSecret, redirectURL string) (string, string, error) {
	return m.GetAuthURLForScopes(ctx, orgID, providerID, clientID, clientSecret, redirectURL, nil)
}

// GetAuthURLForScopes begins an OAuth flow for the exact scopes captured by a
// launch preflight. A nil scope list uses the provider defaults. subject is
// the organization, or for a per-person provider the person in it.
func (m *Manager) GetAuthURLForScopes(ctx context.Context, subject, providerID, clientID, clientSecret, redirectURL string, scopes []string) (string, string, error) {
	p, known, err := m.resolve(subject, providerID)
	if err != nil {
		return "", "", err
	}
	if !known || !p.active {
		return "", "", fmt.Errorf("unknown provider: %s", providerID)
	}
	cfg := p.cfg

	if redirectURL == "" {
		redirectURL = cfg.RedirectURL
	}
	requestedScopes := append([]string{}, cfg.Scopes...)
	if scopes != nil {
		requestedScopes = append([]string{}, scopes...)
	}
	declaredScopes := make(map[string]struct{}, len(cfg.Scopes))
	for _, scope := range cfg.Scopes {
		declaredScopes[strings.TrimSpace(scope)] = struct{}{}
	}
	for _, scope := range requestedScopes {
		normalized := strings.TrimSpace(scope)
		if _, declared := declaredScopes[normalized]; !declared {
			return "", "", fmt.Errorf("%w: %q for provider %q", ErrUndeclaredScope, normalized, providerID)
		}
	}
	if entry, connected, err := m.loadToken(subject, providerID, p, known); err != nil {
		return "", "", fmt.Errorf("loading existing OAuth grant: %w", err)
	} else if connected {
		requested := make(map[string]struct{}, len(requestedScopes))
		for _, scope := range requestedScopes {
			requested[strings.TrimSpace(scope)] = struct{}{}
		}
		for _, scope := range entry.scopes {
			if _, retained := requested[strings.TrimSpace(scope)]; !retained {
				return "", "", fmt.Errorf("%w: missing %q", ErrScopeReduction, scope)
			}
		}
	}

	// Resolve endpoints and, for DCR providers, obtain client credentials.
	// Network I/O happens outside the lock.
	//
	// Endpoint discovery is the Dynamic Client Registration flow: it relies on
	// the provider advertising RFC 9728 protected-resource metadata (in practice
	// an OAuth-protected resource such as a remote MCP server), so only UseDCRP
	// resolves endpoints from resource_url. Everything else is static — but a
	// static provider may still declare resource_url to have the RFC 8707
	// `resource` parameter sent (see below). A stored provider discovers its
	// endpoints from its URL, unless the admin typed them.
	var endpoint oauth2.Endpoint
	usePKCE := cfg.pkce()
	resource := cfg.ResourceURL

	switch {
	case p.stored != nil:
		ep, res, err := m.storedEndpoint(ctx, p.stored)
		if err != nil {
			return "", "", fmt.Errorf("discovering provider %q: %w", providerID, err)
		}
		endpoint = ep
		if res != nil && res.kind == DiscoveryProtectedResource {
			resource = p.stored.URL
		}
		if cfg.ClientID != "" {
			// The stored Client ID is used whatever the caller sent; the
			// caller's secret only when the provider doesn't use PKCE.
			clientID = cfg.ClientID
			if usePKCE {
				clientSecret = ""
			}
			break
		}
		if res == nil || res.registrationEndpoint == "" {
			return "", "", ErrNoClientRegistration
		}
		clientID, clientSecret, err = m.registerIfNeeded(ctx, storedClientKey(orgOf(subject), providerID), providerID, p.revision(), res, redirectURL, requestedScopes, m.guarded)
		if err != nil {
			return "", "", fmt.Errorf("registering client for %q: %w", providerID, err)
		}
		if res.supportsPublicClient() {
			usePKCE = true
		}
	case cfg.UseDCRP:
		res, err := m.disco.resolve(ctx, cfg.ResourceURL)
		if err != nil {
			return "", "", fmt.Errorf("discovering provider %q: %w", providerID, err)
		}
		endpoint = res.endpoint

		clientID, clientSecret, err = m.registerIfNeeded(ctx, providerID, providerID, 0, res, redirectURL, requestedScopes, m.httpClient)
		if err != nil {
			return "", "", fmt.Errorf("registering client for %q: %w", providerID, err)
		}
		// A dynamically registered public client has no client_secret, so PKCE is
		// the only thing binding the code to this client: force it on.
		if res.supportsPublicClient() {
			usePKCE = true
		}
	default:
		// A configured client is a public one: it is used whatever the caller
		// sent (CheckClientCredentials refuses credentials for it), with no secret.
		if cfg.ClientID != "" {
			clientID, clientSecret = cfg.ClientID, ""
		}
		ep, err := resolveEndpoint(providerID, cfg)
		if err != nil {
			return "", "", err
		}
		endpoint = ep
	}
	// A public client has no secret to authenticate with, so it identifies itself
	// by client_id in the token request body (RFC 6749 §2.3.1, RFC 8252 §8.4).
	// Left to auto-detection, x/oauth2 would first send HTTP Basic with an empty
	// password, which servers reject before the retry. The style is stored with
	// the token, so refreshes use it too.
	if clientSecret == "" {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}

	state, err := randomString(32)
	if err != nil {
		return "", "", fmt.Errorf("generating state: %w", err)
	}

	var verifier string
	if usePKCE {
		verifier = oauth2.GenerateVerifier()
	}

	m.mu.Lock()
	m.cleanExpiredFlows()
	m.pendingFlows[state] = &pendingFlow{
		orgID:        subject,
		providerID:   providerID,
		clientID:     clientID,
		clientSecret: clientSecret,
		codeVerifier: verifier,
		redirectURL:  redirectURL,
		endpoint:     endpoint,
		resource:     resource,
		scopes:       requestedScopes,
		expiresAt:    time.Now().Add(10 * time.Minute),
		revision:     p.revision(),
		stored:       p.stored != nil,
	}
	m.mu.Unlock()

	oc := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     endpoint,
		Scopes:       requestedScopes,
		RedirectURL:  redirectURL,
	}

	var authOpts []oauth2.AuthCodeOption
	// Provider-specific extras first, so the generated PKCE and resource options
	// below still win on any collision that got past validation.
	for k, v := range cfg.authParams() {
		if v == "" {
			continue // an empty value switches a built-in default off
		}
		authOpts = append(authOpts, oauth2.SetAuthURLParam(k, v))
	}
	if usePKCE {
		authOpts = append(authOpts, oauth2.S256ChallengeOption(verifier))
	}
	// RFC 8707: name the protected resource the token is for, so the
	// authorization server can audience-restrict it. Required by MCP servers.
	if resource != "" {
		authOpts = append(authOpts, resourceParamOption(resource))
	}
	return oc.AuthCodeURL(state, authOpts...), state, nil
}

// storedEndpoint is a stored provider's endpoints: the ones the admin typed,
// or the ones its URL's metadata names now, read through the guarded client
// and cached for discoveryTTL.
func (m *Manager) storedEndpoint(ctx context.Context, sp *StoredProvider) (oauth2.Endpoint, *resolvedProvider, error) {
	if !sp.Discovered() {
		return oauth2.Endpoint{AuthURL: sp.AuthURL, TokenURL: sp.TokenURL}, nil, nil
	}
	res, err := m.storedDisco.resolveURL(ctx, sp.URL)
	if err != nil {
		return oauth2.Endpoint{}, nil, err
	}
	return res.endpoint, res, nil
}

// registerIfNeeded returns the client credentials kept under credKey,
// registering a new client via Dynamic Client Registration (RFC 7591) when
// none exist or the stored client_secret has expired. A host provider's
// client is shared across all orgs, so it is keyed by providerID only; a
// stored provider's is per organization (storedClientKey).
func (m *Manager) registerIfNeeded(ctx context.Context, credKey, providerID string, revision int64, res *resolvedProvider, redirectURL string, requestedScopes []string, client *http.Client) (string, string, error) {
	loadedCreds, ok, err := m.credStore.LoadCredentials(credKey)
	if err != nil {
		return "", "", fmt.Errorf("loading OAuth client credentials: %w", err)
	}
	// A client registered at another endpoint (the resource's authorization
	// server changed) or for another revision of the provider is replaced.
	if ok && !loadedCreds.expired() && loadedCreds.fits(res.registrationEndpoint, revision) {
		return loadedCreds.ClientID, loadedCreds.ClientSecret, nil
	}
	if res.registrationEndpoint == "" {
		return "", "", fmt.Errorf("provider %q does not advertise a registration endpoint", providerID)
	}

	meta := &oauthex.ClientRegistrationMetadata{
		RedirectURIs:            []string{redirectURL},
		TokenEndpointAuthMethod: res.tokenEndpointAuthMethod(),
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		ClientName:              m.clientName,
		ClientURI:               m.clientURI,
		Scope:                   strings.Join(requestedScopes, " "),
	}
	resp, err := oauthex.RegisterClient(ctx, res.registrationEndpoint, meta, client)
	if err != nil {
		return "", "", shortError{err}
	}

	creds := &clientCredentials{
		ClientID:             resp.ClientID,
		ClientSecret:         resp.ClientSecret,
		SecretExpiresAt:      resp.ClientSecretExpiresAt,
		RegistrationEndpoint: res.registrationEndpoint,
		Revision:             revision,
	}
	if err := m.credStore.SaveCredentials(credKey, creds); err != nil {
		return "", "", fmt.Errorf("persisting client credentials: %w", err)
	}
	return resp.ClientID, resp.ClientSecret, nil
}

// maxErrorText caps the text an error from a provider's response carries,
// so a response body never fills a log line or an error message.
const maxErrorText = 256

// shortError is an error from a provider's response with its text
// shortened and its control characters dropped; errors.Is and As still see
// the original.
type shortError struct{ err error }

func (e shortError) Error() string {
	text := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, e.err.Error())
	if len(text) > maxErrorText {
		return strings.ToValidUTF8(text[:maxErrorText], "") + "..."
	}
	return text
}

func (e shortError) Unwrap() error { return e.err }

// ConnectedProvider is the provider a callback's state resolved to.
type ConnectedProvider struct {
	// OrgID is the organization the flow was started in.
	OrgID       string
	ProviderID  string
	DisplayName string
}

// ExchangeCode validates the state from a callback and exchanges the code for
// tokens. It returns the provider the state resolved to (usable for display even
// on some errors), so the callback need not carry the provider in its URL.
func (m *Manager) ExchangeCode(ctx context.Context, code, state string) (ConnectedProvider, error) {
	m.mu.Lock()
	flow, ok := m.pendingFlows[state]
	if ok {
		delete(m.pendingFlows, state)
	}
	m.mu.Unlock()
	if !ok {
		return ConnectedProvider{}, fmt.Errorf("unknown or expired state")
	}
	connected := ConnectedProvider{OrgID: orgOf(flow.orgID), ProviderID: flow.providerID, DisplayName: flow.providerID}

	if time.Now().After(flow.expiresAt) {
		return connected, fmt.Errorf("auth flow expired")
	}

	p, known, err := m.resolve(flow.orgID, flow.providerID)
	if err != nil {
		return connected, err
	}
	if !known || !p.active {
		return connected, fmt.Errorf("unknown provider: %s", flow.providerID)
	}
	connected.DisplayName = p.displayName()
	if p.revision() != flow.revision || (p.stored != nil) != flow.stored {
		return connected, ErrProviderChanged
	}
	// Reuse the endpoint captured at authorize time so DCR-discovered endpoints
	// don't need to be re-resolved here.
	endpoint := flow.endpoint

	oc := &oauth2.Config{
		ClientID:     flow.clientID,
		ClientSecret: flow.clientSecret,
		Endpoint:     endpoint,
		Scopes:       flow.scopes,
		RedirectURL:  flow.redirectURL,
	}

	var exchangeOpts []oauth2.AuthCodeOption
	if flow.codeVerifier != "" {
		exchangeOpts = append(exchangeOpts, oauth2.VerifierOption(flow.codeVerifier))
	}
	// RFC 8707 requires the resource indicator from the authorization request to
	// be repeated here; omitting it can yield a token for a different audience.
	if flow.resource != "" {
		exchangeOpts = append(exchangeOpts, resourceParamOption(flow.resource))
	}
	if flow.stored {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, m.guarded)
	}
	token, err := oc.Exchange(ctx, code, exchangeOpts...)
	if err != nil {
		return connected, fmt.Errorf("exchanging code: %w", shortError{err})
	}

	return connected, m.store.Save(flow.orgID, flow.providerID, &tokenEntry{
		token:        token,
		clientID:     flow.clientID,
		clientSecret: flow.clientSecret,
		endpoint:     endpoint,
		scopes:       flow.scopes,
		resource:     flow.resource,
		revision:     flow.revision,
	})
}

// GetAccessToken returns a valid access token for the provider, refreshing it
// if it expires within 60 seconds. A token with no expiry never expires and is
// returned as-is. A token from another revision of the provider is not
// connected.
func (m *Manager) GetAccessToken(ctx context.Context, orgID, providerID string) (string, error) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	p, known, err := m.resolve(orgID, providerID)
	if err != nil {
		return "", err
	}
	entry, ok, err := m.loadToken(orgID, providerID, p, known)
	if err != nil {
		return "", fmt.Errorf("loading OAuth token: %w", err)
	}
	if !ok {
		return "", fmt.Errorf("provider %q not connected for org %q: %w", providerID, orgID, ErrNotConnected)
	}

	// A zero Expiry means "never expires" (Token.Valid agrees), but time.Until
	// on it is hugely negative, so it has to be checked separately or a
	// non-expiring token — a Slack bot token, a classic GitHub token — would
	// take the refresh path on every single call and rewrite the keychain entry
	// for nothing.
	if entry.token.Valid() && (entry.token.Expiry.IsZero() || time.Until(entry.token.Expiry) > 60*time.Second) {
		return entry.token.AccessToken, nil
	}

	// A stored provider's token URL is fetched through the guarded client.
	base := m.httpClient
	if p.stored != nil {
		base = m.guarded
		ctx = context.WithValue(ctx, oauth2.HTTPClient, base)
	}
	// RFC 8707: the refresh must carry the same resource indicator, otherwise the
	// renewed token can come back scoped to a different audience. x/oauth2 builds
	// the refresh request itself and exposes no per-request option, so the
	// parameter is injected by the HTTP client (see resource_param.go).
	if entry.resource != "" {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, resourceParamClientFor(base, entry.resource))
	}

	ts := (&oauth2.Config{
		ClientID:     entry.clientID,
		ClientSecret: entry.clientSecret,
		Endpoint:     entry.endpoint,
	}).TokenSource(ctx, entry.token)

	newToken, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("refreshing token: %w: %w", ErrRefreshFailed, shortError{err})
	}
	entry.token = newToken
	if err := m.store.Save(orgID, providerID, entry); err != nil {
		return "", fmt.Errorf("persisting refreshed token: %w", err)
	}
	return newToken.AccessToken, nil
}

// SeedToken stores a non-expiring access token directly, bypassing the OAuth
// flow, under the provider's current revision. Intended for tests and local
// development only.
func (m *Manager) SeedToken(orgID, providerID, accessToken string) {
	p, _ := m.find(orgID, providerID)
	_ = m.store.Save(orgID, providerID, &tokenEntry{
		token: &oauth2.Token{
			AccessToken: accessToken,
			Expiry:      time.Now().Add(24 * time.Hour),
		},
		revision: p.revision(),
	})
}

// Disconnect removes the org's stored tokens for the provider. It returns true
// if the provider had a stored token.
//
// For providers using Dynamic Client Registration the registered client is
// deployment-global (shared across all orgs), so it is NOT discarded here —
// disconnecting one org must not break others. The client persists for the
// deployment's lifetime and is re-registered automatically only when its
// client_secret expires (see registerIfNeeded).
func (m *Manager) Disconnect(orgID, providerID string) bool {
	return m.store.Delete(orgID, providerID)
}

// ForgetStoredClient deletes the client Forge registered with an
// organization's stored provider, when the provider is removed or its
// definition changes.
func (m *Manager) ForgetStoredClient(orgID, providerID string) {
	m.credStore.DeleteCredentials(storedClientKey(orgID, providerID))
}

// ListProviders returns the status of the providers an organization's person
// can connect: the host file's activated providers and the organization's
// stored ones. callbackBaseURL is used to compute the redirect URL shown when
// registering the app with the third-party provider.
//
// A provider the person can't see is left out, and a per-person provider's
// connection is the person's own (Subject). A stored provider whose id the
// host file now defines is listed as replaced.
func (m *Manager) ListProviders(orgID, userID, callbackBaseURL string) ([]ProviderStatus, error) {
	rows, err := m.listStored(orgID)
	if err != nil {
		return nil, err
	}
	storedIDs := make(map[string]bool, len(rows))
	for _, row := range rows {
		storedIDs[row.ID] = true
	}

	m.mu.Lock()
	host := make(map[string]ProviderConfig, len(m.providers))
	maps.Copy(host, m.providers)
	active := make(map[string]bool, len(m.activeProviders))
	for id := range m.activeProviders {
		active[id] = true
	}
	m.mu.Unlock()

	out := make([]ProviderStatus, 0, len(active)+len(rows))
	listed := map[string]bool{}
	for id := range active {
		cfg := host[id]
		if !cfg.VisibleTo(orgID, userID) {
			continue
		}
		subject := orgID
		if cfg.PerPerson() {
			if userID == "" {
				continue
			}
			subject = PersonSubject(orgID, userID)
		}
		ps, err := m.status(subject, provider{id: id, cfg: cfg, active: true}, callbackBaseURL)
		if err != nil {
			return nil, err
		}
		ps.Stored, ps.Replaced = storedIDs[id], storedIDs[id]
		out = append(out, ps)
		listed[id] = true
	}
	for i := range rows {
		row := &rows[i]
		if _, defined := host[row.ID]; defined {
			if !listed[row.ID] {
				// The host's provider isn't listed here: show the replaced
				// one, so it can be removed.
				out = append(out, ProviderStatus{
					ID: row.ID, DisplayName: firstNonEmpty(row.Name, row.ID), Scopes: append([]string{}, row.Scopes...),
					CallbackURL: callbackURL(callbackBaseURL), SignIn: SignInOrganization, Stored: true, Replaced: true,
				})
			}
			continue
		}
		ps, err := m.status(orgID, fromStored(row), callbackBaseURL)
		if err != nil {
			return nil, err
		}
		ps.Stored = true
		out = append(out, ps)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// status is one provider's ProviderStatus for a subject.
func (m *Manager) status(subject string, p provider, callbackBaseURL string) (ProviderStatus, error) {
	entry, connected, err := m.loadToken(subject, p.id, p, true)
	if err != nil {
		return ProviderStatus{}, fmt.Errorf("loading OAuth token for provider %q: %w", p.id, err)
	}
	signIn := SignInOrganization
	if p.cfg.PerPerson() {
		signIn = SignInPerson
	}
	ps := ProviderStatus{
		ID:                        p.id,
		DisplayName:               p.cfg.DisplayName,
		Description:               p.cfg.Description,
		Connected:                 connected,
		Scopes:                    p.cfg.Scopes,
		CallbackURL:               callbackURL(callbackBaseURL),
		RequiresClientCredentials: p.cfg.RequiresClientCredentials(),
		RequiresClientSecret:      p.cfg.RequiresClientSecret(),
		SignIn:                    signIn,
	}
	if ps.Scopes == nil {
		ps.Scopes = []string{}
	}
	if connected && !entry.token.Expiry.IsZero() {
		exp := entry.token.Expiry
		ps.ExpiresAt = &exp
	}
	return ps, nil
}

// IsConnected reports whether the org has a token for the provider, from the
// provider's current revision.
func (m *Manager) IsConnected(orgID, providerID string) (bool, error) {
	p, known, err := m.resolve(orgID, providerID)
	if err != nil {
		return false, err
	}
	_, ok, err := m.loadToken(orgID, providerID, p, known)
	return ok, err
}

func (m *Manager) ConnectionSatisfiesScopes(orgID, providerID string, required []string) (bool, []string, error) {
	p, known, err := m.resolve(orgID, providerID)
	if err != nil {
		return false, append([]string{}, required...), err
	}
	entry, connected, err := m.loadToken(orgID, providerID, p, known)
	if err != nil || !connected {
		return false, append([]string{}, required...), err
	}
	granted := make(map[string]struct{}, len(entry.scopes))
	for _, scope := range entry.scopes {
		granted[strings.TrimSpace(scope)] = struct{}{}
	}
	missing := make([]string, 0)
	for _, scope := range required {
		scope = strings.TrimSpace(scope)
		if _, exists := granted[scope]; !exists {
			missing = append(missing, scope)
		}
	}
	return len(missing) == 0, missing, nil
}

func (m *Manager) GrantedScopes(orgID, providerID string) ([]string, bool, error) {
	p, known, err := m.resolve(orgID, providerID)
	if err != nil {
		return nil, false, err
	}
	entry, connected, err := m.loadToken(orgID, providerID, p, known)
	if err != nil || !connected {
		return nil, connected, err
	}
	scopes := append([]string{}, entry.scopes...)
	sort.Strings(scopes)
	return scopes, true, nil
}

// ProviderExists reports whether an organization can connect providerID: a
// host provider a requirement activated, or one of the organization's stored
// providers, which are always active.
func (m *Manager) ProviderExists(orgID, id string) bool {
	p, ok := m.find(orgID, id)
	return ok && p.active
}

// CheckAndUpdateProvider checks whether a host provider exists and its scopes
// allow the given ones, marks it active, and returns true. Returns false if
// the provider is unknown (no state is updated in that case).
func (m *Manager) CheckAndUpdateProvider(providerID string, scopes []string) bool {
	return m.ActivateProviderRequirements("", providerID, scopes) == nil
}

// ActivateProviderRequirements validates one declaration against the provider
// allowlist. A host provider is marked available, without its configured
// scopes changing. A stored provider of orgID is always active and is only
// checked (oauth-providers.md §4). A provider neither defines is
// ErrUnknownProvider; a scope it doesn't allow is ErrUndeclaredScope.
func (m *Manager) ActivateProviderRequirements(orgID, providerID string, scopes []string) error {
	m.mu.Lock()
	cfg, host := m.providers[providerID]
	m.mu.Unlock()
	allowed := cfg.Scopes
	if !host {
		p, known, err := m.resolve(orgID, providerID)
		if err != nil {
			return err
		}
		if !known {
			return fmt.Errorf("%w %q", ErrUnknownProvider, providerID)
		}
		allowed = p.cfg.Scopes
	}
	if undeclared := undeclaredScopes(allowed, scopes); len(undeclared) > 0 {
		return fmt.Errorf("%w: %q for provider %q", ErrUndeclaredScope, undeclared[0], providerID)
	}
	if host {
		m.mu.Lock()
		m.activeProviders[providerID] = struct{}{}
		m.mu.Unlock()
	}
	return nil
}

func undeclaredScopes(allowed, requested []string) []string {
	declared := make(map[string]struct{}, len(allowed))
	for _, s := range allowed {
		declared[strings.TrimSpace(s)] = struct{}{}
	}
	var out []string
	for _, s := range requested {
		normalized := strings.TrimSpace(s)
		if _, found := declared[normalized]; !found {
			out = append(out, normalized)
		}
	}
	return out
}

// UndeclaredScopes lists the requested scopes an organization's provider
// doesn't allow; nil for an unknown provider.
func (m *Manager) UndeclaredScopes(orgID, providerID string, scopes []string) []string {
	p, ok := m.find(orgID, providerID)
	if !ok {
		return nil
	}
	return undeclaredScopes(p.cfg.Scopes, scopes)
}

// ErrPersonRequired is returned for a per-person provider when no person is
// named: a launch no one started can't use one.
var ErrPersonRequired = errors.New("needs the sign-in of the person launching, and no one started this launch")

// ProviderInfo is a configured provider as a profile's form offers it.
type ProviderInfo struct {
	ID          string
	DisplayName string
	Scopes      []string
	Visibility  string
	PerPerson   bool
	Owner       string
	// Stored: one of the organization's own providers.
	Stored bool
}

// ConfiguredProviders lists the providers a person in an organization can
// see, sorted by id: the host file's and the organization's stored ones. The
// profile schema offers these, not only the activated ones ListProviders
// returns.
func (m *Manager) ConfiguredProviders(orgID, userID string) []ProviderInfo {
	rows, err := m.listStored(orgID)
	if err != nil {
		slog.Warn("could not list stored OAuth providers", "org_id", orgID, "error", err)
	}
	m.mu.Lock()
	host := make(map[string]ProviderConfig, len(m.providers))
	maps.Copy(host, m.providers)
	m.mu.Unlock()

	out := []ProviderInfo{}
	for _, id := range slices.Sorted(maps.Keys(host)) {
		cfg := host[id]
		if !cfg.VisibleTo(orgID, userID) {
			continue
		}
		visibility := cfg.Visibility
		if visibility == "" {
			visibility = VisibilityGlobal
		}
		out = append(out, ProviderInfo{
			ID: id, DisplayName: firstNonEmpty(cfg.DisplayName, id), Scopes: append([]string{}, cfg.Scopes...),
			Visibility: visibility, PerPerson: cfg.PerPerson(), Owner: cfg.Owner,
		})
	}
	for _, row := range rows {
		if _, defined := host[row.ID]; defined {
			continue
		}
		out = append(out, ProviderInfo{
			ID: row.ID, DisplayName: firstNonEmpty(row.Name, row.ID), Scopes: append([]string{}, row.Scopes...),
			Visibility: VisibilityOrganization, Stored: true,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// ProviderVisible reports whether a provider is offered to a person in an
// organization: a host provider by its visibility, a stored one to its own
// organization.
func (m *Manager) ProviderVisible(id, orgID, userID string) bool {
	p, ok := m.find(orgID, id)
	if !ok {
		return false
	}
	return p.stored != nil || p.cfg.VisibleTo(orgID, userID)
}

// ProviderConfigured reports whether the host file or the organization
// defines a provider.
func (m *Manager) ProviderConfigured(orgID, id string) bool {
	_, ok := m.find(orgID, id)
	return ok
}

// HostDefines reports whether the host file defines a provider id, visible
// to anyone or not.
func (m *Manager) HostDefines(id string) bool {
	_, ok := m.hostProvider(id)
	return ok
}

// ProviderPrivate reports whether a provider is private to one person.
func (m *Manager) ProviderPrivate(orgID, id string) bool {
	p, _ := m.find(orgID, id)
	return p.cfg.Visibility == VisibilityPrivate
}

// PerPerson reports whether a provider's sign-in is each person's own. A
// stored provider's is always the organization's.
func (m *Manager) PerPerson(orgID, id string) bool {
	p, _ := m.find(orgID, id)
	return p.cfg.PerPerson()
}

// Subject is what a provider's token for a person in an organization is
// stored under: the organization, or for a per-person provider the
// organization and the person. A per-person provider with no person is
// ErrPersonRequired.
func (m *Manager) Subject(orgID, userID, providerID string) (string, error) {
	if !m.PerPerson(orgID, providerID) {
		return orgID, nil
	}
	if strings.TrimSpace(userID) == "" {
		return "", fmt.Errorf("%s %w", firstNonEmpty(m.ProviderDisplayName(orgID, providerID), providerID), ErrPersonRequired)
	}
	return PersonSubject(orgID, userID), nil
}

// ProviderDisplayName returns the display name for a provider.
func (m *Manager) ProviderDisplayName(orgID, id string) string {
	p, _ := m.find(orgID, id)
	return p.cfg.DisplayName
}

// RequiresClientCredentials reports whether the caller must supply a
// client_id (see CheckClientCredentials) to start an auth flow for this
// provider. Providers using Dynamic Client Registration require none.
func (m *Manager) RequiresClientCredentials(orgID, id string) bool {
	p, _ := m.find(orgID, id)
	return p.cfg.RequiresClientCredentials()
}

// RequiresClientSecret reports whether the caller must supply a
// client_secret to start an auth flow for this provider
// (ProviderConfig.RequiresClientSecret).
func (m *Manager) RequiresClientSecret(orgID, id string) bool {
	p, _ := m.find(orgID, id)
	return p.cfg.RequiresClientSecret()
}

// CheckClientCredentials reports whether the client credentials a caller sent
// to start an auth flow fit the provider, with an error to show the caller when
// they do not:
//
//   - a provider using Dynamic Client Registration registers its own client, and
//     one with a configured client_id uses that, so neither may be sent any;
//   - a stored provider with a Client ID and PKCE off takes only the secret:
//     a clientId, if sent, must be its own;
//   - any other provider needs a client_id, and a client_secret unless it uses
//     PKCE. A public client — a desktop or native app (RFC 8252) — has no secret
//     it could keep, and PKCE is what binds the authorization code to it.
//     Without PKCE nothing would, so the secret is required there.
//
// Credentials are compared after trimming surrounding whitespace.
func (m *Manager) CheckClientCredentials(orgID, id, clientID, clientSecret string) error {
	p, _ := m.find(orgID, id)
	cfg := p.cfg

	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	switch {
	case cfg.usesDCR():
		if clientID != "" || clientSecret != "" {
			return errors.New("this provider uses dynamic client registration; do not send clientId or clientSecret")
		}
	case cfg.ClientID != "" && cfg.RequiresClientSecret():
		if clientID != "" && clientID != cfg.ClientID {
			return errors.New("this provider's Client ID is configured; send only clientSecret")
		}
		if clientSecret == "" {
			return errors.New("clientSecret is required: this provider does not use PKCE")
		}
	case cfg.ClientID != "":
		if clientID != "" || clientSecret != "" {
			return errors.New("this provider's client is configured; do not send clientId or clientSecret")
		}
	case clientID == "":
		return errors.New("clientId is required")
	case clientSecret == "" && !cfg.pkce():
		return errors.New("clientSecret is required: this provider does not use PKCE, so it cannot use a public client")
	}
	return nil
}

// AllowsPrivateAddresses reports whether a stored provider's addresses may be
// loopback, private or link-local on this Forge.
func (m *Manager) AllowsPrivateAddresses() bool {
	return m.allowPrivate
}

// DiscoverProvider runs discovery from a provider's URL now, through the
// guarded client, and refreshes the cache connections read
// (oauth-providers.md §3).
func (m *Manager) DiscoverProvider(ctx context.Context, rawURL string) (*Discovery, error) {
	rawURL = strings.TrimSpace(rawURL)
	r, err := m.storedDisco.discoverURL(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	m.storedDisco.put("url|"+rawURL, r)
	return r.discovery(), nil
}

// SpawnProvider is what a spawn needs to know of a provider
// (oauth-providers.md §4, "Agent nodes get the provider in the spawn
// request").
type SpawnProvider struct {
	ID string
	// SignIn is "organization" or "person".
	SignIn      string
	DisplayName string
	Revision    int64
}

// SpawnProviderFor resolves an organization's provider for a spawn of a
// guild its owner (userID) created. ok is false for a provider no one
// defines; visible is false for one the owner can't see.
func (m *Manager) SpawnProviderFor(orgID, userID, id string) (sp SpawnProvider, visible, ok bool) {
	p, ok := m.find(orgID, id)
	if !ok {
		return SpawnProvider{}, false, false
	}
	sp = SpawnProvider{ID: id, SignIn: SignInOrganization, DisplayName: p.displayName(), Revision: p.revision()}
	if p.cfg.PerPerson() {
		sp.SignIn = SignInPerson
	}
	return sp, p.stored != nil || p.cfg.VisibleTo(orgID, userID), true
}

func (m *Manager) cleanExpiredFlows() {
	now := time.Now()
	for k, f := range m.pendingFlows {
		if now.After(f.expiresAt) {
			delete(m.pendingFlows, k)
		}
	}
}

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
