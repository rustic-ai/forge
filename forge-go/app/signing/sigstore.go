package signing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

// TypeSigstore is the signature type of Sigstore keyless signatures.
const TypeSigstore = "sigstore"

// SigstoreTrustedRootEnv names a trusted_root.json to use instead of
// fetching Sigstore's public-good root over TUF (for offline or private
// Sigstore deployments).
const SigstoreTrustedRootEnv = "FORGE_SIGSTORE_TRUSTED_ROOT"

// sigstoreSignature is signatures/sigstore-N.json.
type sigstoreSignature struct {
	Type   string          `json:"type"`
	Bundle json.RawMessage `json:"bundle"`
}

// TrustedMaterialFunc returns the Sigstore roots to verify against.
type TrustedMaterialFunc func(ctx context.Context) (root.TrustedMaterial, error)

// SigstoreVerifier checks Sigstore bundles: the certificate chains to
// Fulcio, the signature is in a transparency log, and it covers the manifest.
// Which identities to trust is decided by Evaluate, using the certificate's
// issuer and subject that Verify returns.
type SigstoreVerifier struct {
	material TrustedMaterialFunc
}

// NewSigstoreVerifier returns a verifier using material, or Sigstore's
// public-good roots when material is nil.
func NewSigstoreVerifier(material TrustedMaterialFunc) *SigstoreVerifier {
	if material == nil {
		material = PublicGoodTrustedMaterial
	}
	return &SigstoreVerifier{material: material}
}

// Type implements Verifier.
func (*SigstoreVerifier) Type() string { return TypeSigstore }

// Verify implements Verifier.
func (v *SigstoreVerifier) Verify(ctx context.Context, manifest, signature []byte) (*Signer, error) {
	var sig sigstoreSignature
	if err := json.Unmarshal(signature, &sig); err != nil {
		return nil, fmt.Errorf("sigstore signature: %w", err)
	}
	if len(sig.Bundle) == 0 {
		return nil, errors.New("sigstore signature has no bundle")
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(sig.Bundle); err != nil {
		return nil, fmt.Errorf("sigstore bundle: %w", err)
	}
	return v.VerifyEntity(ctx, manifest, &b)
}

// VerifyEntity checks a parsed Sigstore entity over manifest.
func (v *SigstoreVerifier) VerifyEntity(ctx context.Context, manifest []byte, entity verify.SignedEntity) (*Signer, error) {
	material, err := v.material(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: sigstore trusted root: %v", ErrCannotCheck, err)
	}
	verifier, err := verify.NewVerifier(material, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCannotCheck, err)
	}
	// Identity is matched by Evaluate against the trust sources, so the
	// policy here only proves who signed and that it covers the manifest.
	result, err := verifier.Verify(entity, verify.NewPolicy(verify.WithArtifact(bytes.NewReader(manifest)), verify.WithoutIdentitiesUnsafe()))
	if err != nil {
		return nil, fmt.Errorf("sigstore signature: %w", err)
	}
	if result.Signature == nil || result.Signature.Certificate == nil {
		return nil, errors.New("sigstore signature has no signing certificate (key-based bundles aren't supported)")
	}
	cert := result.Signature.Certificate
	issuer, subject := cert.Issuer, cert.SubjectAlternativeName
	if issuer == "" || subject == "" {
		return nil, errors.New("sigstore certificate has no issuer or subject")
	}
	identity := issuer + "|" + subject
	repository := cert.SourceRepositoryURI
	if repository != "" {
		identity += "|" + repository
	}
	return &Signer{
		Type:             TypeSigstore,
		Identity:         identity,
		Display:          subject,
		Issuer:           issuer,
		Subject:          subject,
		SourceRepository: repository,
		SourceRef:        cert.SourceRepositoryRef,
	}, nil
}

var (
	publicGoodMu   sync.Mutex
	publicGood     root.TrustedMaterial
	publicGoodTime time.Time
)

// PublicGoodTrustedMaterial returns Sigstore's public-good trusted root,
// fetched over TUF and cached in FORGE_HOME/sigstore, or the file named by
// FORGE_SIGSTORE_TRUSTED_ROOT. The in-memory copy is refreshed daily.
func PublicGoodTrustedMaterial(context.Context) (root.TrustedMaterial, error) {
	if path := os.Getenv(SigstoreTrustedRootEnv); path != "" {
		return root.NewTrustedRootFromPath(path)
	}
	publicGoodMu.Lock()
	defer publicGoodMu.Unlock()
	if publicGood != nil && time.Since(publicGoodTime) < 24*time.Hour {
		return publicGood, nil
	}
	trusted, err := fetchTrustedRoot(false)
	if err != nil {
		// Offline: keep checking signatures with the roots already in hand,
		// in memory or in the TUF cache on disk, while their metadata is
		// still valid.
		if publicGood != nil {
			return publicGood, nil
		}
		cached, cacheErr := fetchTrustedRoot(true)
		if cacheErr != nil {
			return nil, err
		}
		trusted = cached
	}
	publicGood, publicGoodTime = trusted, time.Now()
	return trusted, nil
}

