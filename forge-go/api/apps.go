package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// maxAppUploadBytes bounds a multipart package upload: the package limit plus
// room for the form fields.
const maxAppUploadBytes = app.MaxPackageBytes + 1<<20

// AppEngineCheck is one engines entry in an app manifest checked against the
// running version. Forge checks only its own engine; Checked is false for the
// others, which the client checks.
type AppEngineCheck struct {
	Engine   string `json:"engine"`
	Required string `json:"required"`
	Running  string `json:"running,omitempty"`
	Checked  bool   `json:"checked"`
	OK       bool   `json:"ok"`
	Message  string `json:"message,omitempty"`
}

// AppAgentInfo is an agent class an app launches and what it may reach.
type AppAgentInfo struct {
	ClassName  string                          `json:"class_name"`
	Source     string                          `json:"source"` // "app", "host" or "shared"
	Runtime    string                          `json:"runtime,omitempty"`
	Package    string                          `json:"package,omitempty"`
	Image      string                          `json:"image,omitempty"`
	Network    []string                        `json:"network"`
	Filesystem []registry.FilesystemPermission `json:"filesystem"`
}

// AppInspectResponse is what installing a package would do, without doing it.
type AppInspectResponse struct {
	Manifest app.Manifest `json:"manifest"`
	// Icon is the app icon as a data URI, from the package's blueprint.
	Icon                 string              `json:"icon,omitempty"`
	Installable          bool                `json:"installable"`
	AlreadyInstalled     bool                `json:"already_installed"`
	InstalledBlueprintID string              `json:"installed_blueprint_id,omitempty"`
	Engines              []AppEngineCheck    `json:"engines"`
	Requirements         []LaunchRequirement `json:"requirements"`
	Agents               []AppAgentInfo      `json:"agents"`
	Conflicts            []app.Conflict      `json:"conflicts"`
	Errors               []string            `json:"errors"`
	Warnings             []string            `json:"warnings"`
	// Trust says who signed the package and whether to believe them.
	Trust signing.TrustResult `json:"trust"`
	// TrustMode is the app trust policy the server applied.
	TrustMode string `json:"trust_mode"`
	// Software summarises the package's SBOM; nil when it has none.
	Software *app.SBOMSummary `json:"software,omitempty"`
	// Vulnerabilities are known advisories for the SBOM's Python packages,
	// from OSV. Informational only; nil when the package has no SBOM.
	Vulnerabilities *app.VulnerabilityReport `json:"vulnerabilities,omitempty"`
}

