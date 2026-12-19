package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const testAppAgentClass = "test.apps.echo.EchoAgent"

type appTestEnv struct {
	db      store.Store
	mux     *http.ServeMux
	appsDir string
}

// newAppTestEnv sets up a store, the catalog routes and a Forge home whose
// host registry has hostRegistry entries.
func newAppTestEnv(t *testing.T, hostRegistry string) *appTestEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	appsDir := filepath.Join(home, "apps")
	t.Setenv("FORGE_APPS_DIR", appsDir)
	registryPath := filepath.Join(home, "agent-registry.yaml")
	if err := os.WriteFile(registryPath, []byte(hostRegistry), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORGE_AGENT_REGISTRY", registryPath)

	db, err := store.NewGormStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	mux := http.NewServeMux()
	RegisterCatalogRoutes(mux, db)
	return &appTestEnv{db: db, mux: mux, appsDir: appsDir}
}

const emptyHostRegistry = "entries: []\n"

type testAppOptions struct {
	id       string
	version  string
	pkg      string // the registry entry's package
	engines  map[string]string
	badSpec  bool
	noAgents bool
	registry string // replaces registry.yaml when set
	// serve gives the blueprint a gateway that takes requests, so the app
	// can run as a service.
	serve bool
	// properties are the blueprint spec's own properties.
	properties map[string]interface{}
}

func buildTestApp(t *testing.T, opts testAppOptions) *app.Package {
	t.Helper()
	if opts.id == "" {
		opts.id = "com.example.echo"
	}
	if opts.version == "" {
		opts.version = "1.0.0"
	}
	if opts.pkg == "" {
		opts.pkg = "example-echo"
	}
	spec := map[string]interface{}{
		"name":        "Echo",
		"description": "Echoes messages",
		"agents": []interface{}{
			map[string]interface{}{
				"id": "echo", "name": "Echo", "description": "Echoes", "class_name": testAppAgentClass,
			},
		},
	}
	if opts.serve {
		spec["gateway"] = map[string]interface{}{"enabled": true, "input_formats": []interface{}{"app.Request"}, "output_formats": []interface{}{}}
	}
	if opts.properties != nil {
		spec["properties"] = opts.properties
	}
	if opts.badSpec {
		// configuration_schema without configuration fails blueprint validation.
		spec["configuration_schema"] = map[string]interface{}{"type": "object"}
	}
	manifest := app.Manifest{
		Schema:    app.SchemaVersion,
		ID:        opts.id,
		Version:   opts.version,
		Publisher: "Example",
		Listing:   app.Listing{Name: "Echo", Tagline: "Says it back", Category: "Testing"},
		Engines:   opts.engines,
		Blueprint: app.BlueprintSection{Exposure: "private"},
	}
	blueprint := app.BlueprintDoc{
		Name: "Echo", Description: "Echoes messages", Version: opts.version, Exposure: "private",
		Tags: []string{"echo"}, StarterPrompts: []string{"Say hello"},
		AgentIcons: map[string]string{"Echo": "data:image/svg+xml;base64,PHN2Zy8+"},
		Spec:       spec,
	}
	extra := map[string][]byte{
		app.RegistryFile: []byte("entries:\n  - id: EchoAgent\n    class_name: " + testAppAgentClass +
			"\n    runtime: uvx\n    package: " + opts.pkg + "\n    network:\n      - api.example.com\n"),
		"assets/icon.svg": []byte("<svg/>"),
	}
	if opts.registry != "" {
		extra[app.RegistryFile] = []byte(opts.registry)
	}
	if !opts.noAgents {
		extra[app.AgentsFile] = []byte(`{"` + testAppAgentClass + `": {"qualified_class_name": "` + testAppAgentClass +
			`", "agent_name": "EchoAgent", "agent_props_schema": {"type": "object"}, "message_handlers": {}, "agent_dependencies": []}}`)
	}
	pkg, err := app.NewPackage(manifest, blueprint, extra)
	if err != nil {
		t.Fatalf("build test package: %v", err)
	}
	return pkg
}

func (env *appTestEnv) upload(t *testing.T, path string, pkg *app.Package, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", pkg.Manifest.PackageFileName())
	_, _ = part.Write(data)
	for k, v := range fields {
		_ = writer.WriteField(k, v)
	}
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func (env *appTestEnv) do(method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

var installFields = map[string]string{"user_id": "user-1", "organization_id": "org-1"}

// approvedInstallFields also approve the agent access an upgrade adds.
var approvedInstallFields = map[string]string{"user_id": "user-1", "organization_id": "org-1", "approve_access": "true"}

func decodeJSON[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	return out
}

func TestAppInspectReportsAgentsWithoutWriting(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})

	rr := env.upload(t, "/catalog/apps/inspect", pkg, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("inspect: %d %s", rr.Code, rr.Body.String())
	}
	resp := decodeJSON[AppInspectResponse](t, rr)
	if !resp.Installable || resp.AlreadyInstalled {
		t.Fatalf("expected installable, got %+v", resp)
	}
	if len(resp.Agents) != 1 || resp.Agents[0].Source != "app" || resp.Agents[0].Network[0] != "api.example.com" {
		t.Fatalf("unexpected agents: %+v", resp.Agents)
	}
	if _, err := os.Stat(env.appsDir); !os.IsNotExist(err) {
		t.Fatalf("inspect wrote to the apps folder: %v", err)
	}
}

