package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/rustic-ai/forge/forge-go/oauth"
)

type authorizeRequest struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	// RedirectURL is accepted from older callers and ignored
	// (oauth-providers.md §1, P3): the callback is always Forge's own.
	RedirectURL string `json:"redirectUrl"`
}

type authorizeResponse struct {
	AuthURL string `json:"authUrl"`
}

// validateOrgID rejects empty IDs and values containing | (the StoreKey
// delimiter) or control characters, which would interfere with key parsing
// and safe storage of the resulting key.
func validateOrgID(id string) error {
	if id == "" {
		return fmt.Errorf("org_id is required")
	}
	if strings.ContainsFunc(id, func(r rune) bool {
		return r == '|' || unicode.IsControl(r)
	}) {
		return fmt.Errorf("org_id contains invalid characters")
	}
	return nil
}

// The OAuth endpoints are part of the generated contract (see
// api/contract_server.go). They are served both bare and under /rustic, so the
// callback URL prefix is derived from the incoming request rather than fixed at
// registration time.
//
// The callback itself is provider- and org-agnostic: the flow is identified
// entirely by the opaque state inside ExchangeCode.
func oauthRoutePrefix(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/rustic/") {
		return "/rustic"
	}
	return ""
}

// oauthOrg is the organization an OAuth route's path names, once the
// identity rule accepts it (oauth-providers.md §1, P2): a path naming another
// organization than the caller's is refused with 403. It answers the request
// when it refuses.
func (s *Server) oauthOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	orgID := strings.TrimSpace(r.PathValue("org_id"))
	if err := validateOrgID(orgID); err != nil {
		ReplyError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	return s.requestOrg(w, r, orgID)
}

// oauthConnectPermission refuses, with 403 naming org.integrations.manage, a
// connect or disconnect of an organization sign-in by a caller who isn't an
// organization admin (oauth-providers.md §5, "Who may do it"). A per-person
// sign-in is each person's own. It answers the request when it refuses.
func (s *Server) oauthConnectPermission(w http.ResponseWriter, r *http.Request, orgID, providerID string) bool {
	if s.oauthManager.PerPerson(orgID, providerID) {
		return true
	}
	return s.orgPermission(w, r, PermissionOrgIntegrationsManage, "only an organization admin can connect or disconnect the organization's sign-in")
}

// connectFailure is what a caller is told of a connection Forge couldn't
// start: fixed text for each failure Forge knows (oauth-providers.md §1), so
// no provider response, resolved address or provider-supplied text reaches
// the caller. Scope errors carry only the requirement's own scopes. Any
// other error is logged, shortened, and summarized.
func connectFailure(providerID string, err error) string {
	fixed := []struct {
		err  error
		text string
	}{
		{oauth.ErrAddressRefused, "the provider's address is one this Forge does not connect to"},
		{oauth.ErrUnreachable, "the provider could not be reached"},
		{oauth.ErrNoMetadata, "the provider's URL no longer publishes usable OAuth metadata"},
		{oauth.ErrNoClientRegistration, "the provider no longer registers clients itself; an admin must add its Client ID"},
	}
	for _, known := range fixed {
		if errors.Is(err, known.err) {
			slog.Warn("an OAuth connection could not start", "provider", providerID, "error", logText(err.Error()))
			return known.text
		}
	}
	for _, known := range []error{oauth.ErrUndeclaredScope, oauth.ErrScopeReduction} {
		if errors.Is(err, known) {
			return err.Error()
		}
	}
	slog.Warn("an OAuth connection could not start", "provider", providerID, "error", logText(err.Error()))
	return "failed to start the OAuth connection"
}

// maxLogText caps text from outside Forge (a provider's response, a
// callback's query) before it is logged.
const maxLogText = 256

// logText shortens text from outside Forge for a log line and drops its
// control characters.
func logText(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	if runes := []rune(text); len(runes) > maxLogText {
		return string(runes[:maxLogText]) + "..."
	}
	return text
}

func (s *Server) handleOAuthListProviders() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.oauthOrg(w, r)
		if !ok {
			return
		}
		providers, err := s.oauthManager.ListProviders(orgID, s.callerID(r, ""), s.publicBaseURL()+oauthRoutePrefix(r))
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, providers)
	}
}

func (s *Server) handleOAuthAuthorize() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.oauthOrg(w, r)
		if !ok {
			return
		}
		providerID := strings.TrimSpace(r.PathValue("provider_id"))
		if !s.oauthManager.ProviderExists(orgID, providerID) {
			ReplyError(w, http.StatusNotFound, "unknown provider: "+providerID)
			return
		}

		// The body's redirectUrl is ignored (P3): the callback is always
		// Forge's own.
		var req authorizeRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		subject, ok := s.oauthSubject(w, r, orgID, providerID)
		if !ok {
			return
		}
		if !s.oauthConnectPermission(w, r, orgID, providerID) {
			return
		}
		clientID := strings.TrimSpace(req.ClientID)
		clientSecret := strings.TrimSpace(req.ClientSecret)
		// Validation depends on the provider's auth mode: static providers need a
		// client_id, and a client_secret unless they use PKCE; providers using
		// Dynamic Client Registration register their own and must not be sent any.
		if err := s.oauthManager.CheckClientCredentials(orgID, providerID, clientID, clientSecret); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}

		// Single constant callback for all providers; the flow is identified
		// by state at callback time.
		redirectURL := s.publicBaseURL() + oauthRoutePrefix(r) + "/oauth/callback"
		authURL, state, err := s.oauthManager.GetAuthURL(r.Context(), subject, providerID, clientID, clientSecret, redirectURL)
		if errors.Is(err, oauth.ErrScopeReduction) {
			ReplyError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, connectFailure(providerID, err))
			return
		}
		bindFlow(w, r, state)

		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.Encode(authorizeResponse{AuthURL: authURL}) //nolint:errcheck
	}
}

