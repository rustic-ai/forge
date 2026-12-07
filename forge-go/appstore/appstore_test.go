package appstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app"
)

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

const validSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func catalogJSON(apps string) []byte {
	return []byte(fmt.Sprintf(`{"schema":1,"name":"Test store","generated_at":"2026-01-01T00:00:00Z","apps":[%s]}`, apps))
}

func TestParseDropsBadEntriesAndSorts(t *testing.T) {
	data := catalogJSON(`
		{"id":"ai.rustic.good","listing":{"name":"Good"},"versions":[
			{"version":"1.0.0","url":"packages/good-1.0.0.rustic","sha256":"` + validSHA + `","size":10},
			{"version":"1.10.0","url":"packages/good-1.10.0.rustic","sha256":"` + strings.ToUpper(validSHA) + `","size":10},
			{"version":"1.2.0","url":"packages/good-1.2.0.rustic","sha256":"` + validSHA + `","size":10},
			{"version":"1.2.0","url":"dup","sha256":"` + validSHA + `","size":10},
			{"version":"v2","url":"x","sha256":"` + validSHA + `","size":10},
			{"version":"3.0.0","url":"x","sha256":"short","size":10},
			{"version":"4.0.0","url":"x","sha256":"` + validSHA + `","size":0},
			{"version":"5.0.0","url":"x","sha256":"` + validSHA + `","size":10,"engines":{"forge":"not a range"}}
		]},
		{"id":"Not An Id","versions":[]},
		{"id":"ai.rustic.good","versions":[]},
		{"id":"ai.rustic.empty","versions":[{"version":"1.0.0","url":"","sha256":"` + validSHA + `","size":1}]},
		{"id":"ai.rustic.unnamed","versions":[{"version":"1.0.0","url":"a","sha256":"` + validSHA + `","size":1}]}
	`)
	catalog, warnings, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Apps) != 2 {
		t.Fatalf("apps = %d, want 2: %+v", len(catalog.Apps), catalog.Apps)
	}
	good := catalog.App("ai.rustic.good")
	var versions []string
	for _, v := range good.Versions {
		versions = append(versions, v.Version)
	}
	if got := strings.Join(versions, ","); got != "1.10.0,1.2.0,1.0.0" {
		t.Errorf("versions = %s", got)
	}
	if good.Versions[0].SHA256 != validSHA {
		t.Error("sha256 isn't lowercased")
	}
	if catalog.App("ai.rustic.unnamed").Listing.Name != "ai.rustic.unnamed" {
		t.Error("a missing listing name should fall back to the id")
	}
	if len(warnings) != 9 {
		t.Errorf("warnings = %d, want 9: %q", len(warnings), warnings)
	}
}