// AppSigner is who signed an installed app, as recorded at install.
type AppSigner struct {
	Type        string `json:"type"`
	Display     string `json:"display,omitempty"`
	TrustStatus string `json:"trust_status,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
}

// AppInstallResponse describes an installed app.
type AppInstallResponse struct {
	AppID       string      `json:"app_id"`
	Version     string      `json:"version"`
	BlueprintID string      `json:"blueprint_id"`
	Source      string      `json:"source"`
	InstalledAt time.Time   `json:"installed_at"`
	Listing     app.Listing `json:"listing"`
	GuildCount  int64       `json:"guild_count"`
	// Signer is nil for unsigned installs.
	Signer *AppSigner `json:"signer,omitempty"`
}

func (s *Server) registerAppRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /catalog/apps/inspect", s.handleInspectApp())
	mux.HandleFunc("POST /catalog/apps", s.handleInstallApp())
	mux.HandleFunc("GET /catalog/apps", s.handleListApps())
	mux.HandleFunc("DELETE /catalog/apps/{app_id}/{version}", s.handleUninstallApp())
	mux.HandleFunc("GET /catalog/blueprints/{id}/export", s.handleExportBlueprint())
}

// readAppUpload reads the "file" part of a multipart upload as a package.
func readAppUpload(w http.ResponseWriter, r *http.Request) (*app.Package, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAppUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return nil, fmt.Errorf("expected a multipart form with a package in the file field: %w", err)
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		return nil, errors.New("file is required")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, app.MaxPackageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read package: %w", err)
	}
	return app.Read(data)
}

// appHost is the configuration packages are checked against: the host
// registry and the profiles from the dependency config and installed apps.
// Registry entries come from a fresh load, so runtime injections don't make
// an identical entry look different.
func appHost() (*app.Host, []string) {
	paths := []string{dependencyConfigPath()}
	for _, file := range applayers.Files(applayers.ProfilesFile) {
		paths = append(paths, file.Path)
	}
	host, warnings := app.LoadHost("", paths...)
	reg, err := registry.Load("", nil)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("agent registry not loaded: %v", err))
		return host, warnings
	}
	host.Registry = reg.Entries()
	return host, warnings
}

// appProfilesOnly returns the profiles installed apps add, for export.
func appProfilesOnly() map[string]app.Profile {
	profiles := map[string]app.Profile{}
	for _, file := range applayers.Files(applayers.ProfilesFile) {
		data, err := os.ReadFile(file.Path)
		if err != nil {
			continue
		}
		parsed, err := app.ParseProfiles(data)
		if err != nil {
			continue
		}
		for key, profile := range parsed {
			if _, exists := profiles[key]; !exists {
				profiles[key] = profile
			}
		}
	}
	return profiles
}

// installIdentity picks the user and organization that own an installed
// blueprint: the form's user_id and organization_id, else the local identity.
func (s *Server) installIdentity(r *http.Request) (userID, orgID string) {
	userID = strings.TrimSpace(r.FormValue("user_id"))
	orgID = strings.TrimSpace(r.FormValue("organization_id"))
	if s.localUI != nil {
		if userID == "" {
			userID = s.localUI.user.ID
		}
		if orgID == "" {
			orgID = s.localUI.org.ID
		}
	}
	return userID, orgID
}

// installedPin returns the signer pinned by the most recent install of appID.
func (s *Server) installedPin(appID string) (*signing.Pin, error) {
	installs, err := s.store.ListAppInstalls()
	if err != nil {
		return nil, err
	}
	var latest *store.AppInstall
	for i := range installs {
		if installs[i].AppID != appID {
			continue
		}
		if latest == nil || installs[i].InstalledAt.After(latest.InstalledAt) {
			latest = &installs[i]
		}
	}
	if latest == nil {
		return nil, nil
	}
	// An unsigned install pins nothing.
	if latest.SignerIdentity == "" {
		return nil, nil
	}
	return &signing.Pin{Type: latest.SignerType, Identity: latest.SignerIdentity}, nil
}

// packageTrust verifies a package's signatures and decides trust.
func (s *Server) packageTrust(ctx context.Context, pkg *app.Package) (signing.TrustResult, []string, error) {
	var warnings []string
	evaluator, err := signing.NewEvaluator()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("The trusted publishers file couldn't be read, so no publisher is trusted: %v", err))
		evaluator = &signing.Evaluator{Store: &signing.TrustStore{}}
	}
	manifest, err := pkg.ManifestJSON()
	if err != nil {
		return signing.TrustResult{}, warnings, err
	}
	signatures := map[string][]byte{}
	for _, name := range pkg.SignatureNames() {
		signatures[name] = pkg.Signature(name)
	}
	pin, err := s.installedPin(pkg.Manifest.ID)
	if err != nil {
		return signing.TrustResult{}, warnings, err
	}
	result := evaluator.Evaluate(ctx, pkg.Manifest.ID, manifest, signatures, pin)
	for _, checked := range result.Signatures {
		if checked.Unknown {
			warnings = append(warnings, fmt.Sprintf("%s has a signature type this Forge doesn't know (%s); it was ignored.", checked.File, checked.Type))
		}
	}
	return result, warnings, nil
}

func (s *Server) inspectPackage(ctx context.Context, pkg *app.Package, orgID, source string) (AppInspectResponse, error) {
	host, warnings := appHost()
	report := app.Check(pkg, host)
	resp := AppInspectResponse{
		Manifest:     pkg.Manifest,
		Icon:         pkg.Blueprint.Icon,
		Engines:      []AppEngineCheck{},
		Requirements: []LaunchRequirement{},
		Agents:       []AppAgentInfo{},
		Conflicts:    report.Conflicts,
		Errors:       report.Errors,
		Warnings:     append(warnings, report.Warnings...),
	}

	engines := make([]string, 0, len(pkg.Manifest.Engines))
	for engine := range pkg.Manifest.Engines {
		engines = append(engines, engine)
	}
	sort.Strings(engines)
	compatible := true
	for _, engine := range engines {
		check := AppEngineCheck{Engine: engine, Required: pkg.Manifest.Engines[engine]}
		if engine == app.EngineForge {
			check.Checked = true
			check.Running = version.Version
			if err := pkg.Manifest.CheckEngine(engine, version.Version); err != nil {
				check.Message = err.Error()
				compatible = false
			} else {
				check.OK = true
			}
		}
		resp.Engines = append(resp.Engines, check)
	}

	for _, secret := range report.Requirements.Secrets {
		requirement := &LaunchRequirement{
			ID: opaqueRequirementID("secret", secret.Key), Kind: "secret", Label: secret.Label,
			Optional: isOptional(secret.Optional), Scopes: []string{}, Sources: []CredentialRequirementSource{}, secretKey: secret.Key,
		}
		if err := s.setRequirementStatus(requirement, orgID); err != nil {
			return resp, err
		}
		resp.Requirements = append(resp.Requirements, *requirement)
	}
	for _, need := range report.Requirements.OAuth {
		scopes := append([]string{}, need.Scopes...)
		sort.Strings(scopes)
		requirement := &LaunchRequirement{
			ID: opaqueRequirementID("oauth", need.Provider), Kind: "oauth", Label: need.Label,
			Optional: isOptional(need.Optional), Scopes: scopes, Sources: []CredentialRequirementSource{}, provider: need.Provider,
		}
		if err := s.setRequirementStatus(requirement, orgID); err != nil {
			return resp, err
		}
		resp.Requirements = append(resp.Requirements, *requirement)
	}

	appEntries := map[string]registry.AgentRegistryEntry{}
	if entries, err := pkg.RegistryEntries(); err == nil {
		for _, entry := range entries {
			appEntries[entry.ClassName] = entry
		}
	}
	shared := map[string]bool{}
	for _, className := range report.SharedAgents {
		shared[className] = true
	}
	for _, className := range app.SpecAgentClasses(pkg.Blueprint.Spec) {
		info := AppAgentInfo{ClassName: className, Network: []string{}, Filesystem: []registry.FilesystemPermission{}}
		entry, fromApp := appEntries[className]
		switch {
		case fromApp && shared[className]:
			info.Source = "shared"
		case fromApp:
			info.Source = "app"
		default:
			entry = host.Registry[className]
			info.Source = "host"
		}
		info.Runtime = string(entry.Runtime)
		info.Package = entry.Package
		info.Image = entry.Image
		if entry.Network != nil {
			info.Network = entry.Network
		}
		if entry.Filesystem != nil {
			info.Filesystem = entry.Filesystem
		}
		resp.Agents = append(resp.Agents, info)
	}

	if existing, err := s.store.GetAppInstall(pkg.Manifest.ID, pkg.Manifest.Version); err == nil {
		resp.AlreadyInstalled = true
		resp.InstalledBlueprintID = existing.BlueprintID
	} else if !errors.Is(err, store.ErrNotFound) {
		return resp, err
	}

	trust, trustWarnings, err := s.packageTrust(ctx, pkg)
	if err != nil {
		return resp, err
	}
	resp.Trust = trust
	resp.TrustMode = registry.AppTrustMode()
	resp.Warnings = append(resp.Warnings, trustWarnings...)
	trusted := true
	if err := signing.CheckPolicy(resp.TrustMode, trust, source == "bundled"); err != nil {
		resp.Errors = append(resp.Errors, err.Error())
		trusted = false
	} else if trust.PinChanged {
		resp.Warnings = append(resp.Warnings, "This version is signed by someone else than the installed version.")
	}

	if bom, err := pkg.ReadSBOM(); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("The package's SBOM couldn't be read: %v", err))
	} else if bom != nil {
		resp.Software = app.SummarizeSBOM(bom)
		if app.OSVCheckEnabled() {
			resp.Vulnerabilities = app.NewOSVClient().Check(ctx, app.PackageURLs(bom))
		} else {
			resp.Vulnerabilities = &app.VulnerabilityReport{Status: app.VulnStatusOff, Counts: map[string]int{}, Items: []app.Vulnerability{}}
		}
	}

	resp.Installable = report.OK() && compatible && trusted && !resp.AlreadyInstalled
	return resp, nil
}

func (s *Server) handleInspectApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pkg, err := readAppUpload(w, r)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		_, orgID := s.installIdentity(r)
		resp, err := s.inspectPackage(r.Context(), pkg, orgID, strings.TrimSpace(r.FormValue("source")))
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

// installRollback undoes the steps of an install that already ran.
type installRollback struct {
	s             *Server
	dir           string
	createdAgents []string
	blueprintID   string
}

func (rb *installRollback) run() {
	if rb.blueprintID != "" {
		if err := rb.s.store.DeleteBlueprint(rb.blueprintID); err != nil {
			slog.Warn("app install rollback: delete blueprint", "blueprint_id", rb.blueprintID, "error", err)
		}
	}
	for _, className := range rb.createdAgents {
		if err := rb.s.store.DeleteCatalogAgent(className); err != nil {
			slog.Warn("app install rollback: delete catalog agent", "class_name", className, "error", err)
		}
	}
	if rb.dir != "" {
		if err := os.RemoveAll(rb.dir); err != nil {
			slog.Warn("app install rollback: remove app folder", "dir", rb.dir, "error", err)
		}
		rb.s.reloadAppLayers()
	}
}

func (s *Server) reloadAppLayers() {
	if s.credentialRegistry == nil {
		return
	}
	if err := s.credentialRegistry.Reload(); err != nil {
		slog.Warn("reload agent registry after app change", "error", err)
	}
}

func randomSuffix() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// unpackApp writes a package into the apps folder. It unpacks into a hidden
// folder and renames it into place, so a half-written app is never active.
func unpackApp(pkg *app.Package, source string) (string, error) {
	appDir := filepath.Join(applayers.Root(), pkg.Manifest.ID)
	dir := filepath.Join(appDir, pkg.Manifest.Version)
	if _, err := os.Stat(filepath.Join(dir, applayers.MarkerFile)); err == nil {
		return "", fmt.Errorf("%s %s is already on disk", pkg.Manifest.ID, pkg.Manifest.Version)
	}
	// A folder without the marker is left from a failed install.
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	tmp := filepath.Join(appDir, ".install-"+pkg.Manifest.Version+"-"+randomSuffix())
	if err := pkg.WriteDir(tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	marker, _ := json.MarshalIndent(map[string]interface{}{
		"app_id": pkg.Manifest.ID, "version": pkg.Manifest.Version,
		"source": source, "installed_at": time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, applayers.MarkerFile), marker, 0o644); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return dir, nil
}

// registerPackageAgents adds the package's catalog agent entries that the
// catalog doesn't have yet, and returns the classes it added.
func (s *Server) registerPackageAgents(pkg *app.Package) ([]string, error) {
	agents, err := pkg.CatalogAgents()
	if err != nil {
		return nil, err
	}
	classes := make([]string, 0, len(agents))
	for className := range agents {
		classes = append(classes, className)
	}
	sort.Strings(classes)
	var created []string
	for _, className := range classes {
		if _, err := s.store.GetAgentByClassName(className); err == nil {
			continue
		}
		var req struct {
			QualifiedClassName string                 `json:"qualified_class_name"`
			AgentName          string                 `json:"agent_name"`
			AgentDoc           *string                `json:"agent_doc"`
			AgentPropsSchema   map[string]interface{} `json:"agent_props_schema"`
			MessageHandlers    map[string]interface{} `json:"message_handlers"`
			AgentDependencies  []AgentDependencyEntry `json:"agent_dependencies"`
		}
		if err := json.Unmarshal(agents[className], &req); err != nil {
			return created, fmt.Errorf("agents.json %s: %w", className, err)
		}
		if req.QualifiedClassName == "" {
			req.QualifiedClassName = className
		}
		if req.QualifiedClassName != className {
			return created, fmt.Errorf("agents.json %s: qualified_class_name is %s", className, req.QualifiedClassName)
		}
		if req.AgentName == "" {
			req.AgentName = className[strings.LastIndex(className, ".")+1:]
		}
		if req.AgentPropsSchema == nil {
			req.AgentPropsSchema = map[string]interface{}{}
		}
		if req.MessageHandlers == nil {
			req.MessageHandlers = map[string]interface{}{}
		}
		deps := map[string]interface{}{}
		for _, dep := range req.AgentDependencies {
			if dep.DependencyKey == "" {
				return created, fmt.Errorf("agents.json %s: agent_dependencies[].dependency_key required", className)
			}
			deps[dep.DependencyKey] = dep
		}
		entry := &store.CatalogAgentEntry{
			QualifiedClassName: className,
			AgentName:          req.AgentName,
			AgentDoc:           req.AgentDoc,
			AgentPropsSchema:   req.AgentPropsSchema,
			MessageHandlers:    req.MessageHandlers,
			AgentDependencies:  deps,
		}
		if err := s.store.RegisterAgent(entry); err != nil {
			return created, fmt.Errorf("register catalog agent %s: %w", className, err)
		}
		created = append(created, className)
	}
	return created, nil
}

// createPackageBlueprint creates the catalog blueprint for a package, the
// same way POST /catalog/blueprints does, plus its agent icons.
func (s *Server) createPackageBlueprint(pkg *app.Package, userID, orgID string) (string, error) {
	doc := pkg.Blueprint
	if err := validateBlueprintSpecForCreate(doc.Spec, s.store); err != nil {
		return "", fmt.Errorf("blueprint: %w", err)
	}
	tags, err := s.store.CreateOrGetTags(doc.Tags)
	if err != nil {
		return "", fmt.Errorf("tags: %w", err)
	}
	var commands []store.BlueprintCommand
	for _, command := range doc.Commands {
		commands = append(commands, store.BlueprintCommand{Command: command})
	}
	var prompts []store.BlueprintStarterPrompt
	for _, prompt := range doc.StarterPrompts {
		prompts = append(prompts, store.BlueprintStarterPrompt{Prompt: prompt})
	}
	exposure := store.BlueprintExposure(doc.Exposure)
	if exposure == "" {
		exposure = store.ExposurePrivate
	}
	var categoryID *string
	if name := firstNonBlank(doc.CategoryName, pkg.Manifest.Listing.Category); name != "" {
		categories, err := s.store.ListCategories()
		if err != nil {
			return "", fmt.Errorf("categories: %w", err)
		}
		for i := range categories {
			if strings.EqualFold(categories[i].Name, name) {
				categoryID = &categories[i].ID
				break
			}
		}
	}
	var org *string
	if orgID != "" {
		org = &orgID
	}
	var icon, intro *string
	if doc.Icon != "" {
		icon = &doc.Icon
	}
	if doc.IntroMsg != "" {
		intro = &doc.IntroMsg
	}
	bp := &store.Blueprint{
		Name:           firstNonBlank(doc.Name, pkg.Manifest.Listing.Name),
		Description:    firstNonBlank(doc.Description, pkg.Manifest.Listing.ShortDescription, pkg.Manifest.Listing.Tagline),
		Exposure:       exposure,
		AuthorID:       userID,
		OrganizationID: org,
		CategoryID:     categoryID,
		Version:        pkg.Manifest.Version,
		Icon:           icon,
		IntroMsg:       intro,
		Spec:           store.JSONB(doc.Spec),
		Tags:           tags,
		Commands:       commands,
		StarterPrompts: prompts,
	}
	created, err := s.store.CreateBlueprint(bp)
	if err != nil {
		return "", fmt.Errorf("create blueprint: %w", err)
	}
	if len(doc.AgentIcons) > 0 {
		names := make([]string, 0, len(doc.AgentIcons))
		for name := range doc.AgentIcons {
			names = append(names, name)
		}
		sort.Strings(names)
		icons := make([]store.BlueprintAgentIcon, 0, len(names))
		for _, name := range names {
			icons = append(icons, store.BlueprintAgentIcon{AgentName: name, Icon: doc.AgentIcons[name]})
		}
		if err := s.store.UpsertBlueprintAgentIcons(created.ID, icons); err != nil {
			return created.ID, fmt.Errorf("agent icons: %w", err)
		}
	}
	return created.ID, nil
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func manifestJSONB(manifest app.Manifest) (store.JSONB, error) {
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	var out store.JSONB
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleInstallApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pkg, err := readAppUpload(w, r)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		userID, orgID := s.installIdentity(r)
		if userID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "user_id is required when Forge has no local identity")
			return
		}
		source := strings.TrimSpace(r.FormValue("source"))
		if source == "" {
			source = "file"
		}

		inspection, err := s.inspectPackage(r.Context(), pkg, orgID, source)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if inspection.AlreadyInstalled {
			ReplyJSON(w, http.StatusConflict, map[string]interface{}{
				"detail":       fmt.Sprintf("%s %s is already installed", pkg.Manifest.ID, pkg.Manifest.Version),
				"blueprint_id": inspection.InstalledBlueprintID,
			})
			return
		}
		if !inspection.Installable {
			ReplyJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
				"detail":     "the app can't be installed",
				"inspection": inspection,
			})
			return
		}

		manifest, err := manifestJSONB(pkg.Manifest)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		rollback := &installRollback{s: s}
		fail := func(status int, err error) {
			rollback.run()
			ReplyError(w, status, err.Error())
		}

		dir, err := unpackApp(pkg, source)
		if err != nil {
			fail(http.StatusInternalServerError, fmt.Errorf("unpack app: %w", err))
			return
		}
		rollback.dir = dir
		s.reloadAppLayers()

		created, err := s.registerPackageAgents(pkg)
		rollback.createdAgents = created
		if err != nil {
			fail(http.StatusUnprocessableEntity, err)
			return
		}

		blueprintID, err := s.createPackageBlueprint(pkg, userID, orgID)
		rollback.blueprintID = blueprintID
		if err != nil {
			fail(http.StatusUnprocessableEntity, err)
			return
		}

		install := &store.AppInstall{
			AppID:               pkg.Manifest.ID,
			Version:             pkg.Manifest.Version,
			BlueprintID:         blueprintID,
			Manifest:            manifest,
			Source:              source,
			CreatedAgentClasses: store.JSONBStringList(created),
			TrustStatus:         inspection.Trust.Status,
			Publisher:           inspection.Trust.Publisher,
		}
		if signer := inspection.Trust.Signer; signer != nil {
			install.SignerType, install.SignerIdentity, install.SignerDisplay = signer.Type, signer.Identity, signer.Display
		}
		if err := s.store.CreateAppInstall(install); err != nil {
			fail(http.StatusInternalServerError, fmt.Errorf("record install: %w", err))
			return
		}

		ReplyJSON(w, http.StatusCreated, map[string]string{
			"app_id":       install.AppID,
			"version":      install.Version,
			"blueprint_id": blueprintID,
		})
	}
}

func installSigner(install store.AppInstall) *AppSigner {
	if install.SignerType == "" {
		return nil
	}
	return &AppSigner{Type: install.SignerType, Display: install.SignerDisplay, TrustStatus: install.TrustStatus, Publisher: install.Publisher}
}

func listingFromManifest(manifest store.JSONB) app.Listing {
	var listing app.Listing
	raw, ok := manifest["listing"]
	if !ok {
		return listing
	}
	data, err := json.Marshal(raw)
	if err == nil {
		_ = json.Unmarshal(data, &listing)
	}
	return listing
}

func (s *Server) handleListApps() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		installs, err := s.store.ListAppInstalls()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]AppInstallResponse, 0, len(installs))
		for _, install := range installs {
			count, err := s.store.CountGuildsForBlueprint(install.BlueprintID)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
			resp = append(resp, AppInstallResponse{
				AppID:       install.AppID,
				Version:     install.Version,
				BlueprintID: install.BlueprintID,
				Source:      install.Source,
				InstalledAt: install.InstalledAt,
				Listing:     listingFromManifest(install.Manifest),
				GuildCount:  count,
				Signer:      installSigner(install),
			})
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleUninstallApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		appID := r.PathValue("app_id")
		appVersion := r.PathValue("version")
		install, err := s.store.GetAppInstall(appID, appVersion)
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, fmt.Sprintf("%s %s is not installed", appID, appVersion))
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		count, err := s.store.CountGuildsForBlueprint(install.BlueprintID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if count > 0 {
			ReplyJSON(w, http.StatusConflict, map[string]interface{}{
				"detail":      fmt.Sprintf("%d guild(s) use this app; delete them first", count),
				"guild_count": count,
			})
			return
		}

		// Deactivate the folder first by moving it aside, so a failure below
		// can put it back.
		dir := filepath.Join(applayers.Root(), install.AppID, install.Version)
		aside := filepath.Join(applayers.Root(), install.AppID, ".uninstall-"+install.Version+"-"+randomSuffix())
		moved := false
		if _, statErr := os.Stat(dir); statErr == nil {
			if err := os.Rename(dir, aside); err != nil {
				ReplyError(w, http.StatusInternalServerError, fmt.Sprintf("deactivate app folder: %v", err))
				return
			}
			moved = true
		}
		restore := func() {
			if moved {
				if err := os.Rename(aside, dir); err != nil {
					slog.Warn("app uninstall: restore app folder", "dir", dir, "error", err)
				}
			}
		}

		if err := s.store.DeleteBlueprint(install.BlueprintID); err != nil && !errors.Is(err, store.ErrNotFound) {
			restore()
			ReplyError(w, http.StatusInternalServerError, fmt.Sprintf("delete blueprint: %v", err))
			return
		}
		if err := s.store.DeleteAppInstall(install.AppID, install.Version); err != nil && !errors.Is(err, store.ErrNotFound) {
			restore()
			ReplyError(w, http.StatusInternalServerError, fmt.Sprintf("delete install record: %v", err))
			return
		}
		// Catalog agents this install added go too, unless another
		// blueprint still uses them.
		for _, className := range install.CreatedAgentClasses {
			linked, err := s.store.CountBlueprintsForAgent(className)
			if err != nil || linked > 0 {
				continue
			}
			if err := s.store.DeleteCatalogAgent(className); err != nil {
				slog.Warn("app uninstall: delete catalog agent", "class_name", className, "error", err)
			}
		}
		if moved {
			if err := os.RemoveAll(aside); err != nil {
				slog.Warn("app uninstall: remove app folder", "dir", aside, "error", err)
			}
		}
		_ = os.Remove(filepath.Join(applayers.Root(), install.AppID)) // only if empty
		s.reloadAppLayers()
		w.WriteHeader(http.StatusNoContent)
	}
}

// catalogAgentDoc renders a catalog agent in the agents.json format.
func catalogAgentDoc(entry *store.CatalogAgentEntry) (json.RawMessage, error) {
	deps := make([]interface{}, 0, len(entry.AgentDependencies))
	keys := make([]string, 0, len(entry.AgentDependencies))
	for key := range entry.AgentDependencies {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		deps = append(deps, entry.AgentDependencies[key])
	}
	return json.Marshal(map[string]interface{}{
		"qualified_class_name": entry.QualifiedClassName,
		"agent_name":           entry.AgentName,
		"agent_doc":            entry.AgentDoc,
		"agent_props_schema":   entry.AgentPropsSchema,
		"message_handlers":     entry.MessageHandlers,
		"agent_dependencies":   deps,
	})
}

func (s *Server) exportPackage(blueprintID string) (*app.Package, error) {
	// A blueprint installed from a package exports that package unchanged.
	if install, err := s.store.GetAppInstallForBlueprint(blueprintID); err == nil {
		dir := filepath.Join(applayers.Root(), install.AppID, install.Version)
		if pkg, err := app.ReadDir(dir); err == nil {
			return pkg, nil
		} else {
			slog.Warn("export: installed package not readable; rebuilding from the catalog", "dir", dir, "error", err)
		}
	}

	bp, err := s.store.GetBlueprint(blueprintID)
	if err != nil {
		return nil, err
	}
	doc := app.BlueprintDoc{
		Name:        bp.Name,
		Description: bp.Description,
		Exposure:    string(bp.Exposure),
		Spec:        map[string]interface{}(bp.Spec),
	}
	if bp.Version != "" {
		doc.Version = bp.Version
	}
	if bp.Icon != nil {
		doc.Icon = *bp.Icon
	}
	if bp.IntroMsg != nil {
		doc.IntroMsg = *bp.IntroMsg
	}
	for _, tag := range bp.Tags {
		doc.Tags = append(doc.Tags, tag.Tag)
	}
	for _, command := range bp.Commands {
		doc.Commands = append(doc.Commands, command.Command)
	}
	for _, prompt := range bp.StarterPrompts {
		doc.StarterPrompts = append(doc.StarterPrompts, prompt.Prompt)
	}
	if bp.CategoryID != nil {
		if category, err := s.store.GetCategory(*bp.CategoryID); err == nil && category != nil {
			doc.CategoryName = category.Name
		}
	}
	if icons, err := s.store.GetBlueprintAgentIcons(blueprintID); err == nil && len(icons) > 0 {
		doc.AgentIcons = map[string]string{}
		for _, icon := range icons {
			doc.AgentIcons[icon.AgentName] = icon.Icon
		}
	}

	reg, err := registry.Load("", nil)
	if err != nil {
		return nil, fmt.Errorf("load agent registry: %w", err)
	}
	entries := reg.Entries()
	catalogAgents := map[string]json.RawMessage{}
	for _, className := range app.SpecAgentClasses(doc.Spec) {
		if entry, ok := entries[className]; !ok || entry.SourceApp == "" {
			continue
		}
		agent, err := s.store.GetAgentByClassName(className)
		if err != nil {
			continue
		}
		raw, err := catalogAgentDoc(agent)
		if err != nil {
			return nil, err
		}
		catalogAgents[className] = raw
	}

	return app.Export(app.ExportInput{
		Version: bp.Version,
		Listing: app.Listing{
			Name:             bp.Name,
			ShortDescription: bp.Description,
			Category:         doc.CategoryName,
			Tags:             doc.Tags,
		},
		Blueprint:     doc,
		Registry:      entries,
		AppProfiles:   appProfilesOnly(),
		CatalogAgents: catalogAgents,
	})
}

func (s *Server) handleExportBlueprint() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pkg, err := s.exportPackage(r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		data, err := pkg.Pack()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", pkg.Manifest.PackageFileName()))
		// Studio's page is on another origin, so the browser hides this
		// header from it unless it is exposed.
		w.Header().Set("Access-Control-Expose-Headers", "Content-Disposition")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}
