package command

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/appstore"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const hostileText = "Hi <script>alert(1)</script> {% include x %} {{ site.secret }} [x](javascript:alert(1))"

// storeTestUpdated is when each test version was packed.
var storeTestUpdated = map[string]time.Time{
	"1.0.0": time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
	"1.2.0": time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
}

func storeTestPackage(t *testing.T, id, version string, key ed25519.PrivateKey) *app.Package {
	t.Helper()
	created, err := app.ParseDate("2026-03-10")
	if err != nil {
		t.Fatal(err)
	}
	var updated *time.Time
	if at, ok := storeTestUpdated[version]; ok {
		updated = &at
	}
	manifest := app.Manifest{
		Created: &created, UpdatedAt: updated,
		Schema: app.SchemaVersion, ID: id, Version: version, Publisher: "Example",
		Listing: app.Listing{
			Name: "Echo " + version, Tagline: "Says it back", Category: "Testing", Tags: []string{"echo"},
			Description: "# Echo\n\n" + hostileText, ReleaseNotes: "Fixed **things**. <img src=x onerror=alert(1)>",
			Icon: "assets/icon.svg", Screenshots: []string{"assets/shot.png", "assets/notes.txt"},
		},
		Engines:    map[string]string{"forge": ">=0.1.0"},
		Blueprint:  app.BlueprintSection{Exposure: "private", StarterPrompts: []string{"Say hello"}},
		AgentNeeds: map[string][]registry.Need{"Echo": {{Key: "search", Type: "t.Search", Scopes: []string{"agent"}}}},
	}
	blueprint := app.BlueprintDoc{
		Name: "Echo", Description: "Echoes", Version: version, Exposure: "private",
		Spec: map[string]interface{}{
			"name": "Echo", "description": "Echoes",
			"agents": []interface{}{map[string]interface{}{"id": "echo", "name": "Echo", "description": "Echoes", "class_name": "test.EchoAgent"}},
		},
	}
	extra := map[string][]byte{
		app.RegistryFile: []byte("entries:\n  - id: EchoAgent\n    class_name: test.EchoAgent\n    runtime: uvx\n    package: echo\n    network:\n      - api.example.com\n" +
			"    needs:\n      - {key: llm, type: t.LLM, scopes: [agent], capabilities: [tools]}\n      - {key: filesystem, type: t.FS, scopes: [guild]}\n"),
		"assets/icon.svg": []byte("<svg/>"),
		"assets/shot.png": []byte("png"),
	}
	pkg, err := app.NewPackage(manifest, blueprint, extra)
	if err != nil {
		t.Fatal(err)
	}
	if key != nil {
		manifestJSON, err := pkg.ManifestJSON()
		if err != nil {
			t.Fatal(err)
		}
		signature, err := signing.SignEd25519(manifestJSON, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pkg.AddSignature(signing.TypeEd25519, signature); err != nil {
			t.Fatal(err)
		}
	}
	return pkg
}

func writePackage(t *testing.T, dir string, pkg *app.Package) string {
	t.Helper()
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, pkg.Manifest.PackageFileName())
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type storeFixture struct {
	dir, out, config, trust string
	key                     ed25519.PrivateKey
}

func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	dir := t.TempDir()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "packages"), 0o755); err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(dir, "trusted-publishers.yaml")
	trustYAML := fmt.Sprintf("publishers:\n  - name: Example Inc\n    app_ids: [\"com.example.\"]\n    ed25519: [%q]\n", base64.StdEncoding.EncodeToString(public))
	if err := os.WriteFile(trust, []byte(trustYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture := &storeFixture{dir: dir, out: filepath.Join(dir, "site"), config: filepath.Join(dir, "store.yaml"), trust: trust, key: key}
	fixture.writeConfig(t, "")
	return fixture
}

func (f *storeFixture) writeConfig(t *testing.T, extra string) {
	t.Helper()
	config := "schema: 1\nname: Example store\ndescription: Apps by Example\nurl: https://example.github.io/store/\npackages:\n  - path: packages/*.rustic\n" + extra
	if err := os.WriteFile(f.config, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *storeFixture) export(t *testing.T, format, require string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := exportStore(context.Background(), storeExportOptions{
		ConfigPath: f.config, OutDir: f.out, Format: format, TrustPath: f.trust, Require: require,
		Client: appstore.NewClient(), Out: &out, Warn: &out, Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	})
	return out.String(), err
}

func (f *storeFixture) read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.out, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestStoreExportJekyll(t *testing.T) {
	f := newStoreFixture(t)
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "com.example.echo", "1.0.0", f.key))
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "com.example.echo", "1.2.0", f.key))
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "org.other.unsigned", "0.1.0", nil))
	f.writeConfig(t, "yanked:\n  com.example.echo@1.0.0: crashes on start\n  com.example.echo@9.9.9: nothing\n")
	// A hand-written page the export must leave alone.
	if err := os.MkdirAll(f.out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.out, "about.md"), []byte("hand written"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := f.export(t, formatJekyll, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Exported 2 app(s), 3 version(s)") || !strings.Contains(out, "com.example.echo@9.9.9 matches no package") {
		t.Fatalf("output = %q", out)
	}

	// The catalog parses, lists versions newest first and marks the
	// withdrawn one.
	catalog, warnings, err := appstore.Parse([]byte(f.read(t, "rustic-store.json")))
	if err != nil || len(warnings) != 0 {
		t.Fatalf("catalog: %v %v", err, warnings)
	}
	echo := catalog.App("com.example.echo")
	if echo == nil || len(echo.Versions) != 2 || echo.Versions[0].Version != "1.2.0" ||
		echo.Versions[1].Yanked == nil || *echo.Versions[1].Yanked != "crashes on start" {
		t.Fatalf("echo = %+v", echo)
	}
	newest := echo.Versions[0]
	// Each distinct need of the version's agents is listed, so the store's
	// Dependencies tab can show which apps need each type.
	if newest.Requires == nil || !reflect.DeepEqual(newest.Requires.Needs, []appstore.CatalogNeed{
		{Key: "filesystem", Type: "t.FS"}, {Key: "llm", Type: "t.LLM", Capabilities: []string{"tools"}}, {Key: "search", Type: "t.Search"},
	}) {
		t.Fatalf("requires = %+v", newest.Requires)
	}
	if newest.URL != "packages/com.example.echo-1.2.0.rustic" || len(newest.SignedBy) != 1 ||
		newest.SignedBy[0].Publisher != "Example Inc" || newest.Engines["forge"] != ">=0.1.0" {
		t.Fatalf("newest = %+v", newest)
	}
	// The app was made once; it was last updated when its newest version
	// was packed, and each version says when it was.
	if echo.Created != "2026-03-10" || echo.UpdatedAt == nil || !echo.UpdatedAt.Equal(storeTestUpdated["1.2.0"]) ||
		newest.UpdatedAt == nil || !newest.UpdatedAt.Equal(storeTestUpdated["1.2.0"]) ||
		echo.Versions[1].UpdatedAt == nil || !echo.Versions[1].UpdatedAt.Equal(storeTestUpdated["1.0.0"]) {
		t.Fatalf("dates: created %q, updated %v, versions %v / %v", echo.Created, echo.UpdatedAt, newest.UpdatedAt, echo.Versions[1].UpdatedAt)
	}
	if echo.Listing.Icon != "assets/apps/com.example.echo/icon.svg" || echo.Page != "apps/com.example.echo/" {
		t.Fatalf("listing = %+v page %q", echo.Listing, echo.Page)
	}
	if pkg, err := readPackageFile(filepath.Join(f.out, newest.URL)); err != nil || pkg.Manifest.Version != "1.2.0" {
		t.Fatalf("hosted package: %v", err)
	}
	if f.read(t, "assets/apps/com.example.echo/icon.svg") != "<svg/>" || f.read(t, "assets/apps/com.example.echo/screenshots/1.png") != "png" {
		t.Fatal("assets weren't copied")
	}
	if _, err := os.Stat(filepath.Join(f.out, "assets/apps/com.example.echo/screenshots/2.txt")); !os.IsNotExist(err) {
		t.Fatal("a non-image screenshot was copied")
	}

	// The page is front matter only, with Liquid off, and package text is
	// inert: no raw HTML, no javascript: link, template tags left as text.
	page := f.read(t, "_apps/com.example.echo.md")
	if !strings.HasPrefix(page, "---\n{") || !strings.HasSuffix(page, "}\n---\n") {
		t.Fatalf("page isn't front matter only: %q", page)
	}
	var front pageApp
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(page, "---\n"), "---\n")), &front); err != nil {
		t.Fatal(err)
	}
	if front.Layout != "app" || front.RenderWithLiquid == nil || *front.RenderWithLiquid || front.Permalink != "/apps/com.example.echo/" {
		t.Fatalf("front matter = %+v", front)
	}
	for _, html := range []string{front.DescriptionHTML, front.Versions[1].ReleaseNotesHTML} {
		if strings.Contains(html, "<script") || strings.Contains(html, "onerror") || strings.Contains(html, "javascript:") {
			t.Fatalf("unsafe HTML: %q", html)
		}
	}
	if !strings.Contains(front.DescriptionHTML, "<h1>Echo</h1>") || !strings.Contains(front.DescriptionHTML, "{% include x %}") {
		t.Fatalf("description = %q", front.DescriptionHTML)
	}
	if front.Trust.Status != signing.StatusVerified || front.Trust.Publisher != "Example Inc" ||
		len(front.Agents) != 1 || front.Agents[0].Network[0] != "api.example.com" {
		t.Fatalf("trust/agents = %+v %+v", front.Trust, front.Agents)
	}

	var site siteData
	if err := json.Unmarshal([]byte(f.read(t, "_data/store.json")), &site); err != nil {
		t.Fatal(err)
	}
	// Cards are sorted by name: "Echo 0.1.0" (unsigned) before "Echo 1.2.0".
	if site.Name != "Example store" || len(site.Apps) != 2 || site.Apps[1].Newest != "1.2.0" || site.Apps[0].Trust != signing.StatusUnsigned {
		t.Fatalf("site = %+v", site)
	}

	// Dropping a package removes what the export wrote for it, and nothing
	// hand-written.
	if err := os.Remove(filepath.Join(f.dir, "packages", "org.other.unsigned-0.1.0.rustic")); err != nil {
		t.Fatal(err)
	}
	out, err = f.export(t, formatJekyll, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "removed") {
		t.Fatalf("output = %q", out)
	}
	for _, gone := range []string{"_apps/org.other.unsigned.md", "packages/org.other.unsigned-0.1.0.rustic", "assets/apps/org.other.unsigned"} {
		if _, err := os.Stat(filepath.Join(f.out, gone)); !os.IsNotExist(err) {
			t.Errorf("%s wasn't removed", gone)
		}
	}
	if f.read(t, "about.md") != "hand written" {
		t.Error("a hand-written file was touched")
	}
}

