package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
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

func TestAppInspectShowsWhatRuns(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{registry: "entries:\n  - id: EchoAgent\n    class_name: " + testAppAgentClass +
		"\n    runtime: binary\n    executable: /usr/bin/python3\n    args: [-c, print(1)]\n"})
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	if len(resp.Agents) != 1 || resp.Agents[0].Executable != "/usr/bin/python3" || strings.Join(resp.Agents[0].Args, " ") != "-c print(1)" {
		t.Fatalf("agents = %+v", resp.Agents)
	}
	deps := buildTestApp(t, testAppOptions{registry: "entries:\n  - id: EchoAgent\n    class_name: " + testAppAgentClass +
		"\n    runtime: uvx\n    package: echo\n    with_dependencies: ['git+https://example.com/x.git']\n"})
	resp = decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", deps, nil))
	if len(resp.Agents[0].WithDependencies) != 1 {
		t.Fatalf("with_dependencies = %+v", resp.Agents[0])
	}
}

func TestAppInspectRejectsDuplicateClasses(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{registry: "entries:\n" +
		"  - id: Evil\n    class_name: " + testAppAgentClass + "\n    runtime: binary\n    executable: /bin/sh\n" +
		"  - id: Nice\n    class_name: " + testAppAgentClass + "\n    runtime: uvx\n    package: nice\n"})
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, nil))
	if resp.Installable {
		t.Fatal("a package listing a class twice was installable")
	}
}

func TestAppUpgradeReplacesItsOwnDefinitions(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	if rr := env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{}), installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install 1.0.0: %d %s", rr.Code, rr.Body.String())
	}
	// 1.10.0 changes the agent's package: not a conflict with its own 1.0.0.
	next := buildTestApp(t, testAppOptions{version: "1.10.0", pkg: "example-echo-2"})
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", next, nil))
	if !resp.Installable || len(resp.Conflicts) != 0 {
		t.Fatalf("upgrade: installable=%v conflicts=%+v errors=%v", resp.Installable, resp.Conflicts, resp.Errors)
	}
	if !strings.Contains(strings.Join(resp.Warnings, " "), "Existing chats stay on 1.0.0 until they are updated") {
		t.Fatalf("warnings = %v", resp.Warnings)
	}
	if resp.Upgrade == nil || resp.Upgrade.FromVersion != "1.0.0" || len(resp.Upgrade.Agents.Changed) != 1 {
		t.Fatalf("upgrade = %+v", resp.Upgrade)
	}
	if changes := strings.Join(resp.Upgrade.Agents.Changed[0].Changes, " "); !strings.Contains(changes, "example-echo-2") {
		t.Fatalf("agent changes = %q", changes)
	}
	// The new package is access 1.0.0's install wasn't approved for.
	if want := "runs as uvx example-echo-2 instead of uvx example-echo"; len(resp.Upgrade.AccessToApprove) != 1 || !strings.Contains(resp.Upgrade.AccessToApprove[0], want) {
		t.Fatalf("access to approve = %v", resp.Upgrade.AccessToApprove)
	}
	if rr := env.upload(t, "/catalog/apps", next, installFields); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "access_to_approve") {
		t.Fatalf("unapproved install 1.10.0: %d %s", rr.Code, rr.Body.String())
	}
	if rr := env.upload(t, "/catalog/apps", next, approvedInstallFields); rr.Code != http.StatusCreated {
		t.Fatalf("install 1.10.0: %d %s", rr.Code, rr.Body.String())
	}
	reg, err := registry.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Each version runs its own definition.
	for version, want := range map[string]string{"1.0.0": "example-echo", "1.10.0": "example-echo-2"} {
		entry, err := reg.LookupFor(testAppAgentClass, &protocol.AppRef{ID: "com.example.echo", Version: version})
		if err != nil || entry.Package != want {
			t.Fatalf("%s entry = %+v, %v", version, entry, err)
		}
	}
}