func TestParseRejectsWholeCatalog(t *testing.T) {
	for name, data := range map[string]string{
		"json":   `{`,
		"schema": `{"schema":2,"name":"x","apps":[]}`,
		"name":   `{"schema":1,"name":"  ","apps":[]}`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, _, err := Parse(make([]byte, MaxCatalogBytes+1)); err == nil {
		t.Error("an oversized catalog should be refused")
	}
}

func TestResolveAndNewest(t *testing.T) {
	yanked := "broken"
	catalog := &Catalog{Icon: "assets/icon.png", Apps: []CatalogApp{{
		ID:      "ai.rustic.a",
		Page:    "apps/ai.rustic.a/",
		Listing: CatalogListing{Icon: "/abs/icon.png"},
		Versions: []CatalogVersion{
			{Version: "3.0.0", URL: "packages/a-3.rustic", Engines: map[string]string{"forge": ">=9.0.0"}},
			{Version: "2.0.0", URL: "https://cdn.example.com/a-2.rustic", Yanked: &yanked},
			{Version: "1.0.0", URL: "packages/a-1.rustic", Engines: map[string]string{"forge": ">=0.9.0"}},
		},
	}}}
	base, _ := url.Parse("https://apps.example.com/store/rustic-store.json")
	catalog.Resolve(base)
	entry := catalog.App("ai.rustic.a")
	checks := map[string]string{
		catalog.Icon:          "https://apps.example.com/store/assets/icon.png",
		entry.Page:            "https://apps.example.com/store/apps/ai.rustic.a/",
		entry.Listing.Icon:    "https://apps.example.com/abs/icon.png",
		entry.Versions[0].URL: "https://apps.example.com/store/packages/a-3.rustic",
		entry.Versions[1].URL: "https://cdn.example.com/a-2.rustic",
	}
	for got, want := range checks {
		if got != want {
			t.Errorf("resolved %q, want %q", got, want)
		}
	}
	if newest := entry.Newest("0.9.0"); newest == nil || newest.Version != "1.0.0" {
		t.Errorf("Newest(0.9.0) = %+v, want 1.0.0", newest)
	}
	if newest := entry.Newest("9.1.0"); newest == nil || newest.Version != "3.0.0" {
		t.Errorf("Newest(9.1.0) = %+v, want 3.0.0", newest)
	}
	if newest := entry.Newest("0.1.0"); newest != nil {
		t.Errorf("Newest(0.1.0) = %+v, want nil", newest)
	}
	if entry.Version("2.0.0") == nil || entry.Version("9.9.9") != nil {
		t.Error("Version lookup is wrong")
	}
}

func TestParseConfig(t *testing.T) {
	good := `schema: 1
name: Rustic AI apps
url: https://rustic-ai.github.io/rustic-apps/
packages:
  - path: packages/*.rustic
  - github_releases: rustic-ai/rustic-apps
  - url: https://example.com/a.rustic
yanked:
  ai.rustic.a@1.0.0: crashes on start
unlisted:
  ai.rustic.demo: for development only
host_packages: false
`
	config, err := ParseConfig([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if config.HostsPackages() || len(config.Packages) != 3 || config.Lists("ai.rustic.demo") || !config.Lists("ai.rustic.a") {
		t.Errorf("config = %+v", config)
	}
	if def, _ := ParseConfig([]byte("schema: 1\nname: x\n")); def == nil || !def.HostsPackages() {
		t.Error("packages should be hosted by default")
	}
	bad := map[string]string{
		"empty":        "",
		"unknown key":  "schema: 1\nname: x\ncolour: red\n",
		"schema":       "schema: 2\nname: x\n",
		"name":         "schema: 1\n",
		"url":          "schema: 1\nname: x\nurl: ftp://x\n",
		"two sources":  "schema: 1\nname: x\npackages:\n  - path: a\n    url: https://x/a\n",
		"no source":    "schema: 1\nname: x\npackages:\n  - {}\n",
		"repo":         "schema: 1\nname: x\npackages:\n  - github_releases: not-a-repo\n",
		"http package": "schema: 1\nname: x\npackages:\n  - url: http://x/a.rustic\n",
		"yanked key":   "schema: 1\nname: x\nyanked:\n  ai.rustic.a: why\n",
		"unlisted key": "schema: 1\nname: x\nunlisted:\n  ai.rustic.a@1.0.0: why\n",
	}
	for name, data := range bad {
		if _, err := ParseConfig([]byte(data)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestNormalizeStoreURL(t *testing.T) {
	cases := map[string]string{
		"https://Apps.Example.com":                     "https://apps.example.com/rustic-store.json",
		" https://apps.example.com/store/ ":            "https://apps.example.com/store/rustic-store.json",
		"https://apps.example.com/store#x":             "https://apps.example.com/store/rustic-store.json",
		"https://apps.example.com/custom.json":         "https://apps.example.com/custom.json",
		"https://apps.example.com/s/rustic-store.json": "https://apps.example.com/s/rustic-store.json",
	}
	for in, want := range cases {
		got, err := NormalizeStoreURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeStoreURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "apps.example.com", "ftp://x/", "https://user:pw@x/"} {
		if _, err := NormalizeStoreURL(in); err == nil {
			t.Errorf("NormalizeStoreURL(%q) should fail", in)
		}
	}
}

func TestBlockedIP(t *testing.T) {
	blocked := []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"fe80::1", "fc00::1", "0.0.0.0", "::", "100.64.0.1", "224.0.0.1", "ff02::1", "::ffff:127.0.0.1",
		"64:ff9b::a00:1", "240.0.0.1"}
	for _, value := range blocked {
		if !BlockedIP(net.ParseIP(value)) {
			t.Errorf("%s should be blocked", value)
		}
	}
	for _, value := range []string{"8.8.8.8", "185.199.108.153", "2606:4700::1111"} {
		if BlockedIP(net.ParseIP(value)) {
			t.Errorf("%s should be allowed", value)
		}
	}
}

// The real client refuses a server on loopback, by IP and by a name that
// resolves to it, and refuses plain http.
func TestClientRefusesLocalAddresses(t *testing.T) {
	t.Setenv(AllowLocalEnv, "")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(catalogJSON(""))
	}))
	defer server.Close()
	client := NewClient()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	for _, target := range []string{server.URL, "https://localhost:" + port} {
		_, err := client.FetchCatalog(context.Background(), target+"/rustic-store.json", "")
		if !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s: err = %v, want ErrBlockedAddress", target, err)
		}
	}
	if _, err := client.FetchCatalog(context.Background(), "http://example.com/rustic-store.json", ""); !errors.Is(err, ErrNotHTTPS) {
		t.Errorf("http: err = %v, want ErrNotHTTPS", err)
	}
}

func TestAllowLocalPermitsLoopbackAndHTTP(t *testing.T) {
	t.Setenv(AllowLocalEnv, "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(catalogJSON(""))
	}))
	defer server.Close()
	resp, err := NewClient().FetchCatalog(context.Background(), server.URL+"/rustic-store.json", "")
	if err != nil || len(resp.Data) == 0 {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
}

