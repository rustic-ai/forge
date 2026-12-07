package command

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
)

func testCommand(stdin string) (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	return cmd, &out
}

func TestAppInstallSendsUserAndOrg(t *testing.T) {
	got := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, key := range []string{"source", "user_id", "organization_id"} {
			got[key] = r.FormValue(key)
		}
		_, _ = w.Write([]byte(`{"app_id":"com.example.demo","version":"1.0.0","blueprint_id":"bp"}`))
	}))
	defer server.Close()
	pkg := filepath.Join(t.TempDir(), "demo.rustic")
	if err := os.WriteFile(pkg, []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { appInstallServer, appInstallUser, appInstallOrg, appInstallJSONOut = "", "", "", false }()
	appInstallServer, appInstallUser, appInstallOrg = server.URL, "alice", "acme"

	cmd, out := testCommand("")
	if err := appInstallCmd.RunE(cmd, []string{pkg}); err != nil {
		t.Fatal(err)
	}
	if got["source"] != "cli" || got["user_id"] != "alice" || got["organization_id"] != "acme" {
		t.Fatalf("form = %v", got)
	}
	if !strings.Contains(out.String(), "Installed com.example.demo 1.0.0") {
		t.Fatalf("out = %q", out)
	}

	// Without the flags the fields aren't sent; --json prints only JSON.
	appInstallUser, appInstallOrg, appInstallJSONOut = "", "", true
	cmd, out = testCommand("")
	if err := appInstallCmd.RunE(cmd, []string{pkg}); err != nil {
		t.Fatal(err)
	}
	if got["user_id"] != "" || got["organization_id"] != "" {
		t.Fatalf("form = %v", got)
	}
	if text := strings.TrimSpace(out.String()); !strings.HasPrefix(text, "{") || strings.Contains(text, "Installed") {
		t.Fatalf("--json out = %q", text)
	}
}

func TestWriteFileAtomicKeepsModeAndFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "pkg.rustic")
	if err := writeFileAtomic(target, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o644 {
		t.Fatalf("new file mode = %v", info.Mode())
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(target, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode after rewrite = %v", info.Mode())
	}

	link := filepath.Join(dir, "link.rustic")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(link, []byte("three")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Lstat(link); info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced by a file")
	}
	if data, _ := os.ReadFile(target); string(data) != "three" {
		t.Fatalf("target = %q", data)
	}

	dangling := filepath.Join(dir, "dangling.rustic")
	if err := os.Symlink(filepath.Join(dir, "missing", "x.rustic"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(dangling, []byte("x")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("dangling symlink: err = %v", err)
	}
	if err := writeFileAtomic(dir, []byte("x")); err == nil {
		t.Fatal("wrote over a directory")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temporary file left: %s", entry.Name())
		}
	}
}

func TestAppSBOMJSONWithCheckFails(t *testing.T) {
	defer func() { appSBOMJSON, appSBOMOSV = false, false }()
	appSBOMJSON, appSBOMOSV = true, true
	cmd, _ := testCommand("")
	err := appSBOMCmd.RunE(cmd, []string{filepath.Join(t.TempDir(), "missing.rustic")})
	if err == nil || !strings.Contains(err.Error(), "--json") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyRequire(t *testing.T) {
	signer := &signing.Signer{Type: signing.TypeEd25519, Display: "key abc"}
	results := map[string]signing.TrustResult{
		"verified":   {Status: signing.StatusVerified, Signer: signer},
		"unverified": {Status: signing.StatusUnverified, Signer: signer},
		"unchecked":  {Status: signing.StatusUnverified, Problem: "sigstore-1.json: offline"},
		"unsigned":   {Status: signing.StatusUnsigned},
		"invalid":    {Status: signing.StatusInvalid, Problem: "ed25519-1.json: doesn't match"},
	}
	want := map[string]map[string]bool{ // require -> result -> passes
		"none":     {"verified": true, "unverified": true, "unchecked": true, "unsigned": true},
		"signed":   {"verified": true, "unverified": true},
		"verified": {"verified": true},
	}
	for require, passes := range want {
		for name, result := range results {
			err := checkRequirement(result, require)
			if (err == nil) != passes[name] {
				t.Errorf("--require %s, %s: err = %v", require, name, err)
			}
		}
	}
	if err := checkRequirement(results["unchecked"], "signed"); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("reason missing: %v", err)
	}

	defer func() { appVerifyRequire = requireNone }()
	appVerifyRequire = "bogus"
	cmd, _ := testCommand("")
	if err := appVerifyCmd.RunE(cmd, []string{"x.rustic"}); err == nil || !strings.Contains(err.Error(), "--require") {
		t.Fatalf("err = %v", err)
	}
}

func TestKeygenRefusesExistingFiles(t *testing.T) {
	defer func() { appKeygenOutput = "" }()
	for _, existing := range []string{".pub", ".key"} {
		dir := t.TempDir()
		base := filepath.Join(dir, "signing")
		if err := os.WriteFile(base+existing, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		appKeygenOutput = base
		cmd, _ := testCommand("")
		if err := appKeygenCmd.RunE(cmd, nil); err == nil {
			t.Fatalf("%s existed: no error", existing)
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Fatalf("%s existed: files now %v", existing, entries)
		}
		if data, _ := os.ReadFile(base + existing); string(data) != "old" {
			t.Fatalf("%s was overwritten", existing)
		}
	}

	dir := t.TempDir()
	appKeygenOutput = filepath.Join(dir, "signing")
	cmd, out := testCommand("")
	if err := appKeygenCmd.RunE(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(appKeygenOutput + ".key"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key: %v %v", info, err)
	}
	if _, err := signing.LoadPrivateKey(appKeygenOutput + ".key"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Key id:") {
		t.Fatalf("out = %q", out)
	}
}

func TestIdentityTokenFromStdin(t *testing.T) {
	defer func() { appSignToken = "" }()
	appSignToken = "-"
	cmd, _ := testCommand("  secret-token\n")
	token, err := sigstoreIDToken(cmd)
	if err != nil || token != "secret-token" {
		t.Fatalf("token %q err %v", token, err)
	}
	cmd, _ = testCommand("")
	if _, err := sigstoreIDToken(cmd); err == nil {
		t.Fatal("empty stdin accepted")
	}
}

func TestPackStillReadsClassesWithoutLicences(t *testing.T) {
	for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		opts := packLockOptions(flags[0], flags[1])
		if !opts.Introspect {
			t.Fatalf("--no-licenses=%v --no-lock=%v skips reading the classes", flags[0], flags[1])
		}
		if want := !flags[0] && !flags[1]; opts.Licenses != want {
			t.Fatalf("--no-licenses=%v --no-lock=%v: licences = %v", flags[0], flags[1], opts.Licenses)
		}
	}
}

func TestSchemaOneSourcesAndPackagesAreRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "old")
	if err := app.Init(dir, app.InitOptions{ID: "com.example.old", Name: "Old", Publisher: "Example"}); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, app.SourceManifestFile)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "schema: 2\n") {
		t.Fatal("the template no longer says schema: 2")
	}
	if err := os.WriteFile(source, []byte(strings.Replace(string(data), "schema: 2\n", "schema: 1\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORGE_AGENT_REGISTRY", "")
	for name, command := range map[string]*cobra.Command{"validate": appValidateCmd, "pack": appPackCmd} {
		cmd, _ := testCommand("")
		if err := command.RunE(cmd, []string{dir}); err == nil || !strings.Contains(err.Error(), "schema 1") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}
