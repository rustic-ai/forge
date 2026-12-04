package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

type trustTestEnv struct {
	*appTestEnv
	trusted   ed25519.PrivateKey
	untrusted ed25519.PrivateKey
}

// newTrustTestEnv adds a trust store that trusts one key for com.example.
func newTrustTestEnv(t *testing.T) *trustTestEnv {
	t.Helper()
	env := newAppTestEnv(t, emptyHostRegistry)
	t.Setenv(signing.DomainVerifyEnv, "off")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, untrusted, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "trusted-publishers.yaml")
	content := "publishers:\n  - name: Example Inc\n    app_ids: [\"com.example.\"]\n    ed25519: [\"" + base64.StdEncoding.EncodeToString(public) + "\"]\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(signing.TrustedPublishersEnv, path)
	return &trustTestEnv{appTestEnv: env, trusted: private, untrusted: untrusted}
}

func signPackage(t *testing.T, pkg *app.Package, key ed25519.PrivateKey) *app.Package {
	t.Helper()
	manifest, err := pkg.ManifestJSON()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signing.SignEd25519(manifest, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pkg.AddSignature(signing.TypeEd25519, sig); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestAppInspectTrust(t *testing.T) {
	env := newTrustTestEnv(t)

	verified := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", signPackage(t, buildTestApp(t, testAppOptions{}), env.trusted), nil))
	if verified.Trust.Status != signing.StatusVerified || verified.Trust.Publisher != "Example Inc" || !verified.Installable {
		t.Fatalf("verified: %+v", verified.Trust)
	}
	if verified.TrustMode != registry.AppTrustWarn {
		t.Fatalf("trust mode = %q", verified.TrustMode)
	}

	unverified := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted), nil))
	if unverified.Trust.Status != signing.StatusUnverified || !unverified.Installable {
		t.Fatalf("unverified: %+v", unverified.Trust)
	}

	unsigned := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", buildTestApp(t, testAppOptions{}), nil))
	if unsigned.Trust.Status != signing.StatusUnsigned || !unsigned.Installable {
		t.Fatalf("unsigned: %+v", unsigned.Trust)
	}

	// A signature over another manifest is invalid and blocks install.
	other := signPackage(t, buildTestApp(t, testAppOptions{version: "9.9.9"}), env.trusted)
	tampered := buildTestApp(t, testAppOptions{})
	if _, err := tampered.AddSignature(signing.TypeEd25519, other.Signature(other.SignatureNames()[0])); err != nil {
		t.Fatal(err)
	}
	invalid := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", tampered, nil))
	if invalid.Trust.Status != signing.StatusInvalid || invalid.Installable {
		t.Fatalf("invalid: %+v", invalid)
	}
	if rr := env.upload(t, "/catalog/apps", tampered, installFields); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("install of a tampered package: %d %s", rr.Code, rr.Body.String())
	}

	// Bundled apps must be verified.
	bundled := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted), map[string]string{"source": "bundled"}))
	if bundled.Installable {
		t.Fatal("an unverified bundled app was installable")
	}
}

func TestAppTrustModes(t *testing.T) {
	env := newTrustTestEnv(t)
	inspect := func(pkg *app.Package) AppInspectResponse {
		return decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	}

	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustSigned)
	if inspect(buildTestApp(t, testAppOptions{})).Installable {
		t.Error("signed mode: unsigned installable")
	}
	if !inspect(signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted)).Installable {
		t.Error("signed mode: unverified not installable")
	}

	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustTrusted)
	resp := inspect(signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted))
	if resp.Installable || len(resp.Errors) == 0 || !strings.Contains(strings.Join(resp.Errors, " "), "trusted publisher") {
		t.Errorf("trusted mode: unverified: %+v", resp.Errors)
	}
	if !inspect(signPackage(t, buildTestApp(t, testAppOptions{}), env.trusted)).Installable {
		t.Error("trusted mode: verified not installable")
	}
}

func TestAppInstallPinsSigner(t *testing.T) {
	env := newTrustTestEnv(t)
	first := signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted)
	if rr := env.upload(t, "/catalog/apps", first, installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	list := decodeJSON[[]AppInstallResponse](t, env.do(http.MethodGet, "/catalog/apps"))
	if len(list) != 1 || list[0].Signer == nil || list[0].Signer.Type != signing.TypeEd25519 || list[0].Signer.TrustStatus != signing.StatusUnverified {
		t.Fatalf("list: %+v", list)
	}

	// The same unverified signer for the next version: fine, from the pin.
	same := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", signPackage(t, buildTestApp(t, testAppOptions{version: "1.1.0"}), env.untrusted), nil))
	if same.Trust.PinChanged || same.Trust.Source != signing.SourcePin {
		t.Fatalf("same signer: %+v", same.Trust)
	}

	// Another unverified signer: pin changed, a warning in warn mode, refused in signed mode.
	_, third, _ := ed25519.GenerateKey(rand.Reader)
	changed := signPackage(t, buildTestApp(t, testAppOptions{version: "1.2.0"}), third)
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", changed, nil))
	if !resp.Trust.PinChanged || !resp.Installable || !strings.Contains(strings.Join(resp.Warnings, " "), "signed by someone else") {
		t.Fatalf("changed signer in warn mode: %+v %v", resp.Trust, resp.Warnings)
	}
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustSigned)
	if resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", changed, nil)); resp.Installable {
		t.Fatal("changed signer installable in signed mode")
	}

	// A trusted signer may take over: key rotation.
	rotated := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", signPackage(t, buildTestApp(t, testAppOptions{version: "1.3.0"}), env.trusted), nil))
	if rotated.Trust.PinChanged || !rotated.Installable {
		t.Fatalf("rotation: %+v", rotated.Trust)
	}
}

func TestAttachAppLocks(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	manifest := app.Manifest{
		ID: "com.example.echo", Version: "1.0.0",
		Files: map[string]string{"locks/echo-agent.txt": "abc123"},
		Locks: &app.LockSet{Environments: map[string]string{
			testAppAgentClass: "locks/echo-agent.txt",
			"other.Missing":   "locks/missing.txt",
		}},
	}
	manifestJSON, err := manifestJSONB(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.db.CreateAppInstall(&store.AppInstall{AppID: manifest.ID, Version: manifest.Version, BlueprintID: "bp-1", Manifest: manifestJSON}); err != nil {
		t.Fatal(err)
	}
	spec := protocol.GuildSpec{Agents: []protocol.AgentSpec{
		{ClassName: testAppAgentClass}, {ClassName: "other.Missing"}, {ClassName: "other.Unlocked"},
	}}
	attachAppLocks(env.db, "bp-1", &spec)
	lock := spec.Agents[0].ForgeLock
	if lock == nil || lock.App != manifest.ID || lock.Version != "1.0.0" || lock.File != "locks/echo-agent.txt" || lock.SHA256 != "abc123" {
		t.Fatalf("lock = %+v", lock)
	}
	if spec.Agents[1].ForgeLock != nil || spec.Agents[2].ForgeLock != nil {
		t.Fatal("a lock was attached to an agent without a hashed lock file")
	}

	other := protocol.GuildSpec{Agents: []protocol.AgentSpec{{ClassName: testAppAgentClass}}}
	attachAppLocks(env.db, "bp-unknown", &other)
	if other.Agents[0].ForgeLock != nil {
		t.Fatal("a lock was attached for a blueprint that isn't an installed app")
	}
}