func testClient(server *httptest.Server) *Client {
	return NewClientWithTransport(server.Client().Transport, false)
}

func TestFetchCatalogETagAndLimits(t *testing.T) {
	body := catalogJSON("")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rustic-store.json":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write(body)
		case "/big.json":
			_, _ = w.Write(make([]byte, MaxCatalogBytes+10))
		case "/missing.json":
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testClient(server)
	ctx := context.Background()

	first, err := client.FetchCatalog(ctx, server.URL+"/rustic-store.json", "")
	if err != nil || first.ETag != `"v1"` || string(first.Data) != string(body) {
		t.Fatalf("first = %+v, err = %v", first, err)
	}
	second, err := client.FetchCatalog(ctx, server.URL+"/rustic-store.json", `"v1"`)
	if err != nil || !second.NotModified || second.ETag != `"v1"` {
		t.Fatalf("second = %+v, err = %v", second, err)
	}
	if _, err := client.FetchCatalog(ctx, server.URL+"/big.json", ""); err == nil {
		t.Error("an oversized catalog should be refused")
	}
	if _, err := client.FetchCatalog(ctx, server.URL+"/missing.json", ""); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("missing: err = %v", err)
	}
}

func TestRedirects(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("package"))
	}))
	defer other.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/rustic-store.json", http.StatusFound)
		case "/rustic-store.json":
			_, _ = w.Write(catalogJSON(""))
		case "/elsewhere":
			http.Redirect(w, r, other.URL+"/pkg", http.StatusFound)
		case "/plain":
			http.Redirect(w, r, "http://example.com/x", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer server.Close()
	client := testClient(server)
	ctx := context.Background()

	if _, err := client.FetchCatalog(ctx, server.URL+"/same", ""); err != nil {
		t.Errorf("same-host redirect: %v", err)
	}
	if _, err := client.FetchCatalog(ctx, server.URL+"/elsewhere", ""); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Errorf("cross-host catalog redirect: err = %v", err)
	}
	if _, err := client.FetchCatalog(ctx, server.URL+"/loop", ""); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("redirect loop: err = %v", err)
	}
	data := []byte("package")
	if got, err := client.Download(ctx, server.URL+"/elsewhere", int64(len(data)), sha(data)); err != nil || string(got) != "package" {
		t.Errorf("cross-host package redirect: %q, %v", got, err)
	}
	if _, err := client.Download(ctx, server.URL+"/plain", 7, sha(data)); !errors.Is(err, ErrNotHTTPS) {
		t.Errorf("redirect to http: err = %v", err)
	}
}

