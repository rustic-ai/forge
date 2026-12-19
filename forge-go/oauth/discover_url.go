package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// DiscoveryKind is which metadata document answered for a provider's URL
// (oauth-providers.md §3, "Discovery from the URL").
type DiscoveryKind string

const (
	// DiscoveryProtectedResource: the URL is a protected resource (RFC 9728),
	// whose authorization server published RFC 8414 metadata. Tokens are then
	// requested for the URL as the RFC 8707 resource.
	DiscoveryProtectedResource DiscoveryKind = "protected_resource"
	// DiscoveryAuthorizationServer: the URL is an authorization server's
	// issuer, with RFC 8414 metadata.
	DiscoveryAuthorizationServer DiscoveryKind = "authorization_server"
	// DiscoveryOpenIDConnect: the URL is an OpenID Connect issuer.
	DiscoveryOpenIDConnect DiscoveryKind = "openid_connect"
)

const wkOpenIDConfiguration = "/.well-known/openid-configuration"

// ErrNoMetadata is a URL that answered but published no usable discovery
// metadata.
var ErrNoMetadata = errors.New("oauth: no discovery metadata is published at this address")

// ErrUnreachable is a URL that never answered.
var ErrUnreachable = errors.New("oauth: the address could not be reached")

// Discovery is what a provider's URL publishes, as the discover route
// reports it.
type Discovery struct {
	Kind                  DiscoveryKind
	Issuer                string
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string
	ScopesSupported       []string
	// SupportsPKCE: the metadata lists S256.
	SupportsPKCE bool
}

// SupportsDCR reports whether the provider registers clients itself (RFC
// 7591), so no Client ID is needed.
func (d *Discovery) SupportsDCR() bool { return d.RegistrationEndpoint != "" }

func (r *resolvedProvider) discovery() *Discovery {
	return &Discovery{
		Kind:                  r.kind,
		Issuer:                r.issuer,
		AuthorizationEndpoint: r.endpoint.AuthURL,
		TokenEndpoint:         r.endpoint.TokenURL,
		RegistrationEndpoint:  r.registrationEndpoint,
		ScopesSupported:       append([]string{}, r.scopesSupported...),
		SupportsPKCE:          r.supportsS256,
	}
}

// asMetadata is the part of RFC 8414 and OpenID Connect discovery metadata
// Forge reads.
type asMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
}

// prMetadata is the part of RFC 9728 protected resource metadata Forge reads.
type prMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
}

// sameIdentifier compares an issuer or resource identifier with the URL it
// was looked up from, ignoring one trailing slash.
func sameIdentifier(a, b string) bool {
	return strings.TrimSuffix(strings.TrimSpace(a), "/") == strings.TrimSuffix(strings.TrimSpace(b), "/")
}

// resolveURL discovers a stored provider's endpoints from its URL, cached for
// discoveryTTL as resource_url discovery is.
func (d *discoverer) resolveURL(ctx context.Context, raw string) (*resolvedProvider, error) {
	raw = strings.TrimSpace(raw)
	key := "url|" + raw
	if r, ok := d.get(key); ok {
		return r, nil
	}
	r, err := d.discoverURL(ctx, raw)
	if err != nil {
		return nil, err
	}
	d.put(key, r)
	return r, nil
}

// discoverURL tries, in order, and takes the first that answers:
//  1. the URL as a protected resource: RFC 9728 metadata, then its
//     authorization server's RFC 8414 metadata;
//  2. the URL as an authorization server: RFC 8414 metadata, inserted ahead
//     of the URL's path;
//  3. the URL as an OpenID Connect issuer: openid-configuration appended to
//     the URL's path, whose issuer must equal the URL.
//
// A URL that never answers is ErrUnreachable (or ErrAddressRefused); one
// that answers without usable metadata is ErrNoMetadata. Response bodies are
// never part of an error.
func (d *discoverer) discoverURL(ctx context.Context, raw string) (*resolvedProvider, error) {
	reached := false
	var problems []string

	// 1. A protected resource.
	if prmURL, err := wellKnownURL(raw, wkProtectedResource); err == nil {
		var prm prMetadata
		answered, err := d.getJSON(ctx, prmURL, &prm)
		if errors.Is(err, ErrAddressRefused) {
			return nil, err
		}
		reached = reached || answered
		if err == nil && len(prm.AuthorizationServers) > 0 && sameIdentifier(prm.Resource, raw) {
			issuer := strings.TrimSpace(prm.AuthorizationServers[0])
			r, problem, err := d.authorizationServer(ctx, issuer)
			if err != nil {
				return nil, err
			}
			if r != nil {
				r.kind = DiscoveryProtectedResource
				return r, nil
			}
			return nil, fmt.Errorf("%w: the resource's authorization server %s", ErrNoMetadata, problem)
		}
	}

	// 2. An authorization server.
	r, problem, err := d.authorizationServer(ctx, raw)
	if err != nil {
		if !errors.Is(err, ErrUnreachable) {
			return nil, err
		}
	} else {
		reached = true
		if r != nil {
			r.kind = DiscoveryAuthorizationServer
			return r, nil
		}
		if problem != "" && problem != "publishes no RFC 8414 metadata" {
			problems = append(problems, "RFC 8414 metadata "+problem)
		}
	}

	// 3. An OpenID Connect issuer.
	var meta asMetadata
	answered, err := d.getJSON(ctx, strings.TrimSuffix(raw, "/")+wkOpenIDConfiguration, &meta)
	if errors.Is(err, ErrAddressRefused) {
		return nil, err
	}
	reached = reached || answered
	if err == nil {
		if !sameIdentifier(meta.Issuer, raw) {
			problems = append(problems, "the OpenID configuration names another issuer than this URL")
		} else if r, problem := resolvedFrom(&meta); r != nil {
			r.kind = DiscoveryOpenIDConnect
			return r, nil
		} else {
			problems = append(problems, "the OpenID configuration "+problem)
		}
	}

	if !reached {
		return nil, ErrUnreachable
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoMetadata, strings.Join(problems, "; "))
	}
	return nil, ErrNoMetadata
}