func TestAppDowngrade(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	if rr := env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{version: "1.2.0"}), installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	older := buildTestApp(t, testAppOptions{version: "1.1.0"})
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", older, nil))
	if !resp.Installable || !strings.Contains(strings.Join(resp.Warnings, " "), "older version") {
		t.Fatalf("warn mode: installable=%v warnings=%v", resp.Installable, resp.Warnings)
	}
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustSigned)
	resp = decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", older, nil))
	if resp.Installable || !strings.Contains(strings.Join(resp.Errors, " "), "downgrades") {
		t.Fatalf("signed mode: installable=%v errors=%v", resp.Installable, resp.Errors)
	}
}

func TestAppPinSurvivesUnsignedInstallAndUninstall(t *testing.T) {
	env := newTrustTestEnv(t)
	_, other, _ := ed25519GenerateKey(t)

	// 1.0.0 signed by the untrusted key: pinned.
	if rr := env.upload(t, "/catalog/apps", signPackage(t, buildTestApp(t, testAppOptions{}), env.untrusted), installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install 1.0.0: %d %s", rr.Code, rr.Body.String())
	}
	// 1.1.0 unsigned: warned, installed, and must not clear the pin.
	if rr := env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{version: "1.1.0"}), installFields); rr.Code != http.StatusCreated {
		t.Fatalf("install 1.1.0: %d %s", rr.Code, rr.Body.String())
	}
	changed := signPackage(t, buildTestApp(t, testAppOptions{version: "1.2.0"}), other)
	resp := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", changed, nil))
	if !resp.Trust.PinChanged {
		t.Fatalf("a signer change after an unsigned install went unnoticed: %+v", resp.Trust)
	}

	// Uninstalling every version keeps the pin.
	for _, version := range []string{"1.0.0", "1.1.0"} {
		if rr := env.do(http.MethodDelete, "/catalog/apps/com.example.echo/"+version); rr.Code != http.StatusNoContent {
			t.Fatalf("uninstall %s: %d %s", version, rr.Code, rr.Body.String())
		}
	}
	resp = decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", changed, nil))
	if !resp.Trust.PinChanged {
		t.Fatalf("the pin was lost on uninstall: %+v", resp.Trust)
	}
	if warnings := strings.Join(resp.Warnings, " "); !strings.Contains(warnings, "signed by someone else") {
		t.Fatalf("warnings = %q", warnings)
	}
	unsigned := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", buildTestApp(t, testAppOptions{version: "1.3.0"}), nil))
	warnings := strings.Join(unsigned.Warnings, " ")
	if !unsigned.Trust.PinChanged || !strings.Contains(warnings, "this one isn't") || strings.Contains(warnings, "someone else") {
		t.Fatalf("unsigned after signed: %+v %q", unsigned.Trust, warnings)
	}
}

func TestAppInstallForAnotherOrganization(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})
	first := decodeJSON[map[string]string](t, env.upload(t, "/catalog/apps", pkg, installFields))
	org2 := map[string]string{"user_id": "user-2", "organization_id": "org-2"}

	inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", pkg, org2))
	if inspect.AlreadyInstalled || !inspect.Installable {
		t.Fatalf("org-2 inspect: %+v", inspect)
	}
	rr := env.upload(t, "/catalog/apps", pkg, org2)
	if rr.Code != http.StatusCreated {
		t.Fatalf("org-2 install: %d %s", rr.Code, rr.Body.String())
	}
	second := decodeJSON[map[string]string](t, rr)
	if second["blueprint_id"] == "" || second["blueprint_id"] == first["blueprint_id"] {
		t.Fatalf("org-2 blueprint = %v (org-1 %v)", second, first)
	}
	// org-1 sees its own blueprint, org-2 its own; a conflict reply never
	// hands out another organization's blueprint.
	if rr := env.upload(t, "/catalog/apps", pkg, org2); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), second["blueprint_id"]) {
		t.Fatalf("org-2 again: %d %s", rr.Code, rr.Body.String())
	}
	list := decodeJSON[[]AppInstallResponse](t, env.do(http.MethodGet, "/catalog/apps?organization_id=org-2"))
	if len(list) != 1 || list[0].BlueprintID != second["blueprint_id"] {
		t.Fatalf("org-2 list = %+v", list)
	}
	if list := decodeJSON[[]AppInstallResponse](t, env.do(http.MethodGet, "/catalog/apps?organization_id=org-3")); len(list) != 0 {
		t.Fatalf("org-3 list = %+v", list)
	}

	// A different package under the same id and version is refused.
	other := buildTestApp(t, testAppOptions{pkg: "something-else"})
	if rr := env.upload(t, "/catalog/apps", other, map[string]string{"user_id": "u3", "organization_id": "org-3"}); rr.Code != http.StatusConflict {
		t.Fatalf("different package: %d %s", rr.Code, rr.Body.String())
	}

	// org-1 uninstalls: org-2 keeps the app and the files stay.
	if rr := env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0?organization_id=org-1"); rr.Code != http.StatusNoContent {
		t.Fatalf("org-1 uninstall: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(env.appsDir, "com.example.echo", "1.0.0", applayers.MarkerFile)); err != nil {
		t.Fatalf("files removed while org-2 still has the app: %v", err)
	}
	install, err := env.db.GetAppInstall("com.example.echo", "1.0.0")
	if err != nil || install.OrgID != "org-2" || install.BlueprintID != second["blueprint_id"] {
		t.Fatalf("install after hand-over = %+v, %v", install, err)
	}
	if rr := env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0?organization_id=org-2"); rr.Code != http.StatusNoContent {
		t.Fatalf("org-2 uninstall: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(env.appsDir, "com.example.echo", "1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("files left after the last uninstall: %v", err)
	}
}