func TestDownloadChecksSizeAndDigest(t *testing.T) {
	data := []byte("a rustic package")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := testClient(server)
	ctx := context.Background()
	size := int64(len(data))

	if got, err := client.Download(ctx, server.URL, size, strings.ToUpper(sha(data))); err != nil || string(got) != string(data) {
		t.Fatalf("download: %q, %v", got, err)
	}
	for name, call := range map[string]func() error{
		"wrong sha":  func() error { _, err := client.Download(ctx, server.URL, size, validSHA); return err },
		"short size": func() error { _, err := client.Download(ctx, server.URL, size-1, sha(data)); return err },
		"long size":  func() error { _, err := client.Download(ctx, server.URL, size+1, sha(data)); return err },
	} {
		if err := call(); !errors.Is(err, ErrDigestMismatch) {
			t.Errorf("%s: err = %v, want ErrDigestMismatch", name, err)
		}
	}
	if _, err := client.Download(ctx, server.URL, app.MaxPackageBytes+1, sha(data)); !errors.Is(err, app.ErrPackageTooLarge) {
		t.Errorf("oversized: err = %v", err)
	}
}

func TestFetchImage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/icon.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png"))
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>"))
		case "/huge.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(make([]byte, MaxImageBytes+1))
		}
	}))
	defer server.Close()
	client := testClient(server)
	ctx := context.Background()
	data, contentType, err := client.FetchImage(ctx, server.URL+"/icon.png")
	if err != nil || contentType != "image/png" || string(data) != "png" {
		t.Errorf("icon: %q %q %v", data, contentType, err)
	}
	if _, _, err := client.FetchImage(ctx, server.URL+"/page"); err == nil {
		t.Error("a non-image should be refused")
	}
	if _, _, err := client.FetchImage(ctx, server.URL+"/huge.png"); err == nil {
		t.Error("an oversized image should be refused")
	}
}

func TestParseAndResolveDependencies(t *testing.T) {
	version := func(v, providedType, url, sum string) string {
		return `{"version":"` + v + `","provided_type":"` + providedType + `","url":"` + url + `","sha256":"` + sum + `","size":10}`
	}
	data := []byte(`{"schema":1,"name":"Test store","apps":[],"dependencies":[
		{"id":"com.example.chat-resolver","publisher":"Rustic AI","versions":[` +
		version("1.0.0", "t.LLM", "dependencies/com.example.chat-resolver-1.0.0.rdep", strings.ToUpper(validSHA)) + `,` +
		version("1.0.0", "t.LLM", "dup", validSHA) + `,` +
		version("1.1.0", "", "x", validSHA) + `,` +
		version("1.2.0", "t.LLM", "x", "short") + `]},
		{"id":"Bad Id","versions":[` + version("1.0.0", "t.LLM", "x", validSHA) + `]}
	]}`)
	catalog, warnings, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Dependencies) != 1 || len(catalog.Dependencies[0].Versions) != 1 || len(warnings) != 4 {
		t.Fatalf("dependencies = %+v, warnings = %q", catalog.Dependencies, warnings)
	}
	base, _ := url.Parse("https://apps.example.com/store/rustic-store.json")
	catalog.Resolve(base)
	dep := catalog.Dependency("com.example.chat-resolver", "1.0.0")
	if dep == nil || dep.SHA256 != validSHA || dep.Publisher != "Rustic AI" || dep.URL != "https://apps.example.com/store/dependencies/com.example.chat-resolver-1.0.0.rdep" {
		t.Fatalf("dependency = %+v", dep)
	}
	if catalog.Dependency("com.example.chat-resolver", "2.0.0") != nil {
		t.Fatal("found a version the store doesn't list")
	}
}

func TestAddDependencyVersionListsTheNewestVersionsDetails(t *testing.T) {
	var catalog Catalog
	catalog.AddDependencyVersion(CatalogDependency{ID: "com.example.search", Publisher: "Signer", DisplayName: "Old"},
		CatalogDependencyVersion{Version: "1.1.0"})
	catalog.AddDependencyVersion(CatalogDependency{ID: "com.example.search", Publisher: "Example", DisplayName: "New"},
		CatalogDependencyVersion{Version: "1.1.1"})
	catalog.AddDependencyVersion(CatalogDependency{ID: "com.example.search", Publisher: "Older", DisplayName: "Oldest"},
		CatalogDependencyVersion{Version: "1.0.0"})
	dep := catalog.Dependencies[0]
	if dep.Publisher != "Example" || dep.DisplayName != "New" || dep.Versions[0].Version != "1.1.1" {
		t.Fatalf("dependency = %+v", dep)
	}
}