func (s *Server) handleOAuthCallback() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		state := strings.TrimSpace(r.URL.Query().Get("state"))

		// A failure shows a fixed message and is logged with its detail
		// (oauth-providers.md §1, P1): neither the provider's ?error= nor the
		// exchange's error reaches the page.
		if code == "" || state == "" {
			slog.Warn("OAuth callback failed", "error", logText(r.URL.Query().Get("error")),
				"error_description", logText(r.URL.Query().Get("error_description")), "missing_code_or_state", true)
			writeCallbackPage(w, false, "")
			return
		}

		// The callback must come back to the browser that started the flow
		// (OAuthCallbackBindingEnv); a refused one leaves the flow pending
		// until it expires.
		if !flowBound(w, r, state) {
			slog.Warn("OAuth callback failed: it did not come back to the browser that started the connection")
			writeCallbackPage(w, false, "")
			return
		}

		// The org and provider are recovered from the pendingFlow via state, so
		// the callback URL itself carries no path parameters.
		connected, err := s.oauthManager.ExchangeCode(r.Context(), code, state)
		if err != nil {
			slog.Warn("OAuth callback failed", "org_id", connected.OrgID, "provider", connected.ProviderID, "error", logText(err.Error()))
			writeCallbackPage(w, false, "")
			return
		}

		writeCallbackPage(w, true, connected.DisplayName)
	}
}

func (s *Server) handleOAuthStatus() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.oauthOrg(w, r)
		if !ok {
			return
		}
		providerID := strings.TrimSpace(r.PathValue("provider_id"))
		if !s.oauthManager.ProviderExists(orgID, providerID) {
			ReplyError(w, http.StatusNotFound, "unknown provider: "+providerID)
			return
		}
		subject, ok := s.oauthSubject(w, r, orgID, providerID)
		if !ok {
			return
		}
		connected, err := s.oauthManager.IsConnected(subject, providerID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, map[string]bool{
			"isConnected": connected,
		})
	}
}

func (s *Server) handleOAuthDisconnect() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.oauthOrg(w, r)
		if !ok {
			return
		}
		providerID := strings.TrimSpace(r.PathValue("provider_id"))
		if !s.oauthManager.ProviderExists(orgID, providerID) {
			ReplyError(w, http.StatusNotFound, "unknown provider: "+providerID)
			return
		}
		subject, ok := s.oauthSubject(w, r, orgID, providerID)
		if !ok {
			return
		}
		if !s.oauthConnectPermission(w, r, orgID, providerID) {
			return
		}
		disconnected := s.oauthManager.Disconnect(subject, providerID)
		ReplyJSON(w, http.StatusOK, map[string]interface{}{
			"providerId":   providerID,
			"disconnected": disconnected,
		})
	}
}

// publicBaseURL returns the externally reachable base URL for this server.
// It prefers FORGE_MANAGER_API_BASE_URL (set via --manager-api-base-url) and
// falls back to deriving from the bind address.
func (s *Server) publicBaseURL() string {
	if base := strings.TrimRight(os.Getenv("FORGE_MANAGER_API_BASE_URL"), "/"); base != "" {
		return base
	}
	return listenAddrToBaseURL(s.listenAddr)
}

func listenAddrToBaseURL(listenAddr string) string {
	host := listenAddr
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	return "http://" + host
}

// callbackPage is Forge's OAuth callback page. html/template escapes the
// provider's name, which an admin may have typed.
var callbackPage = template.Must(template.New("callback").Parse(`<!doctype html><html><head><meta charset="utf-8"><title>{{.Title}}</title></head><body>` +
	`<h2>{{.Heading}}</h2><p>{{.Text}}</p></body></html>`))

// writeCallbackPage writes the callback page: success names the provider, a
// failure shows the fixed text (oauth-providers.md, "Copy").
func writeCallbackPage(w http.ResponseWriter, success bool, providerName string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	page := struct{ Title, Heading, Text string }{
		Title:   "Connection failed",
		Heading: "Connection failed",
		Text:    "The connection failed. Close this tab and try again.",
	}
	status := http.StatusBadRequest
	if success {
		status = http.StatusOK
		page.Title = "Connected"
		page.Heading = "Connected to " + providerName
		page.Text = "Authentication successful. You can close this tab and return to the app."
	}
	w.WriteHeader(status)
	_ = callbackPage.Execute(w, page)
}

// oauthSubject is what the caller's token for a provider in an organization
// is stored under (oauth.Manager.Subject): the organization, or the
// organization and the caller for a per-person provider. A provider the
// caller can't see is unknown to them (404). It answers the request when it
// refuses.
func (s *Server) oauthSubject(w http.ResponseWriter, r *http.Request, orgID, providerID string) (string, bool) {
	userID := s.callerID(r, "")
	if !s.oauthManager.ProviderVisible(providerID, orgID, userID) {
		ReplyError(w, http.StatusNotFound, fmt.Sprintf("No sign-in provider named %s.", providerID))
		return "", false
	}
	subject, err := s.oauthManager.Subject(orgID, userID, providerID)
	if err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, err.Error())
		return "", false
	}
	return subject, true
}