func TestStoreExportRefusals(t *testing.T) {
	f := newStoreFixture(t)
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "org.other.unsigned", "0.1.0", nil))
	if _, err := f.export(t, formatJSON, requireSigned); err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("--require signed: %v", err)
	}
	if _, err := f.export(t, "html", ""); err == nil {
		t.Fatal("an unknown format should fail")
	}

	// Two packages claiming the same version with different contents.
	other := filepath.Join(f.dir, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writePackage(t, other, storeTestPackage(t, "org.other.unsigned", "0.1.0", f.key))
	f.writeConfig(t, "  - path: other/*.rustic\n")
	if _, err := f.export(t, formatJSON, ""); err == nil || !strings.Contains(err.Error(), "must not change") {
		t.Fatalf("conflicting duplicates: %v", err)
	}

	// Local files can't be linked to when packages aren't hosted.
	f.writeConfig(t, "host_packages: false\n")
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	if _, err := f.export(t, formatJSON, ""); err == nil || !strings.Contains(err.Error(), "host_packages") {
		t.Fatalf("unhosted local package: %v", err)
	}
}

func TestStoreExportUnlisted(t *testing.T) {
	f := newStoreFixture(t)
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "com.example.echo", "1.2.0", f.key))
	// Unsigned, so --require verified would refuse it if it were listed.
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "org.other.unsigned", "0.1.0", nil))
	f.writeConfig(t, "yanked:\n  org.other.unsigned@0.1.0: broken\nunlisted:\n  org.other.unsigned: for development only\n  com.example.never-released: not ready\n")

	out, err := f.export(t, formatJekyll, requireVerified)
	if err != nil {
		t.Fatal(err)
	}
	// Neither an unlisted app nor a yanked version of one is warned about.
	if !strings.Contains(out, "Exported 1 app(s), 1 version(s)") || !strings.Contains(out, "left out 1 unlisted app(s)") ||
		strings.Contains(out, "warning") {
		t.Fatalf("output = %q", out)
	}
	catalog, _, err := appstore.Parse([]byte(f.read(t, "rustic-store.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Apps) != 1 || catalog.App("org.other.unsigned") != nil {
		t.Fatalf("catalog apps = %+v", catalog.Apps)
	}
	for _, gone := range []string{"_apps/org.other.unsigned.md", "packages/org.other.unsigned-0.1.0.rustic", "assets/apps/org.other.unsigned"} {
		if _, err := os.Stat(filepath.Join(f.out, gone)); !os.IsNotExist(err) {
			t.Errorf("%s was written", gone)
		}
	}
	var site siteData
	if err := json.Unmarshal([]byte(f.read(t, "_data/store.json")), &site); err != nil {
		t.Fatal(err)
	}
	if len(site.Apps) != 1 || site.Apps[0].AppID != "com.example.echo" {
		t.Fatalf("site apps = %+v", site.Apps)
	}
}

func TestStoreExportGitHubReleases(t *testing.T) {
	t.Setenv(appstore.AllowLocalEnv, "1")
	t.Setenv("GITHUB_TOKEN", "test-token")
	f := newStoreFixture(t)
	pkg := storeTestPackage(t, "com.example.echo", "2.0.0", f.key)
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	var server *httptest.Server
	var sawToken bool
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/apps/releases":
			sawToken = r.Header.Get("Authorization") == "Bearer test-token"
			_, _ = fmt.Fprintf(w, `[
				{"tag_name":"v2","published_at":"2026-01-01T00:00:00Z","assets":[
					{"name":"echo-2.0.0.rustic","size":%d,"browser_download_url":"%s/download/echo"},
					{"name":"checksums.txt","size":10,"browser_download_url":"%s/download/sums"}]},
				{"tag_name":"draft","draft":true,"assets":[{"name":"x.rustic","size":1,"browser_download_url":"%s/nope"}]}
			]`, len(data), server.URL, server.URL, server.URL)
		case "/download/echo":
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv(GitHubAPIEnv, server.URL)
	f.writeConfig(t, "  - github_releases: example/apps\nhost_packages: false\n")
	if err := os.RemoveAll(filepath.Join(f.dir, "packages")); err != nil {
		t.Fatal(err)
	}

	if _, err := f.export(t, formatJSON, requireVerified); err != nil {
		t.Fatal(err)
	}
	if !sawToken {
		t.Error("GITHUB_TOKEN wasn't sent")
	}
	catalog, _, err := appstore.Parse([]byte(f.read(t, "rustic-store.json")))
	if err != nil {
		t.Fatal(err)
	}
	version := catalog.App("com.example.echo").Versions[0]
	if version.URL != server.URL+"/download/echo" || version.ReleasedAt == nil {
		t.Fatalf("version = %+v", version)
	}
	if _, err := os.Stat(filepath.Join(f.out, "apps", "com.example.echo.json")); err != nil {
		t.Fatalf("json page: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.out, "packages")); !os.IsNotExist(err) {
		t.Fatal("packages were hosted with host_packages: false")
	}
	// The second run uses the cached download.
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/download/echo" {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		sawToken = false
		_, _ = fmt.Fprintf(w, `[{"tag_name":"v2","assets":[{"name":"echo-2.0.0.rustic","size":%d,"browser_download_url":"%s/download/echo"}]}]`, len(data), server.URL)
	})
	if _, err := f.export(t, formatJSON, ""); err != nil {
		t.Fatalf("cached export: %v", err)
	}
}