// authorizationServer reads an issuer's RFC 8414 metadata. It returns the
// provider, or nil and why there is none; the error is ErrUnreachable when
// the issuer never answered, or ErrAddressRefused.
func (d *discoverer) authorizationServer(ctx context.Context, issuer string) (*resolvedProvider, string, error) {
	asURL, err := wellKnownURL(issuer, wkAuthorizationServer)
	if err != nil {
		return nil, "is not a valid URL", nil
	}
	var meta asMetadata
	answered, err := d.getJSON(ctx, asURL, &meta)
	if errors.Is(err, ErrAddressRefused) {
		return nil, "", err
	}
	if !answered {
		return nil, "", ErrUnreachable
	}
	if err != nil {
		return nil, "publishes no RFC 8414 metadata", nil
	}
	if !sameIdentifier(meta.Issuer, issuer) {
		return nil, "names another issuer", nil
	}
	r, problem := resolvedFrom(&meta)
	return r, problem, nil
}

// resolvedFrom checks metadata's endpoints: the authorization and token
// endpoints are required and must be https; a registration endpoint that
// isn't https is left out.
func resolvedFrom(meta *asMetadata) (*resolvedProvider, string) {
	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		return nil, "has no authorization or token endpoint"
	}
	for _, endpoint := range []string{meta.AuthorizationEndpoint, meta.TokenEndpoint} {
		if u, err := parseURL(endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, "names an endpoint that isn't an https URL"
		}
	}
	registration := strings.TrimSpace(meta.RegistrationEndpoint)
	if u, err := parseURL(registration); registration != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
		registration = ""
	}
	return &resolvedProvider{
		endpoint:             oauth2.Endpoint{AuthURL: meta.AuthorizationEndpoint, TokenURL: meta.TokenEndpoint},
		registrationEndpoint: registration,
		scopesSupported:      capScopes(meta.ScopesSupported),
		authMethods:          meta.TokenEndpointAuthMethodsSupported,
		supportsS256:         slices.Contains(meta.CodeChallengeMethodsSupported, "S256"),
		issuer:               meta.Issuer,
		fetchedAt:            time.Now(),
	}, ""
}

// getJSON fetches a metadata document. answered reports whether the address
// answered at all, with any status. Only a 200 with a JSON body is decoded.
// maxScopesSupported and maxScopeLength cap what is kept of a provider's
// scopes_supported: it prefills a form, and is cached.
const (
	maxScopesSupported = 100
	maxScopeLength     = 128
)

// capScopes keeps at most maxScopesSupported valid scope tokens no longer
// than maxScopeLength.
func capScopes(scopes []string) []string {
	out := []string{}
	for _, scope := range scopes {
		if len(out) == maxScopesSupported {
			break
		}
		if len(scope) <= maxScopeLength && scopeTokenPattern.MatchString(scope) {
			out = append(out, scope)
		}
	}
	return out
}

func (d *discoverer) getJSON(ctx context.Context, rawURL string, out any) (answered bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrAddressRefused) {
			return false, ErrAddressRefused
		}
		return false, fmt.Errorf("%w: %s", ErrUnreachable, rawURL)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("%s answered %d", rawURL, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return true, fmt.Errorf("%s did not answer with JSON metadata", rawURL)
	}
	return true, nil
}