func TestAppInstallListExportUninstall(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})

	rr := env.upload(t, "/catalog/apps", pkg, installFields)
	if rr.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	blueprintID := decodeJSON[AppInstallResult](t, rr).BlueprintID

	dir := filepath.Join(env.appsDir, "com.example.echo", "1.0.0")
	if _, err := os.Stat(filepath.Join(dir, applayers.MarkerFile)); err != nil {
		t.Fatalf("installed marker missing: %v", err)
	}
	reg, err := registry.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := reg.LookupFor(testAppAgentClass, &protocol.AppRef{ID: "com.example.echo", Version: "1.0.0"})
	if err != nil || entry.SourceApp != "com.example.echo@1.0.0" {
		t.Fatalf("registry layer not active: %+v %v", entry, err)
	}
	if _, err := reg.Lookup(testAppAgentClass); err == nil {
		t.Fatal("an app's entry is visible outside the app")
	}
	if _, err := env.db.GetAppAgentEntry("com.example.echo", "1.0.0", testAppAgentClass); err != nil {
		t.Fatalf("catalog agent not created: %v", err)
	}
	if _, err := env.db.GetAgentByClassName(testAppAgentClass); err == nil {
		t.Fatal("an app's agent went into the shared catalog")
	}
	bp, err := env.db.GetBlueprint(blueprintID)
	if err != nil {
		t.Fatal(err)
	}
	if bp.AuthorID != "user-1" || bp.Version != "1.0.0" || len(bp.StarterPrompts) != 1 {
		t.Fatalf("unexpected blueprint: %+v", bp)
	}
	icons, _ := env.db.GetBlueprintAgentIcons(blueprintID)
	if len(icons) != 1 {
		t.Fatalf("expected one agent icon, got %d", len(icons))
	}

	// Listing.
	rr = env.do(http.MethodGet, "/catalog/apps")
	apps := decodeJSON[[]AppInstallResponse](t, rr)
	if len(apps) != 1 || apps[0].Listing.Tagline != "Says it back" || apps[0].BlueprintID != blueprintID {
		t.Fatalf("unexpected list: %+v", apps)
	}

	// The same version again is a conflict, and inspect says it's installed.
	if rr = env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusConflict {
		t.Fatalf("duplicate install: %d %s", rr.Code, rr.Body.String())
	}
	inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	if !inspect.AlreadyInstalled || inspect.Installable || inspect.InstalledBlueprintID != blueprintID {
		t.Fatalf("inspect after install: %+v", inspect)
	}

	// Export gives back the installed package byte for byte.
	rr = env.do(http.MethodGet, "/catalog/blueprints/"+blueprintID+"/export")
	if rr.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rr.Code, rr.Body.String())
	}
	want, _ := pkg.Pack()
	if !bytes.Equal(rr.Body.Bytes(), want) {
		t.Fatalf("exported package differs from the installed one")
	}

	// Uninstall is refused while a guild uses the app.
	if err := env.db.CreateGuild(&store.GuildModel{ID: "guild-1", Name: "Echo", OrganizationID: "org-1", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.AddGuildToBlueprint(blueprintID, "guild-1"); err != nil {
		t.Fatal(err)
	}
	rr = env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0")
	if rr.Code != http.StatusConflict {
		t.Fatalf("uninstall with guild: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("refused uninstall touched the folder: %v", err)
	}
}

func TestAppUninstallRemovesEverything(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})
	rr := env.upload(t, "/catalog/apps", pkg, installFields)
	if rr.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	blueprintID := decodeJSON[AppInstallResult](t, rr).BlueprintID

	rr = env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0")
	if rr.Code != http.StatusNoContent {
		t.Fatalf("uninstall: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(env.appsDir, "com.example.echo")); !os.IsNotExist(err) {
		t.Fatalf("app folder left behind: %v", err)
	}
	if _, err := env.db.GetBlueprint(blueprintID); err != store.ErrNotFound {
		t.Fatalf("blueprint left behind: %v", err)
	}
	if _, err := env.db.GetAppAgentEntry("com.example.echo", "1.0.0", testAppAgentClass); err == nil {
		t.Fatalf("catalog agent left behind")
	}
	reg, err := registry.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.AppEntries(protocol.AppRef{ID: "com.example.echo", Version: "1.0.0"})[testAppAgentClass]; ok {
		t.Fatalf("registry entry still active")
	}
	if rr = env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0"); rr.Code != http.StatusNotFound {
		t.Fatalf("second uninstall: %d", rr.Code)
	}
}

