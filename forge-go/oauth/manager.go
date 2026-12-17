package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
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
	// RequiresClientCredentials tells the UI whether to prompt for client
	// credentials: a client_id, and a client_secret unless the provider uses
	// PKCE. False for providers using Dynamic Client Registration and for those
	// with a configured client_id.
	RequiresClientCredentials bool `json:"requiresClientCredentials"`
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

// NewManagerWithStores constructs a Manager with custom token and client
// credentials stores.
func NewManagerWithStores(cfg *ProvidersConfig, store TokenStore, credStore ClientCredentialsStore, opts ...ManagerOption) *Manager {
	hc := &http.Client{Timeout: 30 * time.Second}
	m := &Manager{
		providers:       cfg.Providers,
		activeProviders: make(map[string]struct{}),
		pendingFlows:    make(map[string]*pendingFlow),
		store:           store,
		credStore:       credStore,
		disco:           newDiscoverer(hc),
		httpClient:      hc,
		clientName:      "Forge",
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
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
// launch preflight. A nil scope list uses the provider defaults.
func (m *Manager) GetAuthURLForScopes(ctx context.Context, orgID, providerID, clientID, clientSecret, redirectURL string, scopes []string) (string, string, error) {
	m.mu.Lock()
	_, active := m.activeProviders[providerID]
	cfg := m.providers[providerID]
	m.mu.Unlock()

	if !active {
		return "", "", fmt.Errorf("unknown provider: %s", providerID)
	}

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
	if granted, connected, err := m.GrantedScopes(orgID, providerID); err != nil {
		return "", "", fmt.Errorf("loading existing OAuth grant: %w", err)
	} else if connected {
		requested := make(map[string]struct{}, len(requestedScopes))
		for _, scope := range requestedScopes {
			requested[strings.TrimSpace(scope)] = struct{}{}
		}
		for _, scope := range granted {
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
	// `resource` parameter sent (see below).
	var endpoint oauth2.Endpoint
	usePKCE := cfg.pkce()

	if cfg.UseDCRP {
		res, err := m.disco.resolve(ctx, cfg.ResourceURL)
		if err != nil {
			return "", "", fmt.Errorf("discovering provider %q: %w", providerID, err)
		}
		endpoint = res.endpoint

		clientID, clientSecret, err = m.registerIfNeeded(ctx, providerID, res, redirectURL, requestedScopes)
		if err != nil {
			return "", "", fmt.Errorf("registering client for %q: %w", providerID, err)
		}
		// A dynamically registered public client has no client_secret, so PKCE is
		// the only thing binding the code to this client: force it on.
		if res.supportsPublicClient() {
			usePKCE = true
		}
	} else {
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
		orgID:        orgID,
		providerID:   providerID,
		clientID:     clientID,
		clientSecret: clientSecret,
		codeVerifier: verifier,
		redirectURL:  redirectURL,
		endpoint:     endpoint,
		resource:     cfg.ResourceURL,
		scopes:       requestedScopes,
		expiresAt:    time.Now().Add(10 * time.Minute),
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
	if cfg.ResourceURL != "" {
		authOpts = append(authOpts, resourceParamOption(cfg.ResourceURL))
	}
	return oc.AuthCodeURL(state, authOpts...), state, nil
}

// registerIfNeeded returns the deployment-global client credentials for the
// provider, registering a new client via Dynamic Client Registration (RFC 7591)
// when none exist or the stored client_secret has expired. The client is shared
// across all orgs, so it is keyed by providerID only.
func (m *Manager) registerIfNeeded(ctx context.Context, providerID string, res *resolvedProvider, redirectURL string, requestedScopes []string) (string, string, error) {
	loadedCreds, ok, err := m.credStore.LoadCredentials(providerID)
	if err != nil {
		return "", "", fmt.Errorf("loading OAuth client credentials: %w", err)
	}
	if ok && !loadedCreds.expired() {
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
	resp, err := oauthex.RegisterClient(ctx, res.registrationEndpoint, meta, m.httpClient)
	if err != nil {
		return "", "", err
	}

	creds := &clientCredentials{
		ClientID:        resp.ClientID,
		ClientSecret:    resp.ClientSecret,
		SecretExpiresAt: resp.ClientSecretExpiresAt,
	}
	if err := m.credStore.SaveCredentials(providerID, creds); err != nil {
		return "", "", fmt.Errorf("persisting client credentials: %w", err)
	}
	return resp.ClientID, resp.ClientSecret, nil
}

// ExchangeCode validates the state from a callback and exchanges the code for
// tokens. It returns the provider the state resolved to (usable for display even
// on some errors), so the callback need not carry the provider in its URL.
func (m *Manager) ExchangeCode(ctx context.Context, code, state string) (providerID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	flow, ok := m.pendingFlows[state]
	if !ok {
		return "", fmt.Errorf("unknown or expired state")
	}
	delete(m.pendingFlows, state)
	providerID = flow.providerID

	if time.Now().After(flow.expiresAt) {
		return providerID, fmt.Errorf("auth flow expired")
	}

	if _, active := m.activeProviders[flow.providerID]; !active {
		return providerID, fmt.Errorf("unknown provider: %s", flow.providerID)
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
	token, err := oc.Exchange(ctx, code, exchangeOpts...)
	if err != nil {
		return providerID, fmt.Errorf("exchanging code: %w", err)
	}

	return providerID, m.store.Save(flow.orgID, flow.providerID, &tokenEntry{
		token:        token,
		clientID:     flow.clientID,
		clientSecret: flow.clientSecret,
		endpoint:     endpoint,
		scopes:       flow.scopes,
		resource:     flow.resource,
	})
}

// GetAccessToken returns a valid access token for the provider, refreshing it
// if it expires within 60 seconds. A token with no expiry never expires and is
// returned as-is.
func (m *Manager) GetAccessToken(ctx context.Context, orgID, providerID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok, err := m.store.Load(orgID, providerID)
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

	// RFC 8707: the refresh must carry the same resource indicator, otherwise the
	// renewed token can come back scoped to a different audience. x/oauth2 builds
	// the refresh request itself and exposes no per-request option, so the
	// parameter is injected by the HTTP client (see resource_param.go).
	if entry.resource != "" {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, m.resourceParamClient(entry.resource))
	}

	ts := (&oauth2.Config{
		ClientID:     entry.clientID,
		ClientSecret: entry.clientSecret,
		Endpoint:     entry.endpoint,
	}).TokenSource(ctx, entry.token)

	newToken, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("refreshing token: %w: %w", ErrRefreshFailed, err)
	}
	entry.token = newToken
	if err := m.store.Save(orgID, providerID, entry); err != nil {
		return "", fmt.Errorf("persisting refreshed token: %w", err)
	}
	return newToken.AccessToken, nil
}

// SeedToken stores a non-expiring access token directly, bypassing the OAuth
// flow. Intended for tests and local development only.
func (m *Manager) SeedToken(orgID, providerID, accessToken string) {
	_ = m.store.Save(orgID, providerID, &tokenEntry{
		token: &oauth2.Token{
			AccessToken: accessToken,
			Expiry:      time.Now().Add(24 * time.Hour),
		},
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

// ListProviders returns the status of all configured providers for the given
// org. callbackBaseURL is used to compute the per-provider redirect URL shown
// when registering the app with the third-party provider.
// Only providers that have been activated via CheckAndUpdateProvider are returned.
//
// A provider the person can't see is left out, and a per-person provider's
// connection is the person's own (Subject).
func (m *Manager) ListProviders(orgID, userID, callbackBaseURL string) ([]ProviderStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]ProviderStatus, 0, len(m.activeProviders))
	for id := range m.activeProviders {
		cfg := m.providers[id]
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
		entry, connected, err := m.store.Load(subject, id)
		if err != nil {
			return nil, fmt.Errorf("loading OAuth token for provider %q: %w", id, err)
		}
		ps := ProviderStatus{
			ID:                        id,
			DisplayName:               cfg.DisplayName,
			Description:               cfg.Description,
			Connected:                 connected,
			Scopes:                    cfg.Scopes,
			CallbackURL:               callbackURL(callbackBaseURL),
			RequiresClientCredentials: cfg.RequiresClientCredentials(),
		}
		if connected && !entry.token.Expiry.IsZero() {
			exp := entry.token.Expiry
			ps.ExpiresAt = &exp
		}
		out = append(out, ps)
	}
	return out, nil
}

// IsConnected reports whether the org has a stored token for the provider.
func (m *Manager) IsConnected(orgID, providerID string) (bool, error) {
	_, ok, err := m.store.Load(orgID, providerID)
	return ok, err
}

func (m *Manager) ConnectionSatisfiesScopes(orgID, providerID string, required []string) (bool, []string, error) {
	entry, connected, err := m.store.Load(orgID, providerID)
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
	entry, connected, err := m.store.Load(orgID, providerID)
	if err != nil || !connected {
		return nil, connected, err
	}
	scopes := append([]string{}, entry.scopes...)
	sort.Strings(scopes)
	return scopes, true, nil
}

// ProviderExists reports whether providerID is active (i.e. registered via CheckAndUpdateProvider).
func (m *Manager) ProviderExists(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.activeProviders[id]
	return ok
}

// CheckAndUpdateProvider checks whether providerID exists, merges the given scopes into
// the provider's scope list, marks the provider as active, and returns true.
// Returns false if the provider is unknown (no state is updated in that case).
func (m *Manager) CheckAndUpdateProvider(providerID string, scopes []string) bool {
	return m.ActivateProviderRequirements(providerID, scopes) == nil
}

// ActivateProviderRequirements validates one declaration against the provider
// allowlist and marks the provider available without mutating its configured
// scopes.
func (m *Manager) ActivateProviderRequirements(providerID string, scopes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, ok := m.providers[providerID]
	if !ok {
		return fmt.Errorf("unknown OAuth provider %q", providerID)
	}
	declared := make(map[string]struct{}, len(cfg.Scopes))
	for _, s := range cfg.Scopes {
		declared[strings.TrimSpace(s)] = struct{}{}
	}
	for _, s := range scopes {
		normalized := strings.TrimSpace(s)
		if _, found := declared[normalized]; !found {
			return fmt.Errorf("%w: %q for provider %q", ErrUndeclaredScope, normalized, providerID)
		}
	}
	m.activeProviders[providerID] = struct{}{}
	return nil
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
}

// ConfiguredProviders lists the configured providers a person in an
// organization can see, sorted by id: the profile schema offers these, not
// only the activated ones ListProviders returns.
func (m *Manager) ConfiguredProviders(orgID, userID string) []ProviderInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ProviderInfo{}
	for _, id := range slices.Sorted(maps.Keys(m.providers)) {
		cfg := m.providers[id]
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

// ProviderVisible reports whether a configured provider is offered to a
// person in an organization.
func (m *Manager) ProviderVisible(id, orgID, userID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, ok := m.providers[id]
	return ok && cfg.VisibleTo(orgID, userID)
}

// ProviderConfigured reports whether the provider file names a provider.
func (m *Manager) ProviderConfigured(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.providers[id]
	return ok
}

// ProviderPrivate reports whether a provider is private to one person.
func (m *Manager) ProviderPrivate(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providers[id].Visibility == VisibilityPrivate
}

// PerPerson reports whether a provider's sign-in is each person's own.
func (m *Manager) PerPerson(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providers[id].PerPerson()
}

// Subject is what a provider's token for a person in an organization is
// stored under: the organization, or for a per-person provider the
// organization and the person. A per-person provider with no person is
// ErrPersonRequired.
func (m *Manager) Subject(orgID, userID, providerID string) (string, error) {
	if !m.PerPerson(providerID) {
		return orgID, nil
	}
	if strings.TrimSpace(userID) == "" {
		return "", fmt.Errorf("%s %w", firstNonEmpty(m.ProviderDisplayName(providerID), providerID), ErrPersonRequired)
	}
	return PersonSubject(orgID, userID), nil
}

// ProviderDisplayName returns the display name for a provider.
func (m *Manager) ProviderDisplayName(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providers[id].DisplayName
}

// RequiresClientCredentials reports whether the caller must supply client
// credentials — a client_id, and a client_secret unless the provider uses PKCE
// (see CheckClientCredentials) — to start an auth flow for this provider.
// Providers using Dynamic Client Registration require none.
func (m *Manager) RequiresClientCredentials(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providers[id].RequiresClientCredentials()
}

// CheckClientCredentials reports whether the client credentials a caller sent
// to start an auth flow fit the provider, with an error to show the caller when
// they do not:
//
//   - a provider using Dynamic Client Registration registers its own client, and
//     one with a configured client_id uses that, so neither may be sent any;
//   - any other provider needs a client_id, and a client_secret unless it uses
//     PKCE. A public client — a desktop or native app (RFC 8252) — has no secret
//     it could keep, and PKCE is what binds the authorization code to it.
//     Without PKCE nothing would, so the secret is required there.
//
// Credentials are compared after trimming surrounding whitespace.
func (m *Manager) CheckClientCredentials(id, clientID, clientSecret string) error {
	m.mu.Lock()
	cfg := m.providers[id]
	m.mu.Unlock()

	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	switch {
	case cfg.UseDCRP:
		if clientID != "" || clientSecret != "" {
			return errors.New("this provider uses dynamic client registration; do not send clientId or clientSecret")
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
