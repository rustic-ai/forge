package oauth

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// StoredProvider is an OAuth provider an organization's admin added by its
// URL (oauth-providers.md §3, "What is stored"). Discovered endpoints are not
// stored: they are read again when a connection starts.
type StoredProvider struct {
	OrgID string
	ID    string
	Name  string
	// URL is what discovery starts from: a protected resource, an
	// authorization server or an OpenID Connect issuer.
	URL    string
	Scopes []string
	// AuthURL and TokenURL are set only when the URL publishes no discovery
	// metadata.
	AuthURL  string
	TokenURL string
	// UsePKCE is the form's switch when there is no discovery metadata, and
	// whether the metadata lists S256 when there is.
	UsePKCE bool
	// ClientID is set when the provider doesn't register clients itself
	// (DCR). With PKCE off, the secret is asked for at each Connect.
	ClientID string
	// Revision goes up with every edit but a name-only one, and when a
	// removed id is added again. Each token records the revision it was
	// issued under; one from another revision reads as not connected.
	Revision  int64
	CreatedBy string
	CreatedAt time.Time
}

// ProviderStore reads an organization's stored providers. Forge's database
// implements it (store.OAuthProviderStore through the API server).
type ProviderStore interface {
	// GetOAuthProvider returns the organization's provider, or
	// ErrProviderNotFound.
	GetOAuthProvider(orgID, id string) (*StoredProvider, error)
	// ListOAuthProviders lists the organization's providers, by id.
	ListOAuthProviders(orgID string) ([]StoredProvider, error)
}

// ErrProviderNotFound is a provider no host file or organization defines.
// ErrNoClientRegistration is a stored provider with no Client ID whose
// metadata no longer names a registration endpoint.
var ErrNoClientRegistration = errors.New("oauth: the provider no longer registers clients itself; an admin must add its Client ID")

var ErrProviderNotFound = errors.New("oauth: provider not found")

// ErrUnknownProvider is a requirement naming a provider that doesn't exist.
var ErrUnknownProvider = errors.New("unknown OAuth provider")

// providerIDPattern is what a stored provider's id matches.
var providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidProviderID reports whether id may name a stored provider.
func ValidProviderID(id string) bool {
	return providerIDPattern.MatchString(id)
}

// scopeTokenPattern is an RFC 6749 §3.3 scope-token.
var scopeTokenPattern = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

func parseURL(raw string) (*url.URL, error) {
	return url.Parse(strings.TrimSpace(raw))
}

// Normalize trims what an admin typed and drops repeated scopes.
func (p *StoredProvider) Normalize() {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.URL = strings.TrimSpace(p.URL)
	p.AuthURL = strings.TrimSpace(p.AuthURL)
	p.TokenURL = strings.TrimSpace(p.TokenURL)
	p.ClientID = strings.TrimSpace(p.ClientID)
	scopes := make([]string, 0, len(p.Scopes))
	for _, scope := range p.Scopes {
		for _, s := range strings.Fields(scope) {
			if !slices.Contains(scopes, s) {
				scopes = append(scopes, s)
			}
		}
	}
	p.Scopes = scopes
}

// CheckProviderURL checks a provider URL an admin typed: an absolute https
// URL with no user info, query or fragment, and, unless allowPrivate, not a
// loopback, private or link-local IP address. A host name is checked on the
// address it resolves to when it is fetched.
func CheckProviderURL(raw string, allowPrivate bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("url is required")
	}
	if err := checkProviderAddress("url", raw, allowPrivate); err != nil {
		return err
	}
	if u, _ := parseURL(raw); u != nil && (u.RawQuery != "" || u.ForceQuery) {
		return errors.New("url must not contain a query")
	}
	return nil
}

// Discovered reports whether the provider's endpoints come from its URL's
// metadata rather than from what the admin typed.
func (p *StoredProvider) Discovered() bool {
	return p.AuthURL == "" && p.TokenURL == ""
}

// Validate checks a normalized stored provider, apart from what needs its
// metadata or the host file (oauth-providers.md §3, "Rules"). Nothing is
// interpolated: a ${...} stays as typed.
func (p *StoredProvider) Validate(allowPrivate bool) error {
	if !ValidProviderID(p.ID) {
		return fmt.Errorf("id %q must be lowercase letters, numbers and hyphens, starting with a letter or number, at most 63 characters", p.ID)
	}
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("name is required")
	}
	if len(p.Name) > 200 {
		return errors.New("name is longer than 200 characters")
	}
	if err := CheckProviderURL(p.URL, allowPrivate); err != nil {
		return err
	}
	if (p.AuthURL == "") != (p.TokenURL == "") {
		return errors.New("authUrl and tokenUrl are set together")
	}
	if !p.Discovered() {
		if err := checkProviderAddress("authUrl", p.AuthURL, allowPrivate); err != nil {
			return err
		}
		if err := checkProviderAddress("tokenUrl", p.TokenURL, allowPrivate); err != nil {
			return err
		}
		if p.ClientID == "" {
			return errors.New("clientId is required for a provider whose URL publishes no metadata")
		}
	}
	if len(p.ClientID) > 512 {
		return errors.New("clientId is longer than 512 characters")
	}
	for _, scope := range p.Scopes {
		if !scopeTokenPattern.MatchString(scope) {
			return fmt.Errorf("scope %q is not a valid OAuth scope", scope)
		}
	}
	return p.config().Validate(p.ID)
}

// config is the provider as the manager runs it.
func (p *StoredProvider) config() ProviderConfig {
	pkce := p.UsePKCE
	return ProviderConfig{
		DisplayName: p.Name,
		AuthURL:     p.AuthURL,
		TokenURL:    p.TokenURL,
		Scopes:      append([]string{}, p.Scopes...),
		UsePKCE:     &pkce,
		ClientID:    p.ClientID,
		stored:      true,
	}
}

// SameDefinition reports whether an edit keeps everything a connection was
// approved under: only the name may differ, which keeps the revision.
func (p *StoredProvider) SameDefinition(other *StoredProvider) bool {
	return p.URL == other.URL && p.AuthURL == other.AuthURL && p.TokenURL == other.TokenURL &&
		p.UsePKCE == other.UsePKCE && p.ClientID == other.ClientID && sameScopes(p.Scopes, other.Scopes)
}

func sameScopes(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