func TestAppUninstallKeepsOtherAppsEntries(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	first := buildTestApp(t, testAppOptions{id: "com.example.first"})
	second := buildTestApp(t, testAppOptions{id: "com.example.second"})
	for _, pkg := range []*app.Package{first, second} {
		if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusCreated {
			t.Fatalf("install %s: %d %s", pkg.Manifest.ID, rr.Code, rr.Body.String())
		}
	}
	if rr := env.do(http.MethodDelete, "/catalog/apps/com.example.first/1.0.0"); rr.Code != http.StatusNoContent {
		t.Fatalf("uninstall: %d %s", rr.Code, rr.Body.String())
	}
	reg, err := registry.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if entry, err := reg.LookupFor(testAppAgentClass, &protocol.AppRef{ID: "com.example.second", Version: "1.0.0"}); err != nil || entry.SourceApp != "com.example.second@1.0.0" {
		t.Fatalf("the other app's entry was not kept: %+v %v", entry, err)
	}
	if _, err := reg.LookupFor(testAppAgentClass, &protocol.AppRef{ID: "com.example.first", Version: "1.0.0"}); err == nil {
		t.Fatal("the uninstalled app's entry is still found")
	}
	if _, err := env.db.GetAppAgentEntry("com.example.second", "1.0.0", testAppAgentClass); err != nil {
		t.Fatalf("catalog agent the second app uses was removed: %v", err)
	}
}

func TestAppInstallRefusesConflicts(t *testing.T) {
	// An app may run its own copy of a class the host also lists, but may
	// not replace a platform class.
	const platformClass = "rustic_ai.forge.agents.testing.EchoAgent"
	env := newAppTestEnv(t, "entries:\n  - id: EchoAgent\n    class_name: "+testAppAgentClass+"\n    runtime: uvx\n    package: host-echo\n")
	if inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", buildTestApp(t, testAppOptions{}), nil)); !inspect.Installable {
		t.Fatalf("an app's own class was refused: %+v", inspect)
	}
	pkg := buildTestApp(t, testAppOptions{registry: "entries:\n  - id: EchoAgent\n    class_name: " + testAppAgentClass +
		"\n    runtime: uvx\n    package: example-echo\n  - id: Platform\n    class_name: " + platformClass +
		"\n    runtime: uvx\n    package: example-echo\n"})

	inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	if inspect.Installable || len(inspect.Conflicts) != 1 || inspect.Conflicts[0].Name != platformClass {
		t.Fatalf("expected one conflict: %+v", inspect)
	}
	rr := env.upload(t, "/catalog/apps", pkg, installFields)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("install with conflict: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(env.appsDir); !os.IsNotExist(err) {
		t.Fatalf("refused install wrote to the apps folder: %v", err)
	}
}

func TestAppInstallRefusesIncompatibleForge(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{engines: map[string]string{app.EngineForge: ">=999.0.0"}})
	inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	if inspect.Installable || len(inspect.Engines) != 1 || inspect.Engines[0].OK {
		t.Fatalf("expected an incompatible engine: %+v", inspect)
	}
	if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAppInstallRollsBackOnFailure(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{badSpec: true})

	rr := env.upload(t, "/catalog/apps", pkg, installFields)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	if layers := applayers.Installed(); len(layers) != 0 {
		t.Fatalf("app layer left after rollback: %+v", layers)
	}
	if _, err := os.Stat(filepath.Join(env.appsDir, "com.example.echo")); !os.IsNotExist(err) {
		t.Fatalf("app folder left after rollback: %v", err)
	}
	if _, err := env.db.GetAppAgentEntry("com.example.echo", "1.0.0", testAppAgentClass); err == nil {
		t.Fatalf("catalog agent left after rollback")
	}
	if installs, _ := env.db.ListAppInstalls(); len(installs) != 0 {
		t.Fatalf("install record left after rollback")
	}
	if bps, _ := env.db.ListBlueprints(); len(bps) != 0 {
		t.Fatalf("blueprint left after rollback")
	}
}

func TestAppInstallRejectsGarbage(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", "bad.rustic")
	_, _ = part.Write([]byte("not a zip"))
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, "/catalog/apps", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("garbage upload: %d %s", rr.Code, rr.Body.String())
	}
}

