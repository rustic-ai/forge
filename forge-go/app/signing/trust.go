package signing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

// Trust statuses.
const (
	// StatusVerified: a trust source accepts the signer for this app id.
	StatusVerified = "verified"
	// StatusUnverified: validly signed, but no trust source knows the signer
	// for this app id (or the signature couldn't be checked).
	StatusUnverified = "unverified"
	// StatusUnsigned: no signature Forge understands.
	StatusUnsigned = "unsigned"
	// StatusInvalid: a signature is wrong. This means tampering or a broken
	// build, and always blocks installation.
	StatusInvalid = "invalid"
)

// Trust sources.
const (
	SourceTrustStore = "trust_store"
	SourceDomain     = "domain"
	SourcePin        = "pin"
)

// TrustedPublishersEnv names the trust store file.
const TrustedPublishersEnv = "FORGE_TRUSTED_PUBLISHERS"

// DomainVerifyEnv set to "off" turns domain verification off.
const DomainVerifyEnv = "FORGE_APP_DOMAIN_VERIFY"

// Publisher is one trust store entry, or a domain's rustic-publisher.json.
type Publisher struct {
	Name string `yaml:"name" json:"name"`
	// AppIDs are app-id prefixes this publisher may sign, such as
	// "ai.dragonscale." (a trailing dot or ".*" means "and below"), or exact ids.
	AppIDs []string `yaml:"app_ids" json:"app_ids"`
	// Ed25519 holds base64 raw public keys.
	Ed25519 []string `yaml:"ed25519" json:"ed25519"`
	// Sigstore holds keyless identities.
	Sigstore []SigstoreIdentity `yaml:"sigstore" json:"sigstore"`
}

// SigstoreIdentity is an OIDC issuer and certificate subject. Subject may
// contain * wildcards, each matching any run of characters.
//
// Subject and SourceRef are patterns: * matches any run of characters except
// "/", ** matches anything. SourceRepository must match exactly when set; set
// it for CI identities, since the subject alone names only the workflow file.
type SigstoreIdentity struct {
	Issuer           string `yaml:"issuer" json:"issuer"`
	Subject          string `yaml:"subject" json:"subject"`
	SourceRepository string `yaml:"source_repository,omitempty" json:"source_repository,omitempty"`
	SourceRef        string `yaml:"source_ref,omitempty" json:"source_ref,omitempty"`
}

// matches reports whether a Sigstore signer has this identity.
func (identity SigstoreIdentity) matches(signer *Signer) bool {
	if identity.Issuer != signer.Issuer || !wildcardMatch(identity.Subject, signer.Subject) {
		return false
	}
	if identity.SourceRepository != "" && identity.SourceRepository != signer.SourceRepository {
		return false
	}
	if identity.SourceRef != "" && !wildcardMatch(identity.SourceRef, signer.SourceRef) {
		return false
	}
	return true
}

// TrustStore is trusted-publishers.yaml.
type TrustStore struct {
	Publishers []Publisher `yaml:"publishers" json:"publishers"`
}

// TrustStorePaths returns the trust store files to read: each path in
// FORGE_TRUSTED_PUBLISHERS (separated like PATH), then
// FORGE_HOME/trusted-publishers.yaml. Studio passes its bundled file in the
// variable, and people can still add their own publishers under FORGE_HOME.
func TrustStorePaths() []string {
	var paths []string
	seen := map[string]bool{}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path != "" && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	for _, path := range filepath.SplitList(os.Getenv(TrustedPublishersEnv)) {
		add(path)
	}
	add(forgepath.Resolve("trusted-publishers.yaml"))
	return paths
}

// LoadTrustStores reads and merges trust stores. Missing files are skipped.
func LoadTrustStores(paths []string) (*TrustStore, error) {
	merged := &TrustStore{}
	for _, path := range paths {
		store, err := LoadTrustStore(path)
		if err != nil {
			return nil, err
		}
		merged.Publishers = append(merged.Publishers, store.Publishers...)
	}
	return merged, nil
}

// LoadTrustStore reads a trust store. A missing file is an empty store.
func LoadTrustStore(path string) (*TrustStore, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &TrustStore{}, nil
	}
	if err != nil {
		return nil, err
	}
	var store TrustStore
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&store); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, publisher := range store.Publishers {
		if err := publisher.validate(); err != nil {
			return nil, fmt.Errorf("%s: publisher %d: %w", path, i+1, err)
		}
	}
	return &store, nil
}

