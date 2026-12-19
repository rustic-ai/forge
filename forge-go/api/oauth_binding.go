package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"os"
	"strings"
)

// OAuthCallbackBindingEnv says how an OAuth callback proves it comes back to
// the browser that started the connection (oauth-providers.md §1):
//
//   - "cookie": authorize sets a short-lived HttpOnly, SameSite=Lax cookie
//     holding a hash of the flow's state, and the callback is refused
//     without it. A link to a provider's sign-in page that someone else
//     started can then no longer connect their organization to the account
//     of whoever follows it (login CSRF). It needs the callback on the same
//     host as the authorize call, in the same browser.
//   - "off": the state alone identifies the flow.
//
// The default is "cookie" in external (hosted) identity mode and "off" in
// local mode: desktop Studio calls authorize from its own window and opens
// the provider in the system browser, which never sees a cookie set there,
// and a local Forge has one person, so there is no one else's organization
// to connect.
const OAuthCallbackBindingEnv = "FORGE_OAUTH_CALLBACK_BINDING"

const (
	callbackBindingCookie = "cookie"
	callbackBindingOff    = "off"
	flowCookiePrefix      = "forge_oauth_"
	flowCookieMaxAge      = 600 // the pending flow's own lifetime
)

// callbackBinding is the binding OAuthCallbackBindingEnv selects.
func callbackBinding() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(OAuthCallbackBindingEnv))) {
	case callbackBindingCookie:
		return callbackBindingCookie
	case callbackBindingOff:
		return callbackBindingOff
	}
	if envString("FORGE_IDENTITY_MODE", "local") == "local" {
		return callbackBindingOff
	}
	return callbackBindingCookie
}

// flowCookie names a flow's cookie and holds the hash of its state; the
// state itself is never stored in the browser outside the provider's URL.
func flowCookie(state string) (name, value string) {
	sum := sha256.Sum256([]byte(state))
	value = hex.EncodeToString(sum[:])
	return flowCookiePrefix + value[:16], value
}

// bindFlow sets the cookie the callback checks, when the binding is on.
func bindFlow(w http.ResponseWriter, r *http.Request, state string) {
	if callbackBinding() != callbackBindingCookie {
		return
	}
	name, value := flowCookie(state)
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: flowCookieMaxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r),
	})
}

// flowBound reports whether a callback comes back to the browser that
// started its flow, and clears the cookie. It is true when the binding is
// off.
func flowBound(w http.ResponseWriter, r *http.Request, state string) bool {
	if callbackBinding() != callbackBindingCookie {
		return true
	}
	name, value := flowCookie(state)
	cookie, err := r.Cookie(name)
	if err != nil {
		return false
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r),
	})
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(value)) == 1
}

// requestIsHTTPS reports whether the browser reached Forge over https,
// directly or through a proxy that says so.
func requestIsHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