// writeDepPackage packs a dependency; extra is more implementation YAML.
func writeDepPackage(t *testing.T, dir, id string, key ed25519.PrivateKey, extra ...string) string {
	t.Helper()
	pkg, err := dependencies.NewDepPackage([]byte("id: "+id+"\nversion: 1.0.0\ndisplay_name: Search\nclass_name: search.Resolver\nprovided_type: test.Search\npackage: search-resolver==1.0.0\n"+strings.Join(extra, "")), "Example")
	if err != nil {
		t.Fatal(err)
	}
	if key != nil {
		manifest, err := pkg.ManifestJSON()
		if err != nil {
			t.Fatal(err)
		}
		signature, err := signing.SignEd25519(manifest, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pkg.AddSignature(signing.TypeEd25519, signature); err != nil {
			t.Fatal(err)
		}
	}
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, pkg.FileName())
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStoreExportListsSignedDependencies(t *testing.T) {
	f := newStoreFixture(t)
	writePackage(t, filepath.Join(f.dir, "packages"), storeTestPackage(t, "com.example.echo", "1.0.0", f.key))
	writeDepPackage(t, filepath.Join(f.dir, "deps"), "com.example.search", f.key)
	f.writeConfig(t, "dependencies:\n  - deps/*.rdep\n")

	if _, err := f.export(t, formatJSON, "signed"); err != nil {
		t.Fatal(err)
	}
	catalog, warnings, err := appstore.Parse([]byte(f.read(t, "rustic-store.json")))
	if err != nil || len(warnings) != 0 {
		t.Fatalf("catalog: %v %v", err, warnings)
	}
	if len(catalog.Dependencies) != 1 || len(catalog.Dependencies[0].Versions) != 1 {
		t.Fatalf("dependencies are listed by id, with their versions: %+v", catalog.Dependencies)
	}
	dep := catalog.Dependency("com.example.search", "1.0.0")
	if dep == nil || dep.ProvidedType != "test.Search" || dep.URL != "dependencies/com.example.search-1.0.0.rdep" ||
		len(dep.SignedBy) != 1 || dep.SignedBy[0].Publisher != "Example Inc" {
		t.Fatalf("dependency = %+v", dep)
	}
	if _, err := dependencies.ReadDepPackage([]byte(f.read(t, dep.URL))); err != nil {
		t.Fatalf("the copied package doesn't read: %v", err)
	}
	if got := catalog.Dependencies[0].Publisher; got != "Example Inc" {
		t.Fatalf("an implementation naming no publisher is listed under its signer's, got %q", got)
	}

	// One that names its publisher is listed under it, as an app is.
	writeDepPackage(t, filepath.Join(f.dir, "deps"), "com.example.named", f.key, "publisher: Example Labs\n")
	if _, err := f.export(t, formatJSON, "signed"); err != nil {
		t.Fatal(err)
	}
	catalog, _, err = appstore.Parse([]byte(f.read(t, "rustic-store.json")))
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range catalog.Dependencies {
		want := map[string]string{"com.example.search": "Example Inc", "com.example.named": "Example Labs"}[listed.ID]
		if listed.Publisher != want {
			t.Fatalf("%s publisher = %q, want %q", listed.ID, listed.Publisher, want)
		}
	}

	// An unsigned one is refused when signatures are required.
	writeDepPackage(t, filepath.Join(f.dir, "deps"), "com.example.unsigned", nil)
	if _, err := f.export(t, formatJSON, "signed"); err == nil || !strings.Contains(err.Error(), "com.example.unsigned") {
		t.Fatalf("err = %v", err)
	}
}
