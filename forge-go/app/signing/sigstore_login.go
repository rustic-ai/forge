package signing

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore/pkg/oauthflow"
	"golang.org/x/oauth2"
)

// DefaultOIDCIssuer is Sigstore's public-good OIDC issuer, used when the
// signing config can't be read.
const DefaultOIDCIssuer = "https://oauth2.sigstore.dev/auth"

// sigstoreClientID is the public client id Sigstore's issuer accepts from
// command-line tools (cosign uses the same).
const sigstoreClientID = "sigstore"

// LoginProviders are the sign-in choices on Sigstore's public issuer.
var LoginProviders = map[string]string{
	"github":    oauthflow.PublicInstanceGithubAuthSubURL,
	"google":    oauthflow.PublicInstanceGoogleAuthSubURL,
	"microsoft": oauthflow.PublicInstanceMicrosoftAuthSubURL,
}

// LoginOptions configures LoginIDToken.
type LoginOptions struct {
	// Provider preselects github, google or microsoft. Empty lets the
	// person choose in the browser.
	Provider string
	// Issuer overrides the OIDC issuer (default: from Sigstore's signing
	// config, else DefaultOIDCIssuer).
	Issuer string
	// Input and Output are used when no browser can be opened: the login
	// URL is printed and the verification code is read back.
	Input  io.Reader
	Output io.Writer
	// OpenBrowser opens the login URL (default: the system browser).
	OpenBrowser func(url string) error
}

// LoginIDToken gets an OIDC identity token for Sigstore by signing in through
// the browser, as cosign does: a local listener receives the redirect, and
// PKCE and a nonce protect the exchange. It returns the token and the
// identity it names (usually an email address).
func LoginIDToken(ctx context.Context, opts LoginOptions) (string, string, error) {
	getter, err := loginTokenGetter(opts)
	if err != nil {
		return "", "", err
	}
	issuer := opts.Issuer
	if issuer == "" {
		issuer = sigstoreOIDCIssuer()
	}
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return "", "", fmt.Errorf("sigstore sign-in %s: %w", issuer, err)
	}
	config := oauth2.Config{
		ClientID: sigstoreClientID,
		Endpoint: provider.Endpoint(),
		Scopes:   []string{oidc.ScopeOpenID, "email"},
	}
	token, err := getter.GetIDToken(provider, config)
	if err != nil {
		return "", "", fmt.Errorf("sigstore sign-in: %w", err)
	}
	return token.RawString, token.Subject, nil
}

func loginTokenGetter(opts LoginOptions) (*oauthflow.InteractiveIDTokenGetter, error) {
	getter := &oauthflow.InteractiveIDTokenGetter{
		HTMLPage:      oauthflow.DefaultIDTokenGetter.HTMLPage,
		Input:         opts.Input,
		Output:        opts.Output,
		BrowserOpener: opts.OpenBrowser,
	}
	if name := strings.ToLower(strings.TrimSpace(opts.Provider)); name != "" {
		connector, ok := LoginProviders[name]
		if !ok {
			return nil, fmt.Errorf("unknown sign-in provider %q (use github, google or microsoft)", opts.Provider)
		}
		getter.ExtraAuthURLParams = []oauth2.AuthCodeOption{oauthflow.ConnectorIDOpt(connector)}
	}
	return getter, nil
}

// sigstoreOIDCIssuer reads the issuer from Sigstore's signing config,
// falling back to the public-good default.
func sigstoreOIDCIssuer() string {
	client, err := tufClient()
	if err != nil {
		return DefaultOIDCIssuer
	}
	config, err := root.GetSigningConfig(client)
	if err != nil {
		return DefaultOIDCIssuer
	}
	service, err := root.SelectService(config.OIDCProviderURLs(), []uint32{1}, time.Now())
	if err != nil || service.URL == "" {
		return DefaultOIDCIssuer
	}
	return service.URL
}
