package command

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/dependencies"
)

func TestDepPackSignVerify(t *testing.T) {
	dir := t.TempDir()
	defer func() {
		depPackOutput, depPackPublisher, appSignKey, depSignOutput, depSignReplace = "", "", "", "", false
		appVerifyTrust, appVerifyNoDomain, depVerifyRequire = "", false, requireNone
	}()
	t.Setenv(signing.TrustedPublishersEnv, "")
	t.Setenv(signing.DomainVerifyEnv, "")
	source := filepath.Join(dir, "implementation.yaml")
	if err := os.WriteFile(source, []byte("id: com.example.search\nversion: 1.0.0\ndisplay_name: Search\nclass_name: search.Resolver\nprovided_type: test.Search\npackage: search-resolver==1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(cmd func() error) {
		t.Helper()
		if err := cmd(); err != nil {
			t.Fatal(err)
		}
	}

	depPackOutput, depPackPublisher = dir, "Example"
	run(func() error { return depPackCmd.RunE(depPackCmd, []string{source}) })
	packed := filepath.Join(dir, "com.example.search-1.0.0.rdep")

	if _, err := signing.GenerateKey(filepath.Join(dir, "example")); err != nil {
		t.Fatal(err)
	}
	appSignKey = filepath.Join(dir, "example.key")
	signCmd := depSignCmd
	signCmd.SetContext(context.Background())
	signCmd.SetOut(&bytes.Buffer{})
	run(func() error { return signCmd.RunE(signCmd, []string{packed}) })
	data, err := os.ReadFile(packed)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := dependencies.ReadDepPackage(data)
	if err != nil || len(pkg.SignatureNames()) != 1 || pkg.Manifest.Publisher != "Example" {
		t.Fatalf("signed package = %+v, %v", pkg, err)
	}

	public, err := os.ReadFile(filepath.Join(dir, "example.pub"))
	if err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(dir, "trusted-publishers.yaml")
	if err := os.WriteFile(trust, []byte("publishers:\n  - name: Example Inc\n    app_ids: [\"com.example.\"]\n    ed25519: [\""+strings.TrimSpace(string(public))+"\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	verifyCmd := depVerifyCmd
	verifyCmd.SetContext(context.Background())
	verifyCmd.SetOut(&out)
	appVerifyTrust, appVerifyNoDomain, depVerifyRequire = trust, true, requireSigned
	run(func() error { return verifyCmd.RunE(verifyCmd, []string{packed}) })
	if !strings.Contains(out.String(), "Provides: test.Search (search.Resolver)") || !strings.Contains(out.String(), "Example Inc") {
		t.Fatalf("verify output = %q", out.String())
	}

	// Without its signature the package fails --require signed.
	pkg.RemoveSignatures()
	unsigned, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packed, unsigned, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyCmd.RunE(verifyCmd, []string{packed}); err == nil {
		t.Fatal("an unsigned package passed --require signed")
	}
}

func TestDepIdentityMustNameSafeFiles(t *testing.T) {
	for _, tc := range []struct {
		id, version string
		ok          bool
	}{
		{"com.example.search", "1.0.0", true},
		{"com.example.search", "1.0.0-beta.1", true},
		{"com.example.search", "../../evil", false},
		{"com.example.search", "1.0.0/x", false},
		{"com.example.search", "latest", false},
		{"../evil", "1.0.0", false},
	} {
		pkg, err := dependencies.NewDepPackage([]byte("id: "+tc.id+"\nversion: "+tc.version+"\ndisplay_name: S\nclass_name: s.Resolver\nprovided_type: test.Search\n"), "")
		if err != nil {
			if tc.ok {
				t.Fatalf("%s %s: %v", tc.id, tc.version, err)
			}
			continue
		}
		if err := checkDepIdentity(pkg); (err == nil) != tc.ok {
			t.Errorf("%s %s: err = %v, want ok=%v", tc.id, tc.version, err, tc.ok)
		}
	}
	dir := t.TempDir()
	if target, err := depOutputPath(dir, "com.example.search-1.0.0.rdep"); err != nil || filepath.Dir(target) != dir {
		t.Fatalf("target = %s, %v", target, err)
	}
	if _, err := depOutputPath(dir, "../evil.rdep"); err == nil {
		t.Fatal("a file name escaping the output folder was accepted")
	}
}