func TestExportCatalogBlueprint(t *testing.T) {
	env := newAppTestEnv(t, "entries:\n  - id: HostAgent\n    class_name: rustic_ai.core.agents.testutils.host_agent.HostAgent\n    runtime: uvx\n    package: host-agent\n")
	if err := env.db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "rustic_ai.core.agents.testutils.host_agent.HostAgent", AgentName: "HostAgent",
		AgentPropsSchema: store.JSONB{"type": "object"}, MessageHandlers: store.JSONB{},
	}); err != nil {
		t.Fatal(err)
	}
	bp, err := env.db.CreateBlueprint(&store.Blueprint{
		Name: "My Local App", Description: "Made in Studio", Exposure: store.ExposurePrivate, AuthorID: "user-1",
		Version: "draft",
		Spec: store.JSONB{
			"name": "My Local App", "description": "Made in Studio",
			"agents": []any{map[string]any{"id": "a", "name": "A", "description": "A", "class_name": "rustic_ai.core.agents.testutils.host_agent.HostAgent"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	rr := env.do(http.MethodGet, "/catalog/blueprints/"+bp.ID+"/export")
	if rr.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Access-Control-Expose-Headers"); got != "Content-Disposition" {
		t.Fatalf("expose headers = %q", got)
	}
	if got := rr.Header().Get("Content-Disposition"); got != `attachment; filename="local.my-local-app-1.0.0.rustic"` {
		t.Fatalf("unexpected filename: %s", got)
	}
	pkg, err := app.Read(rr.Body.Bytes())
	if err != nil {
		t.Fatalf("exported package doesn't read back: %v", err)
	}
	if pkg.Manifest.ID != "local.my-local-app" || pkg.Manifest.Version != "1.0.0" {
		t.Fatalf("unexpected manifest: %+v", pkg.Manifest)
	}
	if pkg.File(app.RegistryFile) != nil {
		t.Fatalf("host registry entries must not be exported")
	}

	// The export installs on this host as a new app.
	if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install exported package: %d %s", rr.Code, rr.Body.String())
	}

	if rr := env.do(http.MethodGet, "/catalog/blueprints/missing/export"); rr.Code != http.StatusNotFound {
		t.Fatalf("missing blueprint export: %d", rr.Code)
	}
}

func TestTwoAppsWithDifferentEntriesForOneClassEachRunTheirOwn(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	first := buildTestApp(t, testAppOptions{id: "com.example.first", pkg: "echo-first==1.0.0"})
	second := buildTestApp(t, testAppOptions{id: "com.example.second", pkg: "echo-second==2.0.0"})
	for _, pkg := range []*app.Package{first, second} {
		if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusCreated {
			t.Fatalf("install %s: %d %s", pkg.Manifest.ID, rr.Code, rr.Body.String())
		}
	}
	reg, err := registry.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"com.example.first": "echo-first==1.0.0", "com.example.second": "echo-second==2.0.0"} {
		ref := &protocol.AppRef{ID: id, Version: "1.0.0"}
		entry, err := reg.LookupAgent(&protocol.AgentSpec{ClassName: testAppAgentClass, ForgeApp: ref})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if entry.Package != want || entry.SourceApp != id+"@1.0.0" {
			t.Fatalf("%s runs %+v, want its own entry (%s)", id, entry, want)
		}
		command := strings.Join(registry.ResolveCommand(entry, nil), " ")
		if !strings.Contains(command, "--with "+want) {
			t.Fatalf("%s's command %q doesn't install its own package", id, command)
		}
		row, err := env.db.GetAppAgentEntry(id, "1.0.0", testAppAgentClass)
		if err != nil || !strings.Contains(string(row.Entry), want) {
			t.Fatalf("%s's catalog entry: %+v %v", id, row, err)
		}
	}
}

func TestAppInstallRefusesSchemaOnePackages(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	data, err := buildTestApp(t, testAppOptions{}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	old := schemaOnePackage(t, data)
	for _, path := range []string{"/catalog/apps/inspect", "/catalog/apps"} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, _ := writer.CreateFormFile("file", "com.example.echo-1.0.0.rustic")
		_, _ = part.Write(old)
		for k, v := range installFields {
			_ = writer.WriteField(k, v)
		}
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, path, &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "schema 1") {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
	}
	if installs, _ := env.db.ListAppInstalls(); len(installs) != 0 {
		t.Fatalf("a schema 1 package was installed: %+v", installs)
	}
}

// schemaOnePackage rewrites a package's manifest to schema 1, as packages
// built before schema 2 have it.
func schemaOnePackage(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, file := range reader.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if file.Name == app.ManifestFile {
			var manifest map[string]interface{}
			if err := json.Unmarshal(content, &manifest); err != nil {
				t.Fatal(err)
			}
			manifest["schema"] = 1
			if content, err = json.MarshalIndent(manifest, "", "  "); err != nil {
				t.Fatal(err)
			}
		}
		w, err := writer.Create(file.Name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(content)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
