package signing

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// fakeIssuer is a minimal OIDC provider: discovery, an authorize endpoint
// (driven by the test's browser), a PKCE-checking token endpoint and JWKS.
type fakeIssuer struct {
	*httptest.Server
	key       *rsa.PrivateKey
	mu        sync.Mutex
	challenge string
	nonce     string
	connector string
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{key: key}
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                                f.URL,
			"authorization_endpoint":                f.URL + "/authorize",
			"token_endpoint":                        f.URL + "/token",
			"jwks_uri":                              f.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		f.mu.Lock()
		challenge, nonce := f.challenge, f.nonce
		f.mu.Unlock()
		if r.Form.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims, _ := json.Marshal(map[string]interface{}{
			"iss": f.URL, "aud": "sigstore", "sub": "123", "email": "dev@example.com", "email_verified": true,
			"nonce": nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		})
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		signed, err := signer.Sign(claims)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		raw, _ := signed.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "at", "token_type": "Bearer", "id_token": raw, "expires_in": 60})
	})
	t.Cleanup(f.Close)
	return f
}

// browser plays the person signing in: it reads the authorize URL and
// sends the code back to Forge's local listener.
func (f *fakeIssuer) browser(t *testing.T) func(string) error {
	return func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		q := u.Query()
		f.mu.Lock()
		f.challenge, f.nonce, f.connector = q.Get("code_challenge"), q.Get("nonce"), q.Get("connector_id")
		f.mu.Unlock()
		if q.Get("client_id") != "sigstore" || !strings.Contains(q.Get("scope"), "email") {
			t.Errorf("authorize query = %v", q)
		}
		go func() {
			resp, err := http.Get(q.Get("redirect_uri") + "?state=" + url.QueryEscape(q.Get("state")) + "&code=the-code")
			if err != nil {
				t.Errorf("redirect: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
		return nil
	}
}

func TestLoginIDToken(t *testing.T) {
	issuer := newFakeIssuer(t)
	var out strings.Builder
	token, subject, err := LoginIDToken(context.Background(), LoginOptions{
		Issuer: issuer.URL, Provider: "GitHub", Output: &out, OpenBrowser: issuer.browser(t),
	})
	if err != nil {
		t.Fatalf("login: %v (output %q)", err, out.String())
	}
	if subject != "dev@example.com" || strings.Count(token, ".") != 2 {
		t.Fatalf("subject %q token %q", subject, token)
	}
	if issuer.connector != LoginProviders["github"] {
		t.Fatalf("connector_id = %q", issuer.connector)
	}
}

func TestLoginIDTokenRejectsUnknownProvider(t *testing.T) {
	if _, _, err := LoginIDToken(context.Background(), LoginOptions{Issuer: "https://unused.invalid", Provider: "myspace"}); err == nil || !strings.Contains(err.Error(), "myspace") {
		t.Fatalf("err = %v", err)
	}
}

func TestAmbientIDTokenNone(t *testing.T) {
	t.Setenv("SIGSTORE_ID_TOKEN", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	if _, err := AmbientIDToken(context.Background()); err != ErrNoAmbientToken {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("SIGSTORE_ID_TOKEN", "tok")
	if token, err := AmbientIDToken(context.Background()); err != nil || token != "tok" {
		t.Fatalf("token %q err %v", token, err)
	}
}