func (p Publisher) validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("name is required")
	}
	if len(p.AppIDs) == 0 {
		return errors.New("app_ids is required: say which app ids this publisher may sign")
	}
	for _, key := range p.Ed25519 {
		if _, err := ParsePublicKey(key); err != nil {
			return fmt.Errorf("ed25519 key: %w", err)
		}
	}
	for _, identity := range p.Sigstore {
		if identity.Issuer == "" || identity.Subject == "" {
			return errors.New("sigstore entries need an issuer and a subject")
		}
	}
	return nil
}

// covers reports whether the publisher may sign appID.
func (p Publisher) covers(appID string) bool {
	for _, prefix := range p.AppIDs {
		if appIDWithin(appID, prefix) {
			return true
		}
	}
	return false
}

func appIDWithin(appID, prefix string) bool {
	prefix = strings.TrimSpace(prefix)
	if strings.HasSuffix(prefix, ".*") {
		prefix = strings.TrimSuffix(prefix, "*")
	}
	if prefix == "" {
		return false
	}
	if strings.HasSuffix(prefix, ".") {
		return strings.HasPrefix(appID, prefix)
	}
	return appID == prefix || strings.HasPrefix(appID, prefix+".")
}

// accepts reports whether the publisher lists signer.
func (p Publisher) accepts(signer *Signer) bool {
	switch signer.Type {
	case TypeEd25519:
		for _, key := range p.Ed25519 {
			if public, err := ParsePublicKey(key); err == nil && KeyID(public) == signer.Identity {
				return true
			}
		}
	case TypeSigstore:
		for _, identity := range p.Sigstore {
			if identity.matches(signer) {
				return true
			}
		}
	}
	return false
}

// wildcardMatch matches value against pattern, where * matches any run of
// characters other than "/", ** matches any run of characters, and
// everything else is literal. So ".../release.yml@refs/tags/*" accepts any
// tag but not refs/tags/x/y, and "https://github.com/org/*" doesn't reach
// into other paths.
func wildcardMatch(pattern, value string) bool {
	var expr strings.Builder
	expr.WriteString("^")
	for i := 0; i < len(pattern); {
		switch {
		case strings.HasPrefix(pattern[i:], "**"):
			expr.WriteString(".*")
			i += 2
		case pattern[i] == '*':
			expr.WriteString("[^/]*")
			i++
		default:
			next := strings.Index(pattern[i:], "*")
			if next < 0 {
				next = len(pattern) - i
			}
			expr.WriteString(regexp.QuoteMeta(pattern[i : i+next]))
			i += next
		}
	}
	expr.WriteString("$")
	matched, err := regexp.MatchString(expr.String(), value)
	return err == nil && matched
}

// Pin is the signer recorded when an app id was installed.
type Pin struct {
	Type     string `json:"type"`
	Identity string `json:"identity"`
}

// TrustResult says whether to trust a package and why.
type TrustResult struct {
	Status string `json:"status"`
	// Publisher comes from the trust source, never from the manifest.
	Publisher string  `json:"publisher,omitempty"`
	Source    string  `json:"source,omitempty"`
	Signer    *Signer `json:"signer,omitempty"`
	// PinChanged is set when this app id was installed signed by someone
	// else (or signed, and this package isn't), and no trust source
	// accepts the new signer.
	PinChanged bool `json:"pin_changed"`
	// Problem explains an invalid or unchecked signature.
	Problem    string    `json:"problem,omitempty"`
	Signatures []Checked `json:"signatures,omitempty"`
}

// Evaluator decides trust for packages.
type Evaluator struct {
	Store  *TrustStore
	Domain *DomainVerifier
}

// NewEvaluator loads the configured trust store and domain verification.
func NewEvaluator() (*Evaluator, error) {
	store, err := LoadTrustStores(TrustStorePaths())
	if err != nil {
		return nil, err
	}
	evaluator := &Evaluator{Store: store}
	if !strings.EqualFold(strings.TrimSpace(os.Getenv(DomainVerifyEnv)), "off") {
		evaluator.Domain = NewDomainVerifier()
	}
	return evaluator, nil
}

