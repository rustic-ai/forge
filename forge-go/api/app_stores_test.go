package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/appstore"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// fakeStore serves a catalog and packages over plain http, which
// FORGE_APP_STORE_ALLOW_LOCAL permits.
type fakeStore struct {
	mu       sync.Mutex
	server   *httptest.Server
	catalog  appstore.Catalog
	packages map[string][]byte
	fail     bool
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	fs := &fakeStore{packages: map[string][]byte{}}
	fs.catalog = appstore.Catalog{Schema: appstore.CatalogSchema, Name: "Test store", GeneratedAt: time.Now().UTC()}
	fs.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		switch {
		case fs.fail:
			http.Error(w, "down", http.StatusInternalServerError)
		case r.URL.Path == "/rustic-store.json":
			_ = json.NewEncoder(w).Encode(fs.catalog)
		case r.URL.Path == "/icon.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte("<svg/>"))
		case strings.HasPrefix(r.URL.Path, "/packages/"):
			data, ok := fs.packages[strings.TrimPrefix(r.URL.Path, "/packages/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fs.server.Close)
	return fs
}

// publish adds pkg to the catalog as listedVersion (normally its own).
func (fs *fakeStore) publish(t *testing.T, pkg *app.Package, listedVersion string) {
	t.Helper()
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	name := pkg.Manifest.ID + "-" + listedVersion + ".rustic"
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.packages[name] = data
	version := appstore.CatalogVersion{Version: listedVersion, URL: "packages/" + name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	for i := range fs.catalog.Apps {
		if fs.catalog.Apps[i].ID == pkg.Manifest.ID {
			fs.catalog.Apps[i].Versions = append(fs.catalog.Apps[i].Versions, version)
			return
		}
	}
	fs.catalog.Apps = append(fs.catalog.Apps, appstore.CatalogApp{
		ID: pkg.Manifest.ID, Publisher: pkg.Manifest.Publisher,
		Listing:  appstore.CatalogListing{Name: pkg.Manifest.Listing.Name, Tagline: pkg.Manifest.Listing.Tagline, Icon: "icon.svg"},
		Versions: []appstore.CatalogVersion{version},
	})
}

func (fs *fakeStore) setVersion(appID, version string, change func(*appstore.CatalogVersion)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for i := range fs.catalog.Apps {
		for j := range fs.catalog.Apps[i].Versions {
			if fs.catalog.Apps[i].ID == appID && fs.catalog.Apps[i].Versions[j].Version == version {
				change(&fs.catalog.Apps[i].Versions[j])
			}
		}
	}
}

type storeTestEnv struct {
	*appTestEnv
	server *Server
}

func newStoreTestEnv(t *testing.T) *storeTestEnv {
	t.Helper()
	t.Setenv(appstore.AllowLocalEnv, "1")
	env := newAppTestEnv(t, emptyHostRegistry)
	mux := http.NewServeMux()
	server := RegisterCatalogRoutes(mux, env.db)
	env.mux = mux
	return &storeTestEnv{appTestEnv: env, server: server}
}

func (env *storeTestEnv) send(method, path string, body interface{}, header map[string]string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

const orgQuery = "?organization_id=org-1"

func (env *storeTestEnv) addStore(t *testing.T, storeURL string) AppStoreInfo {
	t.Helper()
	rr := env.send(http.MethodPost, "/catalog/app-stores", map[string]string{"url": storeURL, "user_id": "user-1", "organization_id": "org-1"}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("add store: %d %s", rr.Code, rr.Body.String())
	}
	return decodeJSON[AppStoreInfo](t, rr)
}

func (env *storeTestEnv) storeApps(t *testing.T) []StoreApp {
	t.Helper()
	rr := env.send(http.MethodGet, "/catalog/app-stores/apps"+orgQuery, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("store apps: %d %s", rr.Code, rr.Body.String())
	}
	return decodeJSON[[]StoreApp](t, rr)
}

func TestAppStoreAddInspectInstallUpdate(t *testing.T) {
	env := newStoreTestEnv(t)
	fake := newFakeStore(t)
	fake.publish(t, buildTestApp(t, testAppOptions{}), "1.0.0")

	info := env.addStore(t, fake.server.URL+"/")
	if info.Name != "Test store" || info.AppCount != 1 || info.URL != fake.server.URL+"/rustic-store.json" {
		t.Fatalf("store = %+v", info)
	}
	if rr := env.send(http.MethodPost, "/catalog/app-stores", map[string]string{"url": fake.server.URL, "organization_id": "org-1"}, nil); rr.Code != http.StatusConflict {
		t.Fatalf("second add: %d", rr.Code)
	}
	if rr := env.send(http.MethodPost, "/catalog/app-stores", map[string]string{"url": fake.server.URL + "/nothing.json", "organization_id": "org-1"}, nil); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("add a non-store: %d", rr.Code)
	}
	if rr := env.send(http.MethodPost, "/catalog/app-stores", map[string]string{"url": "ftp://x", "organization_id": "org-1"}, nil); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("add a bad URL: %d", rr.Code)
	}
	if rr := env.send(http.MethodPost, "/catalog/app-stores", map[string]string{"url": fake.server.URL, "organization_id": "org-1"},
		map[string]string{"Origin": "https://evil.example"}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-site add: %d", rr.Code)
	}

	apps := env.storeApps(t)
	if len(apps) != 1 || apps[0].Newest != "1.0.0" || apps[0].InstalledVersion != "" || apps[0].UpdateAvailable {
		t.Fatalf("apps = %+v", apps)
	}
	if want := "/catalog/app-stores/" + info.ID + "/apps/com.example.echo/icon"; apps[0].Listing.Icon != want {
		t.Fatalf("icon = %q, want %q", apps[0].Listing.Icon, want)
	}

	// The icon is proxied with headers that keep an SVG inert.
	rr := env.send(http.MethodGet, apps[0].Listing.Icon+"?organization_id=org-1", nil, nil)
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/svg+xml" ||
		!strings.Contains(rr.Header().Get("Content-Security-Policy"), "sandbox") || rr.Body.String() != "<svg/>" {
		t.Fatalf("icon: %d %v %q", rr.Code, rr.Header(), rr.Body.String())
	}

	base := "/catalog/app-stores/" + info.ID + "/apps/com.example.echo/1.0.0"
	rr = env.send(http.MethodPost, base+"/inspect", map[string]string{"organization_id": "org-1"}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("inspect: %d %s", rr.Code, rr.Body.String())
	}
	if inspect := decodeJSON[AppInspectResponse](t, rr); !inspect.Installable {
		t.Fatalf("inspect = %+v", inspect)
	}
	rr = env.send(http.MethodPost, base+"/install", map[string]string{"organization_id": "org-1", "user_id": "user-1"}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	install, err := env.db.GetAppInstall("com.example.echo", "1.0.0")
	if err != nil || install.Source != appSourceStore || install.StoreID != info.ID || install.PackageSHA256 == "" {
		t.Fatalf("install = %+v, %v", install, err)
	}

	// A newer version shows as an update after a refresh.
	fake.publish(t, buildTestApp(t, testAppOptions{version: "1.1.0"}), "1.1.0")
	rr = env.send(http.MethodPost, "/catalog/app-stores/"+info.ID+"/refresh"+orgQuery, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rr.Code, rr.Body.String())
	}
	apps = env.storeApps(t)
	if apps[0].InstalledVersion != "1.0.0" || apps[0].Newest != "1.1.0" || !apps[0].UpdateAvailable {
		t.Fatalf("after refresh: %+v", apps[0])
	}
	installed := decodeJSON[[]AppInstallResponse](t, env.send(http.MethodGet, "/catalog/apps"+orgQuery, nil, nil))
	if len(installed) != 1 || installed[0].AvailableVersion != "1.1.0" || installed[0].Store == nil ||
		installed[0].Store.ID != info.ID || installed[0].Store.Name != "Test store" || installed[0].Yanked != nil {
		t.Fatalf("installed = %+v", installed)
	}

	// Withdrawing the installed version is reported, and a withdrawn
	// version can't be installed.
	fake.setVersion("com.example.echo", "1.0.0", func(v *appstore.CatalogVersion) { reason := "crashes"; v.Yanked = &reason })
	env.send(http.MethodPost, "/catalog/app-stores/"+info.ID+"/refresh"+orgQuery, nil, nil)
	apps = env.storeApps(t)
	if apps[0].InstalledYanked == nil || *apps[0].InstalledYanked != "crashes" {
		t.Fatalf("yanked = %+v", apps[0])
	}
	installed = decodeJSON[[]AppInstallResponse](t, env.send(http.MethodGet, "/catalog/apps"+orgQuery, nil, nil))
	if installed[0].Yanked == nil || *installed[0].Yanked != "crashes" {
		t.Fatalf("installed yanked = %+v", installed[0])
	}
	rr = env.send(http.MethodPost, "/catalog/app-stores/"+info.ID+"/apps/com.example.echo/1.0.0/inspect"+orgQuery, nil, nil)
	if inspect := decodeJSON[AppInspectResponse](t, rr); inspect.Installable {
		t.Fatal("a withdrawn version should not be installable")
	}
}

func TestAppStoreRefusesMismatchedPackages(t *testing.T) {
	env := newStoreTestEnv(t)
	fake := newFakeStore(t)
	// The catalog lists 2.0.0, but the package is 1.0.0.
	fake.publish(t, buildTestApp(t, testAppOptions{}), "2.0.0")
	fake.publish(t, buildTestApp(t, testAppOptions{id: "com.example.other"}), "1.0.0")
	fake.setVersion("com.example.other", "1.0.0", func(v *appstore.CatalogVersion) {
		v.SHA256 = strings.Repeat("0", 64)
	})
	info := env.addStore(t, fake.server.URL)

	for path, want := range map[string]string{
		"/apps/com.example.echo/2.0.0/install":  "the package is com.example.echo 1.0.0",
		"/apps/com.example.other/1.0.0/inspect": "sha256",
		"/apps/com.example.none/1.0.0/inspect":  "doesn't offer",
	} {
		rr := env.send(http.MethodPost, "/catalog/app-stores/"+info.ID+path, map[string]string{"organization_id": "org-1", "user_id": "u"}, nil)
		if rr.Code < 400 || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
	}
	if _, err := env.db.GetAppInstall("com.example.echo", "1.0.0"); err == nil {
		t.Error("a mismatched package was installed")
	}
	if rr := env.send(http.MethodPost, "/catalog/app-stores/"+info.ID+"/apps/com.example.echo/2.0.0/install"+orgQuery, nil,
		map[string]string{"Origin": "https://evil.example"}); rr.Code != http.StatusForbidden {
		t.Errorf("cross-site install: %d", rr.Code)
	}
	if rr := env.send(http.MethodGet, "/catalog/app-stores/"+info.ID+"/apps/com.example.echo/icon?organization_id=org-2", nil, nil); rr.Code != http.StatusNotFound {
		t.Errorf("another organization's store: %d", rr.Code)
	}
}

func TestDefaultStoresStayRemoved(t *testing.T) {
	fake := newFakeStore(t)
	t.Setenv(DefaultStoresEnv, fake.server.URL+", not a url")
	env := newStoreTestEnv(t)

	var stores []AppStoreInfo
	stores = decodeJSON[[]AppStoreInfo](t, env.send(http.MethodGet, "/catalog/app-stores"+orgQuery, nil, nil))
	if len(stores) != 1 || !stores[0].Default || stores[0].URL != fake.server.URL+"/rustic-store.json" {
		t.Fatalf("stores = %+v", stores)
	}
	if rr := env.send(http.MethodDelete, "/catalog/app-stores/"+stores[0].ID+orgQuery, nil, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", rr.Code, rr.Body.String())
	}
	stores = decodeJSON[[]AppStoreInfo](t, env.send(http.MethodGet, "/catalog/app-stores"+orgQuery, nil, nil))
	if len(stores) != 0 {
		t.Fatalf("a removed default came back: %+v", stores)
	}
	// Adding it again by hand restores it.
	env.addStore(t, fake.server.URL)
	stores = decodeJSON[[]AppStoreInfo](t, env.send(http.MethodGet, "/catalog/app-stores"+orgQuery, nil, nil))
	if len(stores) != 1 {
		t.Fatalf("stores after re-adding = %+v", stores)
	}
}

func TestDefaultStoresListTheirAppsOnTheFirstRequest(t *testing.T) {
	fake := newFakeStore(t)
	fake.publish(t, buildTestApp(t, testAppOptions{}), "1.0.0")
	t.Setenv(DefaultStoresEnv, fake.server.URL)
	env := newStoreTestEnv(t)

	// A new organization's first request adds the default store; Studio's
	// first run asks once, so the answer must already hold its apps.
	if apps := env.storeApps(t); len(apps) != 1 || apps[0].Newest != "1.0.0" {
		t.Fatalf("first listing = %+v", apps)
	}
}

func TestStoreAppsCarryCreationAndUpdateDates(t *testing.T) {
	env := newStoreTestEnv(t)
	fake := newFakeStore(t)
	fake.publish(t, buildTestApp(t, testAppOptions{}), "1.0.0")
	updated := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fake.mu.Lock()
	fake.catalog.Apps[0].Created, fake.catalog.Apps[0].UpdatedAt = "2026-03-10", &updated
	fake.mu.Unlock()
	fake.setVersion(fake.catalog.Apps[0].ID, "1.0.0", func(v *appstore.CatalogVersion) { v.UpdatedAt = &updated })
	env.addStore(t, fake.server.URL)

	apps := env.storeApps(t)
	if len(apps) != 1 || apps[0].Created != "2026-03-10" || apps[0].UpdatedAt == nil || !apps[0].UpdatedAt.Equal(updated) {
		t.Fatalf("apps = %+v", apps)
	}
	offer := apps[0].Stores[0]
	if offer.Created != "2026-03-10" || offer.Versions[0].UpdatedAt == nil || !offer.Versions[0].UpdatedAt.Equal(updated) {
		t.Fatalf("offer = %+v", offer)
	}
}

func TestAppStoreRefreshKeepsLastGoodCatalog(t *testing.T) {
	env := newStoreTestEnv(t)
	fake := newFakeStore(t)
	fake.publish(t, buildTestApp(t, testAppOptions{}), "1.0.0")
	info := env.addStore(t, fake.server.URL)

	fake.mu.Lock()
	fake.fail = true
	fake.mu.Unlock()
	// Everything is due when the interval is negative.
	env.server.refreshDueAppStores(context.Background(), -time.Hour)

	source, err := env.db.GetAppStoreSource("org-1", info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source.LastError, "500") || len(source.Catalog) == 0 {
		t.Fatalf("after a failed refresh: error %q, catalog %d bytes", source.LastError, len(source.Catalog))
	}
	if apps := env.storeApps(t); len(apps) != 1 {
		t.Fatalf("apps after a failed refresh = %+v", apps)
	}
	if source.LeaseOwner != "" {
		t.Error("the refresh lease wasn't released")
	}
}

func TestParseStoreWithoutCatalog(t *testing.T) {
	for _, raw := range []string{"", "null", " null\n"} {
		parsed := parseStore(store.AppStoreSource{URL: "https://example.com/rustic-store.json", Catalog: store.RawJSON(raw)})
		if parsed.catalog != nil || len(parsed.warnings) != 0 {
			t.Fatalf("catalog %q: got catalog %v, warnings %v", raw, parsed.catalog, parsed.warnings)
		}
	}
}

func TestAppStoreListsDependencies(t *testing.T) {
	env := newStoreTestEnv(t)
	fake := newFakeStore(t)
	sum := strings.Repeat("ab", 32)
	fake.catalog.Dependencies = []appstore.CatalogDependency{{
		ID: "com.example.search", DisplayName: "Search",
		Versions: []appstore.CatalogDependencyVersion{
			{Version: "1.1.0", ProvidedType: "x.Search", URL: "deps/b.rdep", SHA256: sum, Size: 10},
			{Version: "1.0.0", ProvidedType: "x.Search", URL: "deps/a.rdep", SHA256: sum, Size: 10},
		},
	}}
	env.addStore(t, fake.server.URL)
	if err := env.db.SaveDependencyImplementation(&store.DependencyImplementation{ID: "com.example.search", Version: "1.0.0", ProvidedType: "x.Search", Source: "builtin"}); err != nil {
		t.Fatal(err)
	}

	rr := env.send(http.MethodGet, "/catalog/app-stores/dependencies"+orgQuery, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var deps []StoreDependency
	if err := json.Unmarshal(rr.Body.Bytes(), &deps); err != nil {
		t.Fatal(err)
	}
	if len(deps) != 2 || deps[0].Version != "1.1.0" || deps[0].Added || !deps[1].Added || deps[0].DisplayName != "Search" || deps[1].DisplayName != "Search" {
		t.Fatalf("deps = %+v", deps)
	}
	if deps[0].Store.Name != "Test store" || deps[0].SignedBy == nil {
		t.Fatalf("store ref or signers missing: %+v", deps[0])
	}
}