func fetchTrustedRoot(cacheOnly bool) (root.TrustedMaterial, error) {
	client, err := newTUFClient(cacheOnly)
	if err != nil {
		return nil, err
	}
	return root.GetTrustedRoot(client)
}

func tufClient() (*tuf.Client, error) {
	return newTUFClient(false)
}

// newTUFClient returns a TUF client for Sigstore's public-good instance,
// cached in FORGE_HOME/sigstore/tuf. cacheOnly uses the cached metadata
// without contacting the network.
func newTUFClient(cacheOnly bool) (*tuf.Client, error) {
	cache := forgepath.Resolve("sigstore")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return nil, err
	}
	opts := tuf.DefaultOptions().WithCachePath(filepath.Join(cache, "tuf"))
	if cacheOnly {
		opts = opts.WithForceCache()
	}
	return tuf.New(opts)
}

// SigstoreBundleSignature wraps a Sigstore bundle (as written by
// `cosign sign-blob --bundle` or SignSigstore) as a package signature file.
func SigstoreBundleSignature(bundleJSON []byte) ([]byte, error) {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return nil, fmt.Errorf("not a sigstore bundle: %w", err)
	}
	data, err := json.MarshalIndent(sigstoreSignature{Type: TypeSigstore, Bundle: json.RawMessage(bundleJSON)}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// SignSigstore signs manifest keylessly with Sigstore's public-good
// instance: Fulcio issues a short-lived certificate for the OIDC identity
// in idToken, and the signature is recorded in Rekor. It returns the
// signature file.
func SignSigstore(ctx context.Context, manifest []byte, idToken string) ([]byte, error) {
	if idToken == "" {
		return nil, errors.New("an OIDC identity token is needed to sign with Sigstore")
	}
	client, err := tufClient()
	if err != nil {
		return nil, err
	}
	config, err := root.GetSigningConfig(client)
	if err != nil {
		return nil, fmt.Errorf("sigstore signing config: %w", err)
	}
	trusted, err := root.GetTrustedRoot(client)
	if err != nil {
		return nil, fmt.Errorf("sigstore trusted root: %w", err)
	}
	now := time.Now()
	fulcioService, err := root.SelectService(config.FulcioCertificateAuthorityURLs(), sign.FulcioAPIVersions, now)
	if err != nil {
		return nil, fmt.Errorf("choose a Fulcio instance: %w", err)
	}
	opts := sign.BundleOptions{
		Context:                    ctx,
		TrustedRoot:                trusted,
		CertificateProvider:        sign.NewFulcio(&sign.FulcioOptions{BaseURL: fulcioService.URL, Timeout: 30 * time.Second, Retries: 1}),
		CertificateProviderOptions: &sign.CertificateProviderOptions{IDToken: idToken},
	}
	rekorServices, err := root.SelectServices(config.RekorLogURLs(), config.RekorLogURLsConfig(), sign.RekorAPIVersions, now)
	if err != nil {
		return nil, fmt.Errorf("choose a Rekor instance: %w", err)
	}
	for _, service := range rekorServices {
		opts.TransparencyLogs = append(opts.TransparencyLogs, sign.NewRekor(&sign.RekorOptions{BaseURL: service.URL, Timeout: 90 * time.Second, Retries: 1, Version: service.MajorAPIVersion}))
	}
	tsaServices, err := root.SelectServices(config.TimestampAuthorityURLs(), config.TimestampAuthorityURLsConfig(), sign.TimestampAuthorityAPIVersions, now)
	if err == nil {
		for _, service := range tsaServices {
			opts.TimestampAuthorities = append(opts.TimestampAuthorities, sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{URL: service.URL, Timeout: 30 * time.Second, Retries: 1}))
		}
	}
	keypair, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		return nil, err
	}
	signed, err := sign.Bundle(&sign.PlainData{Data: manifest}, keypair, opts)
	if err != nil {
		return nil, fmt.Errorf("sigstore signing: %w", err)
	}
	bundleJSON, err := protojson.Marshal(signed)
	if err != nil {
		return nil, err
	}
	return SigstoreBundleSignature(bundleJSON)
}

// ErrNoAmbientToken means the environment offers no identity token.
var ErrNoAmbientToken = errors.New("no identity token: pass --identity-token, set SIGSTORE_ID_TOKEN, run in GitHub Actions with id-token: write, or sign in with --login")

// AmbientIDToken returns an OIDC token from the environment: SIGSTORE_ID_TOKEN,
// or GitHub Actions' token service when the job has id-token: write. It
// returns ErrNoAmbientToken when there is neither.
func AmbientIDToken(ctx context.Context) (string, error) {
	if token := os.Getenv("SIGSTORE_ID_TOKEN"); token != "" {
		return token, nil
	}
	requestURL, requestToken := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if requestURL == "" || requestToken == "" {
		return "", ErrNoAmbientToken
	}
	parsed, err := url.Parse(requestURL)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	query.Set("audience", "sigstore")
	parsed.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+requestToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GitHub Actions token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub Actions token request: %s", resp.Status)
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Value == "" {
		return "", errors.New("GitHub Actions token response has no token")
	}
	return out.Value, nil
}