// Evaluate verifies a package's signatures over its manifest and decides
// trust for appID. pin is the signer of the installed version, if any.
func (e *Evaluator) Evaluate(ctx context.Context, appID string, manifest []byte, signatures map[string][]byte, pin *Pin) TrustResult {
	checked := VerifyAll(ctx, manifest, signatures)
	result := TrustResult{Signatures: checked}

	var valid []*Signer
	var unchecked []string
	for _, c := range checked {
		switch {
		case c.Signer != nil:
			valid = append(valid, c.Signer)
		case c.Unknown:
			// Signature types this Forge doesn't know are ignored, so new
			// types can be added without breaking older Forges.
		case c.Unchecked:
			unchecked = append(unchecked, c.File+": "+c.Error)
		default:
			result.Status = StatusInvalid
			result.Problem = c.File + ": " + c.Error
			return result
		}
	}

	if len(valid) == 0 {
		if len(unchecked) > 0 {
			result.Status = StatusUnverified
			result.Problem = strings.Join(unchecked, "; ")
		} else {
			result.Status = StatusUnsigned
		}
		result.PinChanged = pin != nil && pin.Identity != ""
		return result
	}

	for _, signer := range valid {
		if publisher := e.storePublisher(appID, signer); publisher != "" {
			result.Status, result.Publisher, result.Source, result.Signer = StatusVerified, publisher, SourceTrustStore, signer
			return result
		}
	}
	if e.Domain != nil {
		for _, signer := range valid {
			if domain := e.Domain.Verify(ctx, appID, signer); domain != "" {
				result.Status, result.Publisher, result.Source, result.Signer = StatusVerified, domain, SourceDomain, signer
				return result
			}
		}
	}

	result.Status = StatusUnverified
	result.Signer = valid[0]
	if pin != nil && pin.Identity != "" {
		result.PinChanged = true
		for _, signer := range valid {
			if signer.Type == pin.Type && signer.Identity == pin.Identity {
				result.Signer, result.Source, result.PinChanged = signer, SourcePin, false
				break
			}
		}
	}
	if len(unchecked) > 0 {
		result.Problem = strings.Join(unchecked, "; ")
	}
	return result
}

func (e *Evaluator) storePublisher(appID string, signer *Signer) string {
	if e.Store == nil {
		return ""
	}
	for _, publisher := range e.Store.Publishers {
		if publisher.covers(appID) && publisher.accepts(signer) {
			return publisher.Name
		}
	}
	return ""
}

// PinFor returns the pin to record for a result, or nil when unsigned.
func (r TrustResult) PinFor() *Pin {
	if r.Signer == nil {
		return nil
	}
	return &Pin{Type: r.Signer.Type, Identity: r.Signer.Identity}
}

// Policy errors.
var (
	ErrInvalidSignature = errors.New("the package's signature is invalid")
	ErrNotAllowed       = errors.New("the app trust policy doesn't allow this package")
)

// CheckPolicy decides whether a package may be installed under mode (warn,
// signed or trusted). An invalid signature always blocks, and bundled apps
// must always be verified.
func CheckPolicy(mode string, result TrustResult, bundled bool) error {
	if result.Status == StatusInvalid {
		return fmt.Errorf("%w: %s", ErrInvalidSignature, result.Problem)
	}
	if bundled && result.Status != StatusVerified {
		return fmt.Errorf("%w: bundled apps must be signed by a trusted publisher (this one is %s)", ErrNotAllowed, result.Status)
	}
	switch mode {
	case "signed":
		if result.Status == StatusUnsigned {
			return fmt.Errorf("%w: app trust mode %q needs a signed package", ErrNotAllowed, mode)
		}
		// A signature that couldn't be checked (Sigstore's roots out of
		// reach) proves nothing: anyone can copy a real bundle into a package.
		if result.Signer == nil {
			return fmt.Errorf("%w: app trust mode %q needs a signature that can be checked (%s)", ErrNotAllowed, mode, result.Problem)
		}
		if result.PinChanged {
			return fmt.Errorf("%w: this version is signed by someone else than the installed one", ErrNotAllowed)
		}
	case "trusted":
		if result.Status != StatusVerified {
			return fmt.Errorf("%w: app trust mode %q needs a package signed by a trusted publisher (this one is %s)", ErrNotAllowed, mode, result.Status)
		}
	}
	return nil
}

// DomainVerifier checks a publisher's /.well-known/rustic-publisher.json.
type DomainVerifier struct {
	Client   *http.Client
	CacheDir string
	TTL      time.Duration
	// FailureTTL is how long a failed fetch is remembered.
	FailureTTL time.Duration
	// URLFor returns the document URL for a domain.
	URLFor func(domain string) string
	now    func() time.Time
}