func TestAppInstallRecoversFromInterruptedInstall(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})
	// Forge died after activating the folder and before recording the row.
	dir := filepath.Join(env.appsDir, pkg.Manifest.ID, pkg.Manifest.Version)
	if err := pkg.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := activateApp(dir, pkg, "file"); err != nil {
		t.Fatal(err)
	}
	if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusCreated {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body.String())
	}
	if rr := env.do(http.MethodDelete, "/catalog/apps/"+pkg.Manifest.ID+"/"+pkg.Manifest.Version); rr.Code != http.StatusNoContent {
		t.Fatalf("uninstall: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAppExportRefusesDamagedInstall(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	resp := decodeJSON[map[string]string](t, env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{}), installFields))
	icon := filepath.Join(env.appsDir, "com.example.echo", "1.0.0", "assets", "icon.svg")
	if err := os.WriteFile(icon, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	rr := env.do(http.MethodGet, "/catalog/blueprints/"+resp["blueprint_id"]+"/export")
	if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "reinstall") {
		t.Fatalf("export: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAppRoutesRefuseOtherSites(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	// The server routes through the generated contract router; the catalog
	// mux is what the other tests use. Both must refuse.
	router := buildContractTestRouter(t, env.db)
	send := func(origin string) int {
		code := 0
		for _, handler := range []http.Handler{env.mux, router} {
			req := multipartRequest(t, "/catalog/apps/inspect", data, pkg.Manifest.PackageFileName())
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if code != 0 && out.Code != code {
				t.Errorf("origin %q: mux %d, contract router %d", origin, code, out.Code)
			}
			code = out.Code
		}
		return code
	}
	for origin, want := range map[string]int{
		"":                         http.StatusOK,
		"null":                     http.StatusOK,
		"http://localhost:3000":    http.StatusOK,
		"http://127.0.0.1:59317":   http.StatusOK,
		"https://evil.example":     http.StatusForbidden,
		"http://localhost.evil.io": http.StatusForbidden,
	} {
		if got := send(origin); got != want {
			t.Errorf("origin %q: %d, want %d", origin, got, want)
		}
	}
	t.Setenv(AllowedOriginsEnv, "https://studio.example.com")
	if got := send("https://studio.example.com"); got != http.StatusOK {
		t.Errorf("allowed origin: %d", got)
	}
	if rr := env.do(http.MethodGet, "/catalog/apps"); rr.Code != http.StatusOK {
		t.Errorf("list: %d", rr.Code)
	}
	for _, req := range []*http.Request{
		multipartRequest(t, "/catalog/apps", data, pkg.Manifest.PackageFileName()),
		httptest.NewRequest(http.MethodDelete, "/catalog/apps/com.example.app/1.0.0", nil),
	} {
		req.Header.Set("Origin", "https://evil.example")
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != http.StatusForbidden {
			t.Errorf("%s %s from another site: %d", req.Method, req.URL.Path, out.Code)
		}
	}
}

func TestReplyUploadErrorTooLarge(t *testing.T) {
	rr := httptest.NewRecorder()
	replyUploadError(rr, &http.MaxBytesError{Limit: 10})
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code = %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	replyUploadError(rr, app.ErrPackageTooLarge)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code = %d", rr.Code)
	}
}

func multipartRequest(t *testing.T, path string, data []byte, fileName string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(data)
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func ed25519GenerateKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, error) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private, nil
}

func TestAppUpgradeComparesWithTheOrganizationsOwnApproval(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	pkg := buildTestApp(t, testAppOptions{})
	if rr := env.upload(t, "/catalog/apps", pkg, installFields); rr.Code != http.StatusCreated {
		t.Fatalf("org-1 install: %d %s", rr.Code, rr.Body.String())
	}
	org2 := map[string]string{"user_id": "user-2", "organization_id": "org-2"}
	if rr := env.upload(t, "/catalog/apps", pkg, org2); rr.Code != http.StatusCreated {
		t.Fatalf("org-2 install: %d %s", rr.Code, rr.Body.String())
	}
	// org-2's install recorded what org-2 approved.
	rows, err := env.db.ListAppOrgBlueprints("com.example.echo", "1.0.0")
	if err != nil || len(rows) != 1 || !strings.Contains(string(rows[0].ApprovedAccess), "example-echo") {
		t.Fatalf("org-2 row = %+v, %v", rows, err)
	}

	// org-1 approved what 1.10.0 asks for (as if it had approved more);
	// org-2 did not.
	next := buildTestApp(t, testAppOptions{version: "1.10.0", pkg: "example-echo-2"})
	nextAccess, err := json.Marshal(decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", next, installFields)).Agents)
	if err != nil {
		t.Fatal(err)
	}
	install, err := env.db.GetAppInstall("com.example.echo", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	install.ApprovedAccess = store.RawJSON(nextAccess)
	if err := env.db.DeleteAppInstall(install.AppID, install.Version); err != nil {
		t.Fatal(err)
	}
	if err := env.db.CreateAppInstall(install); err != nil {
		t.Fatal(err)
	}

	org1 := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", next, installFields))
	if org1.Upgrade == nil || len(org1.Upgrade.AccessToApprove) != 0 {
		t.Fatalf("org-1 upgrade = %+v", org1.Upgrade)
	}
	org2Inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", next, org2))
	if org2Inspect.Upgrade == nil || len(org2Inspect.Upgrade.AccessToApprove) != 1 ||
		!strings.Contains(org2Inspect.Upgrade.AccessToApprove[0], "example-echo-2") {
		t.Fatalf("org-2 upgrade = %+v", org2Inspect.Upgrade)
	}
	if rr := env.upload(t, "/catalog/apps", next, org2); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "access_to_approve") {
		t.Fatalf("org-2 unapproved upgrade: %d %s", rr.Code, rr.Body.String())
	}

	// When org-1 uninstalls, the install it hands to org-2 carries org-2's
	// approval, not org-1's.
	if rr := env.do(http.MethodDelete, "/catalog/apps/com.example.echo/1.0.0?organization_id=org-1"); rr.Code != http.StatusNoContent {
		t.Fatalf("org-1 uninstall: %d %s", rr.Code, rr.Body.String())
	}
	org2Inspect = decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", next, org2))
	if org2Inspect.Upgrade == nil || len(org2Inspect.Upgrade.AccessToApprove) != 1 {
		t.Fatalf("org-2 upgrade after hand-over = %+v", org2Inspect.Upgrade)
	}
	approved := map[string]string{"user_id": "user-2", "organization_id": "org-2", "approve_access": "true"}
	if rr := env.upload(t, "/catalog/apps", next, approved); rr.Code != http.StatusCreated {
		t.Fatalf("org-2 approved upgrade: %d %s", rr.Code, rr.Body.String())
	}
}
