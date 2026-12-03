package signing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
)

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private
}

func signWith(t *testing.T, manifest []byte, key ed25519.PrivateKey) []byte {
	t.Helper()
	sig, err := SignEd25519(manifest, key)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestEd25519RoundTrip(t *testing.T) {
	public, private := newKey(t)
	manifest := []byte(`{"id":"ai.example.chat"}`)
	sig := signWith(t, manifest, private)

	signer, err := Ed25519Verifier{}.Verify(context.Background(), manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if signer.Identity != KeyID(public) || signer.Type != TypeEd25519 {
		t.Fatalf("signer = %+v", signer)
	}

	if _, err := (Ed25519Verifier{}).Verify(context.Background(), []byte(`{"id":"ai.example.chaT"}`), sig); err == nil {
		t.Fatal("a changed manifest verified")
	}

	// Swapping in another key's public key must fail on key_id or signature.
	otherPublic, _ := newKey(t)
	var file map[string]string
	if err := json.Unmarshal(sig, &file); err != nil {
		t.Fatal(err)
	}
	file["public_key"] = base64.StdEncoding.EncodeToString(otherPublic)
	swapped, _ := json.Marshal(file)
	if _, err := (Ed25519Verifier{}).Verify(context.Background(), manifest, swapped); err == nil {
		t.Fatal("a swapped public key verified")
	}
	file["key_id"] = KeyID(otherPublic)
	swapped, _ = json.Marshal(file)
	if _, err := (Ed25519Verifier{}).Verify(context.Background(), manifest, swapped); err == nil {
		t.Fatal("a swapped key and key id verified")
	}
}

func TestGenerateAndLoadKey(t *testing.T) {
	base := filepath.Join(t.TempDir(), "keys", "publisher")
	id, err := GenerateKey(base)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(base + ".key")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode = %v", info.Mode().Perm())
	}
	key, err := LoadPrivateKey(base + ".key")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(base + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	public, err := ParsePublicKey(string(pub))
	if err != nil {
		t.Fatal(err)
	}
	if KeyID(public) != id || !public.Equal(key.Public()) {
		t.Fatal("public key doesn't match the private key")
	}
	if _, err := GenerateKey(base); err == nil {
		t.Fatal("GenerateKey overwrote an existing key")
	}
}

func storeWith(key ed25519.PublicKey, appIDs ...string) *TrustStore {
	return &TrustStore{Publishers: []Publisher{{
		Name:    "Example",
		AppIDs:  appIDs,
		Ed25519: []string{base64.StdEncoding.EncodeToString(key)},
	}}}
}

func TestEvaluate(t *testing.T) {
	ctx := context.Background()
	public, private := newKey(t)
	otherPublic, otherPrivate := newKey(t)
	manifest := []byte(`{"id":"ai.example.chat"}`)
	evaluator := &Evaluator{Store: storeWith(public, "ai.example.")}
	sigs := func(data []byte) map[string][]byte { return map[string][]byte{"signatures/ed25519-1.json": data} }

	t.Run("verified", func(t *testing.T) {
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, sigs(signWith(t, manifest, private)), nil)
		if result.Status != StatusVerified || result.Publisher != "Example" || result.Source != SourceTrustStore {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("outside prefix", func(t *testing.T) {
		other := []byte(`{"id":"com.other.chat"}`)
		result := evaluator.Evaluate(ctx, "com.other.chat", other, sigs(signWith(t, other, private)), nil)
		if result.Status != StatusUnverified {
			t.Fatalf("status = %s", result.Status)
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, sigs(signWith(t, manifest, otherPrivate)), nil)
		if result.Status != StatusUnverified || result.Signer.Identity != KeyID(otherPublic) {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("unsigned", func(t *testing.T) {
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, nil, nil)
		if result.Status != StatusUnsigned || result.PinChanged {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		result := evaluator.Evaluate(ctx, "ai.example.chat", []byte(`{"id":"ai.example.chat","x":1}`), sigs(signWith(t, manifest, private)), nil)
		if result.Status != StatusInvalid || result.Problem == "" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("unknown type ignored", func(t *testing.T) {
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, map[string][]byte{
			"signatures/ed25519-1.json": signWith(t, manifest, private),
			"signatures/future-1.json":  []byte(`{"type":"future","x":1}`),
		}, nil)
		if result.Status != StatusVerified {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("pin kept", func(t *testing.T) {
		pin := &Pin{Type: TypeEd25519, Identity: KeyID(otherPublic)}
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, sigs(signWith(t, manifest, otherPrivate)), pin)
		if result.Status != StatusUnverified || result.Source != SourcePin || result.PinChanged {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("pin changed", func(t *testing.T) {
		third, _ := newKey(t)
		pin := &Pin{Type: TypeEd25519, Identity: KeyID(third)}
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, sigs(signWith(t, manifest, otherPrivate)), pin)
		if !result.PinChanged {
			t.Fatalf("result = %+v", result)
		}
		if err := CheckPolicy("signed", result, false); err == nil {
			t.Fatal("signed mode allowed a changed signer")
		}
	})
	t.Run("pin moves to trusted signer", func(t *testing.T) {
		pin := &Pin{Type: TypeEd25519, Identity: KeyID(otherPublic)}
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, sigs(signWith(t, manifest, private)), pin)
		if result.Status != StatusVerified || result.PinChanged {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("signature dropped", func(t *testing.T) {
		pin := &Pin{Type: TypeEd25519, Identity: KeyID(public)}
		result := evaluator.Evaluate(ctx, "ai.example.chat", manifest, nil, pin)
		if result.Status != StatusUnsigned || !result.PinChanged {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestCheckPolicy(t *testing.T) {
	results := map[string]TrustResult{
		StatusVerified:   {Status: StatusVerified, Signer: &Signer{Type: TypeEd25519, Identity: "k"}},
		StatusUnverified: {Status: StatusUnverified, Signer: &Signer{Type: TypeEd25519, Identity: "k"}},
		StatusUnsigned:   {Status: StatusUnsigned},
		StatusInvalid:    {Status: StatusInvalid},
	}
	allowed := map[string][]string{
		"warn":    {StatusVerified, StatusUnverified, StatusUnsigned},
		"signed":  {StatusVerified, StatusUnverified},
		"trusted": {StatusVerified},
	}
	for mode, ok := range allowed {
		for status, result := range results {
			err := CheckPolicy(mode, result, false)
			want := false
			for _, s := range ok {
				want = want || s == status
			}
			if (err == nil) != want {
				t.Errorf("mode %s, status %s: err = %v", mode, status, err)
			}
		}
	}
	// A signature that couldn't be checked passes warn mode only.
	unchecked := TrustResult{Status: StatusUnverified, Problem: "sigstore-1.json: no trusted root"}
	if err := CheckPolicy("warn", unchecked, false); err != nil {
		t.Errorf("warn, unchecked: %v", err)
	}
	if err := CheckPolicy("signed", unchecked, false); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("signed, unchecked: %v", err)
	}
	if err := CheckPolicy("warn", results[StatusInvalid], false); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("invalid err = %v", err)
	}
	if err := CheckPolicy("warn", results[StatusUnverified], true); err == nil {
		t.Error("an unverified bundled app was allowed")
	}
}

func TestWildcardMatch(t *testing.T) {
	pattern := "https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/tags/*"
	cases := map[string]bool{
		"https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/tags/v0.1.0": true,
		"https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/heads/main":  false,
		"https://github.com/evil/rustic-apps/.github/workflows/release.yml@refs/tags/v1":               false,
	}
	for value, want := range cases {
		if got := wildcardMatch(pattern, value); got != want {
			t.Errorf("%s: got %v", value, got)
		}
	}
	if !wildcardMatch("a*b*c", "aXXbYYc") || wildcardMatch("a*b*c", "aXXcYYb") || !wildcardMatch("exact", "exact") || wildcardMatch("exact", "exactly") {
		t.Error("wildcard basics")
	}
}

func TestAppIDWithin(t *testing.T) {
	cases := []struct {
		id, prefix string
		want       bool
	}{
		{"ai.dragonscale.chat", "ai.dragonscale.", true},
		{"ai.dragonscale.chat", "ai.dragonscale", true},
		{"ai.dragonscale.chat", "ai.dragonscale.*", true},
		{"ai.dragonscaleevil.chat", "ai.dragonscale", false},
		{"ai.dragonscale.chat", "ai.dragonscale.chat", true},
		{"ai.dragonscale.chat2", "ai.dragonscale.chat", false},
		{"ai.dragonscale.chat", "", false},
	}
	for _, c := range cases {
		if got := appIDWithin(c.id, c.prefix); got != c.want {
			t.Errorf("%s in %q: got %v", c.id, c.prefix, got)
		}
	}
}

func TestLoadTrustStore(t *testing.T) {
	dir := t.TempDir()
	public, _ := newKey(t)
	path := filepath.Join(dir, "trusted-publishers.yaml")
	content := "publishers:\n  - name: Example\n    app_ids: [\"ai.example.\"]\n    ed25519: [\"" + base64.StdEncoding.EncodeToString(public) + "\"]\n    sigstore:\n      - issuer: https://token.actions.githubusercontent.com\n        subject: \"https://github.com/example/apps/*\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadTrustStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Publishers) != 1 || len(store.Publishers[0].Sigstore) != 1 {
		t.Fatalf("store = %+v", store)
	}
	if store, err := LoadTrustStore(filepath.Join(dir, "missing.yaml")); err != nil || len(store.Publishers) != 0 {
		t.Fatalf("missing store = %+v, %v", store, err)
	}
	if err := os.WriteFile(path, []byte("publishers:\n  - name: NoIDs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustStore(path); err == nil {
		t.Fatal("a publisher without app_ids loaded")
	}
	if err := os.WriteFile(path, []byte("publisher: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustStore(path); err == nil {
		t.Fatal("a misspelled key loaded")
	}
}

func TestTrustStorePathsMerge(t *testing.T) {
	dir := t.TempDir()
	keyA, _ := newKey(t)
	keyB, _ := newKey(t)
	write := func(name string, key ed25519.PublicKey, prefix string) string {
		path := filepath.Join(dir, name)
		content := "publishers:\n  - name: " + name + "\n    app_ids: [\"" + prefix + "\"]\n    ed25519: [\"" + base64.StdEncoding.EncodeToString(key) + "\"]\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a := write("a.yaml", keyA, "ai.a.")
	b := write("b.yaml", keyB, "ai.b.")
	t.Setenv(TrustedPublishersEnv, a+string(os.PathListSeparator)+b)
	paths := TrustStorePaths()
	if len(paths) != 3 || paths[0] != a || paths[1] != b || !strings.HasSuffix(paths[2], "trusted-publishers.yaml") {
		t.Fatalf("paths = %v", paths)
	}
	store, err := LoadTrustStores(append(paths, filepath.Join(dir, "missing.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Publishers) != 2 {
		t.Fatalf("publishers = %+v", store.Publishers)
	}
}

func TestPublisherDomain(t *testing.T) {
	cases := map[string][2]string{
		"ai.dragonscale.starter-chat": {"dragonscale.ai", "ai.dragonscale."},
		"com.example.tools.chat":      {"example.com", "com.example."},
		"uk.co.example.chat":          {"example.co.uk", "uk.co.example."},
	}
	for id, want := range cases {
		domain, prefix, err := PublisherDomain(id)
		if err != nil || domain != want[0] || prefix != want[1] {
			t.Errorf("%s: %s %s %v", id, domain, prefix, err)
		}
	}
	if _, _, err := PublisherDomain("example.chat"); err == nil {
		t.Error("two-label id had a domain")
	}
}

func TestDomainVerifier(t *testing.T) {
	public, private := newKey(t)
	otherPublic, _ := newKey(t)
	manifest := []byte(`{"id":"com.example.chat"}`)
	signer, err := Ed25519Verifier{}.Verify(context.Background(), manifest, signWith(t, manifest, private))
	if err != nil {
		t.Fatal(err)
	}

	var hits int
	doc := Publisher{
		AppIDs:  []string{"com.example.", "com."},
		Ed25519: []string{base64.StdEncoding.EncodeToString(public)},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/good/.well-known/rustic-publisher.json", func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/redirect/.well-known/rustic-publisher.json", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.invalid/doc.json", http.StatusFound)
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()

	newVerifier := func(path string) *DomainVerifier {
		d := NewDomainVerifier()
		d.Client.Transport = server.Client().Transport
		d.CacheDir = t.TempDir()
		d.URLFor = func(string) string { return server.URL + path + "/.well-known/rustic-publisher.json" }
		return d
	}

	d := newVerifier("/good")
	if got := d.Verify(context.Background(), "com.example.chat", signer); got != "example.com" {
		t.Fatalf("verify = %q", got)
	}
	// Cached: a second check doesn't fetch again.
	d.Verify(context.Background(), "com.example.chat", signer)
	if hits != 1 {
		t.Fatalf("fetched %d times", hits)
	}
	// The cache expires.
	d.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	d.Verify(context.Background(), "com.example.chat", signer)
	if hits != 2 {
		t.Fatalf("fetched %d times after expiry", hits)
	}

	// A domain can only grant its own prefix: a document claiming all of
	// "com." doesn't verify com.other.chat, even if served for other.com.
	if got := newVerifier("/good").Verify(context.Background(), "com.other.chat", signer); got != "" {
		t.Fatalf("cross-domain grant accepted: %q", got)
	}
	// A key the document doesn't list.
	otherSigner := &Signer{Type: TypeEd25519, Identity: KeyID(otherPublic)}
	if got := newVerifier("/good").Verify(context.Background(), "com.example.chat", otherSigner); got != "" {
		t.Fatalf("unlisted key accepted: %q", got)
	}
	// Redirects to other hosts are refused.
	if got := newVerifier("/redirect").Verify(context.Background(), "com.example.chat", signer); got != "" {
		t.Fatalf("redirect followed: %q", got)
	}
	// Plain HTTP is refused.
	plain := newVerifier("/good")
	plain.URLFor = func(string) string {
		return strings.Replace(server.URL, "https://", "http://", 1) + "/good/.well-known/rustic-publisher.json"
	}
	if got := plain.Verify(context.Background(), "com.example.chat", signer); got != "" {
		t.Fatalf("http accepted: %q", got)
	}

	evaluator := &Evaluator{Store: &TrustStore{}, Domain: newVerifier("/good")}
	result := evaluator.Evaluate(context.Background(), "com.example.chat", manifest, map[string][]byte{"signatures/ed25519-1.json": signWith(t, manifest, private)}, nil)
	if result.Status != StatusVerified || result.Source != SourceDomain || result.Publisher != "example.com" {
		t.Fatalf("result = %+v", result)
	}
}

func TestSigstoreVerifier(t *testing.T) {
	virtual, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	verifier := NewSigstoreVerifier(func(context.Context) (root.TrustedMaterial, error) { return virtual, nil })
	manifest := []byte(`{"id":"ai.dragonscale.chat"}`)
	issuer := "https://token.actions.githubusercontent.com"
	subject := "https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/tags/v0.1.0"
	entity, err := virtual.Sign(subject, issuer, manifest)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := verifier.VerifyEntity(context.Background(), manifest, entity)
	if err != nil {
		t.Fatal(err)
	}
	if signer.Issuer != issuer || signer.Subject != subject || signer.Identity != issuer+"|"+subject {
		t.Fatalf("signer = %+v", signer)
	}

	if _, err := verifier.VerifyEntity(context.Background(), []byte(`{"id":"ai.dragonscale.chaT"}`), entity); err == nil {
		t.Fatal("a changed manifest verified")
	}

	store := &TrustStore{Publishers: []Publisher{{
		Name:     "Dragonscale",
		AppIDs:   []string{"ai.dragonscale."},
		Sigstore: []SigstoreIdentity{{Issuer: issuer, Subject: "https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/tags/*"}},
	}}}
	evaluator := &Evaluator{Store: store}
	if name := evaluator.storePublisher("ai.dragonscale.chat", signer); name != "Dragonscale" {
		t.Fatalf("publisher = %q", name)
	}
	if name := evaluator.storePublisher("com.example.chat", signer); name != "" {
		t.Fatalf("publisher outside prefix = %q", name)
	}
	branch := *signer
	branch.Subject = "https://github.com/dragonscale-ai/rustic-apps/.github/workflows/release.yml@refs/heads/main"
	if name := evaluator.storePublisher("ai.dragonscale.chat", &branch); name != "" {
		t.Fatalf("branch build accepted: %q", name)
	}

	// An unreachable trusted root makes the signature unchecked, not invalid.
	offline := NewSigstoreVerifier(func(context.Context) (root.TrustedMaterial, error) { return nil, errors.New("offline") })
	if _, err := offline.VerifyEntity(context.Background(), manifest, entity); !errors.Is(err, ErrCannotCheck) {
		t.Fatalf("offline err = %v", err)
	}
}

func TestSigstoreBundleSignatureRejectsJunk(t *testing.T) {
	if _, err := SigstoreBundleSignature([]byte(`{"not":"a bundle"}`)); err == nil {
		t.Fatal("junk accepted as a bundle")
	}
	if _, err := (&SigstoreVerifier{material: func(context.Context) (root.TrustedMaterial, error) { return nil, nil }}).Verify(context.Background(), nil, []byte(`{"type":"sigstore"}`)); err == nil {
		t.Fatal("empty bundle accepted")
	}
}

func TestWildcardSegments(t *testing.T) {
	cases := []struct {
		pattern, value string
		want           bool
	}{
		{"https://github.com/o/r/.github/workflows/release.yml@refs/tags/*", "https://github.com/o/r/.github/workflows/release.yml@refs/tags/v1.2.0", true},
		{"https://github.com/o/r/.github/workflows/release.yml@refs/tags/*", "https://github.com/o/r/.github/workflows/release.yml@refs/tags/x/y", false},
		{"https://github.com/o/*", "https://github.com/o/other/.github/workflows/x.yml@refs/heads/main", false},
		{"https://github.com/o/**", "https://github.com/o/other/.github/workflows/x.yml@refs/heads/main", true},
		{"dev+*@example.com", "dev+a@example.com", true},
		{"a.b", "aXb", false},
	}
	for _, c := range cases {
		if got := wildcardMatch(c.pattern, c.value); got != c.want {
			t.Errorf("wildcardMatch(%q, %q) = %v", c.pattern, c.value, got)
		}
	}
}

func TestSigstoreIdentitySourceRepository(t *testing.T) {
	identity := SigstoreIdentity{
		Issuer: "https://token.actions.githubusercontent.com", Subject: "https://github.com/o/r/.github/workflows/release.yml@refs/tags/*",
		SourceRepository: "https://github.com/o/r", SourceRef: "refs/tags/v*",
	}
	signer := &Signer{Type: TypeSigstore, Issuer: identity.Issuer, Subject: "https://github.com/o/r/.github/workflows/release.yml@refs/tags/v1.0.0", SourceRepository: "https://github.com/o/r", SourceRef: "refs/tags/v1.0.0"}
	if !identity.matches(signer) {
		t.Fatal("the release identity didn't match")
	}
	// Another repository calling the same reusable workflow.
	caller := *signer
	caller.SourceRepository = "https://github.com/attacker/r"
	if identity.matches(&caller) {
		t.Fatal("a calling repository matched")
	}
	branch := *signer
	branch.SourceRef = "refs/heads/main"
	if identity.matches(&branch) {
		t.Fatal("a branch ref matched")
	}
}

func TestPublisherDomainRejectsNumbers(t *testing.T) {
	for _, id := range []string{"1.0.0.127.app", "x.1.app", "local.example.app"} {
		if domain, _, err := PublisherDomain(id); err == nil {
			t.Errorf("%s gave domain %s", id, domain)
		}
	}
	if domain, _, err := PublisherDomain("ai.dragonscale.chat"); err != nil || domain != "dragonscale.ai" {
		t.Errorf("dragonscale: %s %v", domain, err)
	}
}

func TestDomainVerifierDoesNotCacheCancelled(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		http.NotFound(w, r)
	}))
	defer server.Close()
	defer close(release)
	cache := t.TempDir()
	d := &DomainVerifier{Client: server.Client(), CacheDir: cache, TTL: time.Hour, FailureTTL: time.Hour,
		URLFor: func(string) string { return server.URL + "/.well-known/rustic-publisher.json" }}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if got := d.Verify(ctx, "com.example.chat", &Signer{Type: TypeEd25519, Identity: "k"}); got != "" {
		t.Fatalf("verified as %q", got)
	}
	entries, _ := os.ReadDir(cache)
	if len(entries) != 0 {
		t.Fatalf("a cancelled fetch was cached: %v", entries)
	}
}