// NewDomainVerifier returns a verifier with a 5 second timeout, refusing
// redirects to other hosts, caching results in FORGE_HOME/trust-cache.
func NewDomainVerifier() *DomainVerifier {
	return &DomainVerifier{
		Client: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
					return errors.New("redirect to another host refused")
				}
				return nil
			},
		},
		CacheDir:   forgepath.Resolve("trust-cache"),
		TTL:        24 * time.Hour,
		FailureTTL: time.Hour,
		URLFor: func(domain string) string {
			return "https://" + domain + "/.well-known/rustic-publisher.json"
		},
	}
}

// PublisherDomain returns the domain that may vouch for appID and the
// app-id prefix it may grant: ai.dragonscale.chat → dragonscale.ai,
// "ai.dragonscale.".
func PublisherDomain(appID string) (string, string, error) {
	labels := strings.Split(appID, ".")
	if len(labels) < 3 {
		return "", "", fmt.Errorf("app id %q has no publisher domain", appID)
	}
	labels = labels[:len(labels)-1]
	reversed := make([]string, len(labels))
	for i, label := range labels {
		reversed[len(labels)-1-i] = label
	}
	name := strings.Join(reversed, ".")
	// Only names under a known top-level domain: an id like "1.0.0.127.x"
	// would otherwise send Forge to an IP address.
	tld := reversed[len(reversed)-1]
	if strings.Trim(tld, "0123456789") == "" {
		return "", "", fmt.Errorf("app id %q has no publisher domain (numeric top-level label)", appID)
	}
	if suffix, icann := publicsuffix.PublicSuffix(name); !icann && !strings.Contains(suffix, ".") {
		return "", "", fmt.Errorf("app id %q has no publisher domain (%s isn't a known top-level domain)", appID, suffix)
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(name)
	if err != nil {
		return "", "", err
	}
	parts := strings.Split(domain, ".")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return domain, strings.Join(parts, ".") + ".", nil
}

type domainCacheEntry struct {
	FetchedAt time.Time  `json:"fetched_at"`
	Publisher *Publisher `json:"publisher,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// Verify returns the publisher domain if its well-known document lists
// signer for appID, or "".
func (d *DomainVerifier) Verify(ctx context.Context, appID string, signer *Signer) string {
	domain, prefix, err := PublisherDomain(appID)
	if err != nil {
		return ""
	}
	publisher := d.document(ctx, domain)
	if publisher == nil {
		return ""
	}
	// A domain may only grant its own app ids.
	var own []string
	for _, id := range publisher.AppIDs {
		trimmed := strings.TrimSuffix(strings.TrimSpace(id), "*")
		if strings.HasPrefix(trimmed, prefix) || trimmed+"." == prefix {
			own = append(own, id)
		}
	}
	publisher.AppIDs = own
	if publisher.covers(appID) && publisher.accepts(signer) {
		return domain
	}
	return ""
}

func (d *DomainVerifier) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *DomainVerifier) document(ctx context.Context, domain string) *Publisher {
	cachePath := ""
	if d.CacheDir != "" {
		sum := sha256.Sum256([]byte(domain))
		cachePath = filepath.Join(d.CacheDir, hex.EncodeToString(sum[:8])+".json")
		if data, err := os.ReadFile(cachePath); err == nil {
			var entry domainCacheEntry
			if json.Unmarshal(data, &entry) == nil {
				ttl := d.TTL
				if entry.Error != "" {
					ttl = d.FailureTTL
				}
				if d.clock().Sub(entry.FetchedAt) < ttl {
					return entry.Publisher
				}
			}
		}
	}
	publisher, err := d.fetch(ctx, domain)
	entry := domainCacheEntry{FetchedAt: d.clock(), Publisher: publisher}
	if err != nil {
		entry.Error = err.Error()
		entry.Publisher = nil
	}
	// A request that was cancelled (the caller went away) says nothing about
	// the domain, so it isn't remembered.
	if cachePath != "" && ctx.Err() == nil {
		if data, err := json.Marshal(entry); err == nil {
			if os.MkdirAll(d.CacheDir, 0o755) == nil {
				_ = os.WriteFile(cachePath, data, 0o644)
			}
		}
	}
	return entry.Publisher
}

func (d *DomainVerifier) fetch(ctx context.Context, domain string) (*Publisher, error) {
	target := d.URLFor(domain)
	if !strings.HasPrefix(target, "https://") {
		return nil, errors.New("publisher documents are fetched over HTTPS only")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", target, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var publisher Publisher
	if err := json.Unmarshal(data, &publisher); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	if publisher.Name == "" {
		publisher.Name = domain
	}
	return &publisher, nil
}
