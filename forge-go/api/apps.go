package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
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
type AppAgentInfo = app.AgentAccess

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
	// Upgrade is set when the organization has an older version of the
	// app installed: what installing this one changes.
	Upgrade *AppUpgradeInfo `json:"upgrade,omitempty"`
	// Effects are what the app's agents do outside the chat window, on this
	// deployment, each marked agreed when an agreement covers the reviewer.
	Effects []AppAgentEffect `json:"effects"`
	// EffectAgreementScope is the scope installing records the agreements
	// in: org for an organization admin, user for anyone else.
	EffectAgreementScope string `json:"effect_agreement_scope"`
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
	// Latest is set on the organization's highest installed version of
	// the app (with organization_id; without it, the highest overall).
	Latest bool `json:"latest"`
	// PendingCount counts chats with an update in flight to or from this
	// version.
	PendingCount int `json:"pending_count"`
	// Store is the app store this version was installed from, if any.
	Store *AppStoreRef `json:"store,omitempty"`
	// AvailableVersion is set on the latest row (with organization_id) when
	// one of the organization's stores offers a newer installable version.
	AvailableVersion string `json:"available_version,omitempty"`
	// Yanked is why a store withdrew this version, if it did.
	Yanked *string `json:"yanked,omitempty"`
	// Needs lists the dependencies this version's agents need, by key and
	// type, with the agents that need each.
	Needs []registry.NeedUse `json:"needs"`
}

func (s *Server) registerAppRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /catalog/apps/inspect", sameSiteOnly(s.handleInspectApp()))
	mux.HandleFunc("POST /catalog/apps", sameSiteOnly(s.handleInstallApp()))
	mux.HandleFunc("GET /catalog/apps", s.handleListApps())
	mux.HandleFunc("DELETE /catalog/apps/{app_id}/{version}", sameSiteOnly(s.handleUninstallApp()))
	mux.HandleFunc("POST /catalog/apps/{app_id}/{version}/preparations", s.handleCreateAppPreparation())
	mux.HandleFunc("GET /catalog/blueprints/{id}/export", s.handleExportBlueprint())
}

// AllowedOriginsEnv lists extra browser origins (comma separated) that may
// install, inspect and uninstall apps.
const AllowedOriginsEnv = "FORGE_ALLOWED_ORIGINS"

// sameSiteOnly refuses browser requests from other websites. The API allows
// any origin for reading, and a multipart POST needs no CORS preflight, so
// without this any page the user visits could install an app. Requests
// without an Origin header (CLI, server to server) and from Studio (file://,
// app://, a localhost dev server) or Forge's own host pass.
func sameSiteOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, r.Host) {
			ReplyError(w, http.StatusForbidden, fmt.Sprintf("requests from %s may not change apps; add it to %s to allow it", origin, AllowedOriginsEnv))
			return
		}
		next(w, r)
	}
}

func originAllowed(origin, host string) bool {
	if origin == "null" {
		return true // file:// pages, such as packaged Studio
	}
	for _, allowed := range strings.Split(os.Getenv(AllowedOriginsEnv), ",") {
		if allowed = strings.TrimSpace(allowed); allowed != "" && strings.EqualFold(strings.TrimRight(allowed, "/"), origin) {
			return true
		}
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch parsed.Scheme {
	case "file", "app":
		return true
	case "http", "https":
	default:
		return false
	}
	if strings.EqualFold(parsed.Host, host) {
		return true
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// replyUploadError answers a package upload that couldn't be read: 413 when
// it was too large, 422 otherwise.
func replyUploadError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || errors.Is(err, app.ErrPackageTooLarge) {
		ReplyError(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	ReplyError(w, http.StatusUnprocessableEntity, err.Error())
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
	if int64(len(data)) > app.MaxPackageBytes {
		return nil, fmt.Errorf("%w (the limit is %d MiB)", app.ErrPackageTooLarge, app.MaxPackageBytes>>20)
	}
	return app.Read(data)
}

// agentRegistry is the registry requests read: the server's, else the
// process's shared one. Both follow installs and overrides without a reload
// per request.
func (s *Server) agentRegistry() (*registry.Registry, error) {
	if s.credentialRegistry != nil {
		return s.credentialRegistry, nil
	}
	return registry.Shared()
}

// appHost is what packages are checked against for an organization: the
// platform's registry entries and the packages of the dependency
// implementations it can use, which apps may not ship as their own.
func (s *Server) appHost(orgID string) (*app.Host, []string) {
	host := &app.Host{Resolvers: map[string][]app.HostResolver{}}
	var warnings []string
	reg, err := s.agentRegistry()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("agent registry not loaded: %v", err))
	} else {
		host.Registry = reg.PlatformEntries()
	}
	if impls, err := s.store.ListOrgDependencyImplementations(orgID, ""); err == nil {
		for i := range impls {
			if impls[i].Package != "" {
				name := registry.RequirementName(impls[i].Package)
				host.Resolvers[name] = append(host.Resolvers[name], app.HostResolver{ID: impls[i].ID, ProvidedType: impls[i].ProvidedType})
			}
		}
	}
	return host, warnings
}

// installIdentity is who installs an uploaded package: the caller, by the
// identity rule (identity.go). The form's user_id and organization_id may
// name only the caller. It answers the request when it refuses.
func (s *Server) installIdentity(w http.ResponseWriter, r *http.Request) (userID, orgID string, ok bool) {
	userID, orgID, ok = s.requestIdentity(w, r, r.FormValue("user_id"), r.FormValue("organization_id"))
	if !ok {
		return "", "", false
	}
	if s.localUI != nil {
		if userID == "" {
			userID = s.localUI.user.ID
		}
		if orgID == "" {
			orgID = s.localUI.org.ID
		}
	}
	return userID, orgID, true
}

// installedPin returns the signer pinned for appID: the pin table, else the
// most recent signed install (installs recorded before the table existed).
// An unsigned install never clears a pin.
func (s *Server) installedPin(appID string) (*signing.Pin, error) {
	if pin, err := s.store.GetAppSignerPin(appID); err == nil && pin.SignerIdentity != "" {
		return &signing.Pin{Type: pin.SignerType, Identity: pin.SignerIdentity}, nil
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	installs, err := s.store.ListAppInstalls()
	if err != nil {
		return nil, err
	}
	var latest *store.AppInstall
	for i := range installs {
		if installs[i].AppID != appID || installs[i].SignerIdentity == "" {
			continue
		}
		if latest == nil || installs[i].InstalledAt.After(latest.InstalledAt) {
			latest = &installs[i]
		}
	}
	if latest == nil {
		return nil, nil
	}
	return &signing.Pin{Type: latest.SignerType, Identity: latest.SignerIdentity}, nil
}

// highestInstalledVersion is the highest version of appID ever installed
// here, from the pin table or the current installs.
func (s *Server) highestInstalledVersion(appID string) string {
	highest := ""
	if pin, err := s.store.GetAppSignerPin(appID); err == nil {
		highest = pin.HighestVersion
	}
	if installs, err := s.store.ListAppInstalls(); err == nil {
		for _, install := range installs {
			if install.AppID == appID && (highest == "" || app.CompareVersions(install.Version, highest) > 0) {
				highest = install.Version
			}
		}
	}
	return highest
}

// recordSignerPin remembers who signed this install and the highest
// version, for later installs of the app id. Installing a package signed by
// someone else is the user accepting the new signer.
func (s *Server) recordSignerPin(pkg *app.Package, trust signing.TrustResult) {
	pin, err := s.store.GetAppSignerPin(pkg.Manifest.ID)
	if err != nil {
		pin = &store.AppSignerPin{AppID: pkg.Manifest.ID}
	}
	if signer := trust.Signer; signer != nil {
		pin.SignerType, pin.SignerIdentity, pin.SignerDisplay = signer.Type, signer.Identity, signer.Display
	}
	if pin.HighestVersion == "" || app.CompareVersions(pkg.Manifest.Version, pin.HighestVersion) > 0 {
		pin.HighestVersion = pkg.Manifest.Version
	}
	if err := s.store.SaveAppSignerPin(pin); err != nil {
		slog.Warn("record app signer pin", "app", pkg.Manifest.ID, "error", err)
	}
}

// installedFor finds an installed app version and the blueprint orgID has
// for it. blueprintID is empty when the version is installed only for other
// organizations (or not at all, when install is nil).
func (s *Server) installedFor(appID, appVersion, orgID string) (install *store.AppInstall, blueprintID string, err error) {
	install, err = s.store.GetAppInstall(appID, appVersion)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	// A caller that names no organization (single-tenant use) sees the
	// install itself.
	if orgID == "" || install.OrgID == "" || install.OrgID == orgID {
		return install, install.BlueprintID, nil
	}
	rows, err := s.store.ListAppOrgBlueprints(appID, appVersion)
	if err != nil {
		return nil, "", err
	}
	for _, row := range rows {
		if row.OrgID == orgID {
			return install, row.BlueprintID, nil
		}
	}
	return install, "", nil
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

// inspectPackage reports what installing pkg for orgID would do. forInstall
// skips the vulnerability lookup, which never decides whether an app may be
// installed and was already shown when the package was inspected.
func (s *Server) inspectPackage(ctx context.Context, pkg *app.Package, orgID, source string, forInstall bool, who effectInstaller) (AppInspectResponse, error) {
	host, warnings := s.appHost(orgID)
	report := app.Check(pkg, host)
	resp := AppInspectResponse{
		Manifest:             pkg.Manifest,
		Icon:                 pkg.Blueprint.Icon,
		Engines:              []AppEngineCheck{},
		Requirements:         []LaunchRequirement{},
		Agents:               []AppAgentInfo{},
		Conflicts:            report.Conflicts,
		Errors:               report.Errors,
		Warnings:             append(warnings, report.Warnings...),
		Effects:              []AppAgentEffect{},
		EffectAgreementScope: who.agreementScope(),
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
		if err := s.setRequirementStatus(requirement, orgID, who.userID); err != nil {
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
		if err := s.setRequirementStatus(requirement, orgID, who.userID); err != nil {
			return resp, err
		}
		resp.Requirements = append(resp.Requirements, *requirement)
	}

	resp.Agents = app.AgentAccesses(pkg, host, report.SharedAgents)
	// Effects the review can't read are asked at launch, which refuses
	// until they can be.
	if effects, err := s.packageEffects(pkg, orgID, who); err != nil {
		resp.Warnings = append(resp.Warnings, "What the app's agents do outside the chat window couldn't be read; launching the app asks for it.")
		slog.Warn("could not read an app's agents' effects", "app_id", pkg.Manifest.ID, "error", err)
	} else {
		resp.Effects = effects
	}

	existing, blueprintID, err := s.installedFor(pkg.Manifest.ID, pkg.Manifest.Version, orgID)
	if err != nil {
		return resp, err
	}
	if blueprintID != "" {
		resp.AlreadyInstalled = true
		resp.InstalledBlueprintID = blueprintID
	} else if existing != nil {
		resp.Warnings = append(resp.Warnings, "This version is already installed for another organization. Installing adds a blueprint for yours; the installed files are shared.")
	}
	upgrade, err := s.appUpgradeInfo(pkg, orgID, host.Registry, resp.Agents)
	if err != nil {
		return resp, err
	}
	if upgrade != nil {
		upgrade.EffectsToAgree = effectsToAgree(resp.Effects)
		resp.Upgrade = upgrade
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("Existing chats stay on %s until they are updated.", upgrade.FromVersion))
	}
	resp.Errors = append(resp.Errors, app.LockProblems(pkg)...)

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
		if trust.Status == signing.StatusUnsigned {
			resp.Warnings = append(resp.Warnings, "The installed version was signed, but this one isn't.")
		} else {
			resp.Warnings = append(resp.Warnings, "This version is signed by someone else than the installed version.")
		}
	}
	if highest := s.highestInstalledVersion(pkg.Manifest.ID); highest != "" && app.CompareVersions(pkg.Manifest.Version, highest) < 0 {
		message := fmt.Sprintf("This is an older version than one installed here before (%s).", highest)
		if resp.TrustMode == registry.AppTrustWarn {
			resp.Warnings = append(resp.Warnings, message)
		} else {
			resp.Errors = append(resp.Errors, fmt.Sprintf("app trust mode %q refuses downgrades: %s", resp.TrustMode, message))
			trusted = false
		}
	}

	if bom, err := pkg.ReadSBOM(); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("The package's SBOM couldn't be read: %v", err))
	} else if bom != nil {
		resp.Software = app.SummarizeSBOM(bom)
		switch {
		case forInstall:
		case app.OSVCheckEnabled():
			resp.Vulnerabilities = app.NewOSVClient().Check(ctx, app.PackageURLs(bom))
		default:
			resp.Vulnerabilities = &app.VulnerabilityReport{Status: app.VulnStatusOff, Counts: map[string]int{}, Items: []app.Vulnerability{}}
		}
	}

	if resp.Upgrade != nil {
		resp.Upgrade.Software.NewVulnerabilities = newVulnerabilities(resp.Upgrade.Software, resp.Vulnerabilities)
	}
	resp.Installable = report.OK() && compatible && trusted && !resp.AlreadyInstalled
	return resp, nil
}

func (s *Server) handleInspectApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pkg, err := readAppUpload(w, r)
		if err != nil {
			replyUploadError(w, err)
			return
		}
		userID, orgID, ok := s.installIdentity(w, r)
		if !ok {
			return
		}
		resp, err := s.inspectPackage(r.Context(), pkg, orgID, strings.TrimSpace(r.FormValue("source")), false, effectInstaller{userID: userID, orgAdmin: s.holdsOrgPermission(r, PermissionOrgEffectsManage)})
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

// installRollback undoes the steps of an install that already ran.
type installRollback struct {
	s   *Server
	dir string
	// appAgents is the app version whose agent rows the install wrote.
	appAgents   *protocol.AppRef
	blueprintID string
}

func (rb *installRollback) run() {
	if rb.appAgents != nil {
		if err := rb.s.store.DeleteAppAgentEntries(rb.appAgents.ID, rb.appAgents.Version); err != nil {
			slog.Warn("app install rollback: delete the version's agents", "app", rb.appAgents.ID, "error", err)
		}
	}
	if rb.blueprintID != "" {
		if err := rb.s.store.DeleteBlueprint(rb.blueprintID); err != nil {
			slog.Warn("app install rollback: delete blueprint", "blueprint_id", rb.blueprintID, "error", err)
		}
	}
	if rb.dir != "" {
		if err := os.RemoveAll(rb.dir); err != nil {
			slog.Warn("app install rollback: remove app folder", "dir", rb.dir, "error", err)
		}
		// Remove the app's folder too when this was its only version;
		// os.Remove leaves a folder that still holds other versions.
		_ = os.Remove(filepath.Dir(rb.dir))
		rb.s.reloadAppLayers()
	}
}

// reloadAppLayers makes an installed or removed app version visible to the
// registries this process reads at once.
func (s *Server) reloadAppLayers() {
	if s.credentialRegistry != nil {
		if err := s.credentialRegistry.Reload(); err != nil {
			slog.Warn("reload agent registry after app change", "error", err)
		}
	}
	registry.ReloadShared()
}

func randomSuffix() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// unpackApp writes a package into the apps folder, inactive: it unpacks
// into a hidden folder and renames it into place without the installed.json
// marker. activateApp adds the marker once the install is recorded, so an
// install that dies half way never leaves an active app without a record.
// The caller holds appInstallMu and has checked that no install row exists,
// so anything already at the path is left from a failed install.
func unpackApp(pkg *app.Package) (string, error) {
	appDir := filepath.Join(applayers.Root(), pkg.Manifest.ID)
	dir := filepath.Join(appDir, pkg.Manifest.Version)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	tmp := filepath.Join(appDir, ".install-"+pkg.Manifest.Version+"-"+randomSuffix())
	if err := pkg.WriteDir(tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return dir, nil
}

// activateApp writes the installed.json marker that makes an unpacked app
// active (its registry and profiles become layers).
func activateApp(dir string, pkg *app.Package, source string) error {
	marker, _ := json.MarshalIndent(map[string]interface{}{
		"app_id": pkg.Manifest.ID, "version": pkg.Manifest.Version,
		"source": source, "installed_at": time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	tmp := filepath.Join(dir, ".marker-"+randomSuffix())
	if err := os.WriteFile(tmp, marker, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, applayers.MarkerFile)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// appInstallMu serialises installs and uninstalls, which check the store
// and then change the apps folder and the store.
var appInstallMu sync.Mutex

// registerPackageAgents records the package's agent classes in its
// version's own catalog (app_agent_entry): each class's registry entry, with
// its needs, and its catalog entry from agents.json. Nothing global
// changes, so two apps (or two versions of one) can ship the same class
// differently.
func (s *Server) registerPackageAgents(pkg *app.Package) error {
	agents, err := pkg.CatalogAgents()
	if err != nil {
		return err
	}
	entries, err := pkg.RegistryEntries()
	if err != nil {
		return err
	}
	rows := make([]store.AppAgentEntry, 0, len(entries))
	for _, entry := range entries {
		if registry.IsPlatformClass(entry.ClassName) {
			continue
		}
		entryJSON, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		row := store.AppAgentEntry{AppID: pkg.Manifest.ID, Version: pkg.Manifest.Version, ClassName: entry.ClassName, Entry: store.RawJSON(entryJSON)}
		if raw, ok := agents[entry.ClassName]; ok {
			if _, err := catalogEntryFromDoc(entry.ClassName, raw); err != nil {
				return err
			}
			row.Catalog = store.RawJSON(raw)
		}
		rows = append(rows, row)
	}
	if err := s.store.ReplaceAppAgentEntries(pkg.Manifest.ID, pkg.Manifest.Version, rows); err != nil {
		return fmt.Errorf("record the app's agents: %w", err)
	}
	return nil
}

// installsNeeds lists each installed app version's needs, by index: each
// blueprint agent's class needs, from the version's own agent entry (the
// host registry's for a platform class), with its plugin needs from the
// manifest. The blueprints and the agent entries of every install are read
// in one query each. What can't be read is logged and left out.
func (s *Server) installsNeeds(installs []store.AppInstall) [][]registry.NeedUse {
	out := make([][]registry.NeedUse, len(installs))
	orgInstalls := make([]store.OrgAppInstall, len(installs))
	var appIDs []string
	for i := range installs {
		out[i] = []registry.NeedUse{}
		orgInstalls[i] = store.OrgAppInstall{Install: installs[i], BlueprintID: installs[i].BlueprintID}
		if !slices.Contains(appIDs, installs[i].AppID) {
			appIDs = append(appIDs, installs[i].AppID)
		}
	}
	if len(installs) == 0 {
		return out
	}
	specs, err := s.installSpecs(orgInstalls)
	if err != nil {
		slog.Warn("read installed apps' blueprints", "error", err)
		return out
	}
	rows, err := s.store.ListAppAgentEntriesForApps(appIDs)
	if err != nil {
		slog.Warn("read installed apps' agent entries", "error", err)
		return out
	}
	entries := map[string]map[string]registry.AgentRegistryEntry{}
	for _, row := range rows {
		var entry registry.AgentRegistryEntry
		if err := json.Unmarshal(row.Entry, &entry); err != nil {
			continue
		}
		key := row.AppID + "@" + row.Version
		if entries[key] == nil {
			entries[key] = map[string]registry.AgentRegistryEntry{}
		}
		entries[key][row.ClassName] = entry
	}
	var platform map[string]registry.AgentRegistryEntry
	for i := range installs {
		install := &installs[i]
		spec, ok := specs[install.BlueprintID]
		if !ok {
			slog.Warn("read an installed app's needs", "app", install.AppID, "version", install.Version, "error", "blueprint not found")
			continue
		}
		var agentNeeds map[string][]registry.Need
		if manifest, ok := installManifest(install); ok {
			agentNeeds = manifest.AgentNeeds
		}
		own := entries[install.AppID+"@"+install.Version]
		var agents []registry.AgentNeedList
		for j := range spec.Agents {
			agent := &spec.Agents[j]
			entry, ok := own[agent.ClassName]
			if !ok && registry.IsPlatformClass(agent.ClassName) {
				if platform == nil {
					if reg, err := s.agentRegistry(); err != nil {
						slog.Warn("read the agent registry", "error", err)
						platform = map[string]registry.AgentRegistryEntry{}
					} else {
						platform = reg.PlatformEntries()
					}
				}
				entry = platform[agent.ClassName]
			}
			needs, err := registry.MergeNeeds(entry.Needs, agentNeeds[agent.Name])
			if err != nil {
				slog.Warn("read an installed app's needs", "app", install.AppID, "version", install.Version, "agent", agent.Name, "error", err)
				continue
			}
			agents = append(agents, registry.AgentNeedList{AgentName: agent.Name, Needs: needs})
		}
		out[i] = append(out[i], registry.GroupNeeds(agents)...)
	}
	return out
}

// catalogEntryFromDoc reads one agents.json entry.
func catalogEntryFromDoc(className string, raw json.RawMessage) (*store.CatalogAgentEntry, error) {
	var req struct {
		QualifiedClassName string                 `json:"qualified_class_name"`
		AgentName          string                 `json:"agent_name"`
		AgentDoc           *string                `json:"agent_doc"`
		AgentPropsSchema   map[string]interface{} `json:"agent_props_schema"`
		MessageHandlers    map[string]interface{} `json:"message_handlers"`
		AgentDependencies  []AgentDependencyEntry `json:"agent_dependencies"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("agents.json %s: %w", className, err)
	}
	if req.QualifiedClassName == "" {
		req.QualifiedClassName = className
	}
	if req.QualifiedClassName != className {
		return nil, fmt.Errorf("agents.json %s: qualified_class_name is %s", className, req.QualifiedClassName)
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
			return nil, fmt.Errorf("agents.json %s: agent_dependencies[].dependency_key required", className)
		}
		deps[dep.DependencyKey] = dep
	}
	return &store.CatalogAgentEntry{
		QualifiedClassName: className,
		AgentName:          req.AgentName,
		AgentDoc:           req.AgentDoc,
		AgentPropsSchema:   req.AgentPropsSchema,
		MessageHandlers:    req.MessageHandlers,
		AgentDependencies:  deps,
	}, nil
}

// catalogAgentFor returns a class's catalog entry as an app version sees
// it: its own entry for a class the app defines, else the host catalog's
// (platform classes). With app nil only the host catalog is read.
func catalogAgentFor(s store.Store, appRef *protocol.AppRef, className string) (*store.CatalogAgentEntry, error) {
	if appRef != nil && appRef.ID != "" && !registry.IsPlatformClass(className) {
		row, err := s.GetAppAgentEntry(appRef.ID, appRef.Version, className)
		if err != nil {
			return nil, err
		}
		if len(row.Catalog) == 0 {
			return &store.CatalogAgentEntry{
				QualifiedClassName: className, AgentName: className[strings.LastIndex(className, ".")+1:],
				AgentPropsSchema: map[string]interface{}{}, MessageHandlers: map[string]interface{}{}, AgentDependencies: map[string]interface{}{},
			}, nil
		}
		return catalogEntryFromDoc(className, json.RawMessage(row.Catalog))
	}
	return s.GetAgentByClassName(className)
}

// createPackageBlueprint creates the catalog blueprint for a package, the
// same way POST /catalog/blueprints does, plus its agent icons.
func (s *Server) createPackageBlueprint(pkg *app.Package, userID, orgID string) (string, error) {
	doc := pkg.Blueprint
	if err := validateBlueprintSpecForCreate(doc.Spec, s.store, &protocol.AppRef{ID: pkg.Manifest.ID, Version: pkg.Manifest.Version}); err != nil {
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
	// The manifest's exposure is the one checked and shown before install
	// (blueprint.json must match it).
	exposure := store.BlueprintExposure(pkg.Manifest.Blueprint.Exposure)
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
			replyUploadError(w, err)
			return
		}
		userID, orgID, ok := s.installIdentity(w, r)
		if !ok {
			return
		}
		if !s.orgPermission(w, r, PermissionOrgServicesShare, installPermissionDetail) {
			return
		}
		source := strings.TrimSpace(r.FormValue("source"))
		if source == "" || source == appSourceStore {
			// "store" is set only by Forge, for packages it downloaded.
			source = "file"
		}
		approve := strings.EqualFold(strings.TrimSpace(r.FormValue("approve_access")), "true")
		status, body := s.installPackage(r.Context(), pkg, installRequest{
			userID: userID, orgID: orgID, source: source, approveAccess: approve, orgAdmin: s.holdsOrgPermission(r, PermissionOrgEffectsManage),
			mayShare: s.holdsOrgPermission(r, PermissionOrgServicesShare),
		})
		ReplyJSON(w, status, body)
	}
}

// appSourceStore is the install source of a package installed from an app
// store.
const appSourceStore = "store"

// installRequest is who installs a package and where it came from.
type installRequest struct {
	userID, orgID, source string
	// approveAccess approves the agent access an upgrade asks for beyond
	// what was approved for the installed version (the review lists it).
	approveAccess bool
	// origin is set for a package downloaded from an app store.
	origin *storeOrigin
	// orgAdmin is whether the installer is an organization admin: their
	// agreements to the agents' effects cover the organization.
	orgAdmin bool
	// mayShare is whether the installer holds org.services.share, so the
	// install may offer them to start the organization's shared service.
	mayShare bool
}

// installPermissionDetail refuses an install by a caller without
// org.services.share: the person who installs a service app sets up the
// organization's service (service-at-install.md, "Who may share").
const installPermissionDetail = "installing an app needs org.services.share"

// AppInstallResult is an install's reply. OfferService asks Studio to offer
// starting the app as the organization's shared service
// (service-at-install.md, "A service right after install").
type AppInstallResult struct {
	AppID        string `json:"app_id"`
	Version      string `json:"version"`
	BlueprintID  string `json:"blueprint_id"`
	OfferService bool   `json:"offer_service"`
}

// offerService decides an install's offer_service, before its rows are
// recorded and under appInstallMu, which serialises installs on the leader
// (installs are forwarded to it): two installs of an app at once can't both
// see the organization's first version. True only when the app can serve,
// the organization has no installed version of it yet, nor a shared service
// of it, and the installer may share services.
func (s *Server) offerService(pkg *app.Package, orgID string, mayShare bool) bool {
	if !mayShare || !blueprintCanServe(pkg.Blueprint.Spec) {
		return false
	}
	versions, err := orgInstalledVersions(s.store, orgID)
	if err != nil {
		slog.Warn("install: list the organization's apps", "org_id", orgID, "error", err)
		return false
	}
	for _, v := range versions {
		if v.appID == pkg.Manifest.ID {
			return false
		}
	}
	shared, err := s.store.ListSharedServiceGuilds(orgID, pkg.Manifest.ID)
	if err != nil {
		slog.Warn("install: list the organization's shared services", "org_id", orgID, "app_id", pkg.Manifest.ID, "error", err)
		return false
	}
	return len(shared) == 0
}

// storeOrigin is the app store a package was downloaded from.
type storeOrigin struct {
	StoreID, StoreURL, SHA256 string
}

func detail(format string, args ...interface{}) map[string]string {
	return map[string]string{"detail": fmt.Sprintf(format, args...)}
}

// installPackage installs pkg for req's organization and returns the status
// and body to answer with.
func (s *Server) installPackage(ctx context.Context, pkg *app.Package, req installRequest) (int, interface{}) {
	userID, orgID, source := req.userID, req.orgID, req.source
	if userID == "" {
		return http.StatusUnprocessableEntity, detail("user_id is required when Forge has no local identity")
	}

	appInstallMu.Lock()
	defer appInstallMu.Unlock()

	who := effectInstaller{userID: userID, orgAdmin: req.orgAdmin}
	inspection, err := s.inspectPackage(ctx, pkg, orgID, source, true, who)
	if err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	}
	if inspection.AlreadyInstalled {
		return http.StatusConflict, map[string]interface{}{
			"detail":       fmt.Sprintf("%s %s is already installed", pkg.Manifest.ID, pkg.Manifest.Version),
			"blueprint_id": inspection.InstalledBlueprintID,
		}
	}
	if problem, err := installDependencyProblem(s.store, pkg.Manifest, orgID); err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	} else if problem != "" {
		return http.StatusConflict, map[string]interface{}{"detail": problem, "reason": "app_dependency"}
	}
	if !inspection.Installable {
		return http.StatusUnprocessableEntity, map[string]interface{}{
			"detail":     "the app can't be installed",
			"inspection": inspection,
		}
	}
	if upgrade := inspection.Upgrade; upgrade != nil && len(upgrade.AccessToApprove) > 0 && !req.approveAccess {
		return http.StatusConflict, map[string]interface{}{
			"detail":            "this version asks for agent access the installed one wasn't approved for; review it and install with approve_access",
			"access_to_approve": upgrade.AccessToApprove,
			"inspection":        inspection,
		}
	}

	existing, _, err := s.installedFor(pkg.Manifest.ID, pkg.Manifest.Version, orgID)
	if err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	}
	// Decided before this install records anything.
	offer := s.offerService(pkg, orgID, req.mayShare)
	if existing != nil {
		status, body := s.installForAnotherOrg(pkg, existing, userID, orgID, req.origin, inspection.Agents)
		if status == http.StatusCreated {
			s.recordInstallAgreements(inspection.Effects, orgID, who)
			if result, ok := body.(AppInstallResult); ok {
				result.OfferService = offer
				body = result
			}
		}
		return status, body
	}

	manifest, err := manifestJSONB(pkg.Manifest)
	if err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	}

	rollback := &installRollback{s: s}
	fail := func(status int, err error) (int, interface{}) {
		rollback.run()
		return status, detail("%s", err.Error())
	}

	dir, err := unpackApp(pkg)
	if err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("unpack app: %w", err))
	}
	rollback.dir = dir

	rollback.appAgents = &protocol.AppRef{ID: pkg.Manifest.ID, Version: pkg.Manifest.Version}
	if err := s.registerPackageAgents(pkg); err != nil {
		return fail(http.StatusUnprocessableEntity, err)
	}

	blueprintID, err := s.createPackageBlueprint(pkg, userID, orgID)
	rollback.blueprintID = blueprintID
	if err != nil {
		return fail(http.StatusUnprocessableEntity, err)
	}

	install := &store.AppInstall{
		AppID:       pkg.Manifest.ID,
		Version:     pkg.Manifest.Version,
		BlueprintID: blueprintID,
		OrgID:       orgID,
		Manifest:    manifest,
		Source:      source,
		TrustStatus: inspection.Trust.Status,
		Publisher:   inspection.Trust.Publisher,
	}
	// The agents' access as the install review showed it: what was approved
	// for this version. An upgrade that asks for more shows the difference.
	if approved, err := json.Marshal(inspection.Agents); err == nil {
		install.ApprovedAccess = store.RawJSON(approved)
	}
	if origin := req.origin; origin != nil {
		install.StoreID, install.StoreURL, install.PackageSHA256 = origin.StoreID, origin.StoreURL, origin.SHA256
	}
	if signer := inspection.Trust.Signer; signer != nil {
		install.SignerType, install.SignerIdentity, install.SignerDisplay = signer.Type, signer.Identity, signer.Display
	}
	// The marker goes on just before the row: if Forge dies between the
	// two, the next install of this version finds no row and replaces
	// the folder.
	if err := activateApp(dir, pkg, source); err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("activate app: %w", err))
	}
	s.reloadAppLayers()
	if err := s.store.CreateAppInstall(install); err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("record install: %w", err))
	}
	s.recordSignerPin(pkg, inspection.Trust)
	// Installing agrees to the effects the review showed.
	s.recordInstallAgreements(inspection.Effects, orgID, who)

	return http.StatusCreated, AppInstallResult{AppID: install.AppID, Version: install.Version, BlueprintID: blueprintID, OfferService: offer}
}

// installForAnotherOrg gives orgID its own blueprint for an app version
// another organization already installed. The package must be the installed
// one.
// approved is the agent access the install review showed, which installing
// approves for orgID.
func (s *Server) installForAnotherOrg(pkg *app.Package, existing *store.AppInstall, userID, orgID string, origin *storeOrigin, approved []app.AgentAccess) (int, interface{}) {
	installed, err := app.ReadDir(filepath.Join(applayers.Root(), existing.AppID, existing.Version))
	if err != nil {
		return http.StatusInternalServerError, detail("read the installed %s %s: %v", existing.AppID, existing.Version, err)
	}
	uploaded, err := pkg.ManifestJSON()
	if err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	}
	current, err := installed.ManifestJSON()
	if err != nil {
		return http.StatusInternalServerError, detail("%s", err.Error())
	}
	if !bytes.Equal(uploaded, current) {
		return http.StatusConflict, detail("a different package is installed as %s %s; give this one a new version", existing.AppID, existing.Version)
	}
	blueprintID, err := s.createPackageBlueprint(pkg, userID, orgID)
	if err != nil {
		if blueprintID != "" {
			_ = s.store.DeleteBlueprint(blueprintID)
		}
		return http.StatusUnprocessableEntity, detail("%s", err.Error())
	}
	row := &store.AppOrgBlueprint{AppID: existing.AppID, Version: existing.Version, OrgID: orgID, BlueprintID: blueprintID}
	if origin != nil {
		row.StoreID, row.StoreURL = origin.StoreID, origin.StoreURL
	}
	if data, err := json.Marshal(approved); err == nil {
		row.ApprovedAccess = store.RawJSON(data)
	}
	if err := s.store.CreateAppOrgBlueprint(row); err != nil {
		_ = s.store.DeleteBlueprint(blueprintID)
		return http.StatusInternalServerError, detail("record install: %v", err)
	}
	return http.StatusCreated, AppInstallResult{AppID: existing.AppID, Version: existing.Version, BlueprintID: blueprintID}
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
		// With organization_id, list what that organization has: its own
		// installs and its blueprints for versions other organizations
		// installed. Without it, list every install.
		orgID := strings.TrimSpace(r.URL.Query().Get("organization_id"))
		var stores []parsedStore
		if orgID != "" {
			rows, err := s.store.ListAppOrgBlueprintsForOrg(orgID)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
			extra := map[string]store.AppOrgBlueprint{}
			for _, row := range rows {
				extra[row.AppID+"@"+row.Version] = row
			}
			var scoped []store.AppInstall
			for _, install := range installs {
				if install.OrgID == "" || install.OrgID == orgID {
					scoped = append(scoped, install)
				} else if row, ok := extra[install.AppID+"@"+install.Version]; ok {
					// This organization's blueprint, and the store it
					// installed the version from.
					install.BlueprintID = row.BlueprintID
					install.StoreID, install.StoreURL = row.StoreID, row.StoreURL
					scoped = append(scoped, install)
				}
			}
			installs = scoped
			if stores, err = s.orgStores(orgID); err != nil {
				slog.Warn("list app stores", "org", orgID, "error", err)
			}
		}
		highest := map[string]string{}
		for _, install := range installs {
			if current, ok := highest[install.AppID]; !ok || app.CompareVersions(install.Version, current) > 0 {
				highest[install.AppID] = install.Version
			}
		}
		pending := map[string]int{}
		if active, err := s.store.ListActiveAppGuildUpgrades(); err == nil {
			for _, upgrade := range active {
				pending[upgrade.AppID+"@"+upgrade.FromVersion]++
				if upgrade.ToVersion != upgrade.FromVersion {
					pending[upgrade.AppID+"@"+upgrade.ToVersion]++
				}
			}
		}
		needs := s.installsNeeds(installs)
		resp := make([]AppInstallResponse, 0, len(installs))
		for i, install := range installs {
			count, err := s.store.CountGuildsForBlueprint(install.BlueprintID)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
			item := AppInstallResponse{
				AppID:        install.AppID,
				Version:      install.Version,
				BlueprintID:  install.BlueprintID,
				Source:       install.Source,
				InstalledAt:  install.InstalledAt,
				Listing:      listingFromManifest(install.Manifest),
				GuildCount:   count,
				Signer:       installSigner(install),
				Latest:       highest[install.AppID] == install.Version,
				PendingCount: pending[install.AppID+"@"+install.Version],
				Needs:        needs[i],
			}
			applyStoreInfo(&item, install, stores)
			resp = append(resp, item)
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleUninstallApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		appID := r.PathValue("app_id")
		appVersion := r.PathValue("version")
		orgID := strings.TrimSpace(r.URL.Query().Get("organization_id"))
		if orgID == "" && s.localUI != nil {
			orgID = s.localUI.org.ID
		}
		appInstallMu.Lock()
		defer appInstallMu.Unlock()
		// Removing an organization's last version of an app removes the
		// defaults everyone has set for it (forgetAppSettings): only someone
		// who manages dependencies may, and the write is counted like any
		// other change to them.
		if forgets, err := s.uninstallForgetsSettings(orgID, appID, appVersion); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the app's dependency settings: "+err.Error())
			return
		} else if forgets {
			if !s.orgPermission(w, r, PermissionOrgDependenciesManage,
				fmt.Sprintf("removing the last version of %s removes the defaults set for it; only an organization admin can remove it", appID)) {
				return
			}
			write, ok := s.beginDependencyWrite(w, orgID)
			if !ok || !write.lock(w) {
				return
			}
			defer write.release()
			if err := s.removeAppVersionForOrg(appID, appVersion, orgID); err != nil {
				replyRemovalError(w, err)
				return
			}
			if write.finish(w) {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
		if err := s.removeAppVersionForOrg(appID, appVersion, orgID); err != nil {
			if err.body != nil {
				ReplyJSON(w, err.status, err.body)
			} else {
				ReplyError(w, err.status, err.message)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func replyRemovalError(w http.ResponseWriter, err *appRemovalError) {
	if err.body != nil {
		ReplyJSON(w, err.status, err.body)
	} else {
		ReplyError(w, err.status, err.message)
	}
}

// uninstallForgetsSettings says whether removing the version is the
// organization's last of the app while everyone's defaults or overrides
// name the app: the removal would forget them.
func (s *Server) uninstallForgetsSettings(orgID, appID, appVersion string) (bool, error) {
	if orgID == "" {
		return false, nil
	}
	installs, err := s.store.ListOrgAppInstalls(orgID, appID)
	if err != nil {
		return false, err
	}
	for _, install := range installs {
		if install.Install.Version != appVersion {
			return false, nil
		}
	}
	bindings, err := s.store.ListDependencyBindings(orgID)
	if err != nil {
		return false, err
	}
	for _, binding := range bindings {
		if binding.Level == store.BindingLevelApp && binding.AppID == appID {
			return true, nil
		}
	}
	overrides, err := s.store.ListAgentOverrides(orgID)
	if err != nil {
		return false, err
	}
	for _, override := range overrides {
		if override.OrgID == orgID && override.AppID == appID {
			return true, nil
		}
	}
	return false, nil
}

// appRemovalError is why an app version couldn't be removed.
type appRemovalError struct {
	status  int
	message string
	body    map[string]interface{}
}

func removalError(status int, format string, args ...interface{}) *appRemovalError {
	return &appRemovalError{status: status, message: fmt.Sprintf(format, args...)}
}

// removeAppVersionForOrg removes an organization's blueprint for an app
// version, and the installed files once no organization holds the version.
// It refuses while guilds use the blueprint or an update in flight refers to
// the version. The caller holds appInstallMu.
func (s *Server) removeAppVersionForOrg(appID, appVersion, orgID string) *appRemovalError {
	owner := orgID
	if owner == "" {
		if install, err := s.store.GetAppInstall(appID, appVersion); err == nil {
			owner = install.OrgID
		}
	}
	if failure := s.removeAppVersion(appID, appVersion, orgID); failure != nil {
		return failure
	}
	s.forgetAppSettings(owner, appID)
	return nil
}

// forgetAppSettings deletes an organization's agent overrides and app
// bindings for an app once it has no version of the app left, so a later
// install starts from the organization's defaults and its approval instead
// of settings no one can see or remove.
func (s *Server) forgetAppSettings(orgID, appID string) {
	if orgID == "" {
		return
	}
	installs, err := s.store.ListOrgAppInstalls(orgID, appID)
	if err != nil {
		slog.Warn("app uninstall: read the organization's installs", "app", appID, "org", orgID, "error", err)
		return
	}
	if len(installs) > 0 {
		return
	}
	if err := s.store.DeleteAppDependencySettings(orgID, appID); err != nil {
		slog.Warn("app uninstall: delete the app's overrides and bindings", "app", appID, "org", orgID, "error", err)
		return
	}
	if err := s.applyAgentOverrides(); err != nil {
		slog.Warn("app uninstall: update the registry's overrides", "app", appID, "org", orgID, "error", err)
	}
}

// removeAppVersion does removeAppVersionForOrg's removal.
func (s *Server) removeAppVersion(appID, appVersion, orgID string) *appRemovalError {
	install, err := s.store.GetAppInstall(appID, appVersion)
	if errors.Is(err, store.ErrNotFound) {
		return removalError(http.StatusNotFound, "%s %s is not installed", appID, appVersion)
	}
	if err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	}
	if busy, err := s.versionHasActiveUpgrade(appID, appVersion); err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	} else if busy {
		return &appRemovalError{status: http.StatusConflict, message: "a chat update uses this version", body: map[string]interface{}{
			"detail": fmt.Sprintf("a chat is being updated to or from %s %s; try again when it's done", appID, appVersion),
		}}
	}
	removingOrg := firstNonBlank(orgID, install.OrgID)
	if problem, err := uninstallDependencyProblem(s.store, appID, appVersion, removingOrg); err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	} else if problem != "" {
		return &appRemovalError{status: http.StatusConflict, message: "another app needs this version", body: map[string]interface{}{
			"detail": problem, "reason": "app_dependency",
		}}
	}
	others, err := s.store.ListAppOrgBlueprints(install.AppID, install.Version)
	if err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	}
	// An organization other than the owner removes only its blueprint.
	if orgID != "" && install.OrgID != "" && install.OrgID != orgID {
		for _, row := range others {
			if row.OrgID == orgID {
				return s.removeOrgBlueprint(row)
			}
		}
		return removalError(http.StatusNotFound, "%s %s is not installed for this organization", appID, appVersion)
	}

	count, err := s.store.CountGuildsForBlueprint(install.BlueprintID)
	if err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	}
	if count > 0 {
		return &appRemovalError{status: http.StatusConflict, body: map[string]interface{}{
			"detail":      fmt.Sprintf("%d guild(s) use this app; delete them first", count),
			"guild_count": count,
		}}
	}
	// Other organizations still use the files: hand the install to the
	// first of them and keep the folder.
	if len(others) > 0 {
		next := others[0]
		if err := s.store.DeleteBlueprint(install.BlueprintID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return removalError(http.StatusInternalServerError, "delete blueprint: %v", err)
		}
		if err := s.store.UpdateAppInstallOwner(next); err != nil {
			return removalError(http.StatusInternalServerError, "hand over install: %v", err)
		}
		if err := s.store.DeleteAppOrgBlueprint(next.AppID, next.Version, next.OrgID); err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Warn("app uninstall: remove handed-over org blueprint row", "app", next.AppID, "error", err)
		}
		return nil
	}

	// Deactivate the folder first by moving it aside, so a failure below
	// can put it back.
	dir := filepath.Join(applayers.Root(), install.AppID, install.Version)
	aside := filepath.Join(applayers.Root(), install.AppID, ".uninstall-"+install.Version+"-"+randomSuffix())
	moved := false
	if _, statErr := os.Stat(dir); statErr == nil {
		if err := os.Rename(dir, aside); err != nil {
			return removalError(http.StatusInternalServerError, "deactivate app folder: %v", err)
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
		return removalError(http.StatusInternalServerError, "delete blueprint: %v", err)
	}
	if err := s.store.DeleteAppInstall(install.AppID, install.Version); err != nil && !errors.Is(err, store.ErrNotFound) {
		restore()
		return removalError(http.StatusInternalServerError, "delete install record: %v", err)
	}
	if err := s.store.DeleteAppAgentEntries(install.AppID, install.Version); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("app uninstall: delete the version's agents", "app", install.AppID, "version", install.Version, "error", err)
	}
	if moved {
		if err := os.RemoveAll(aside); err != nil {
			slog.Warn("app uninstall: remove app folder", "dir", aside, "error", err)
		}
	}
	_ = os.Remove(filepath.Join(applayers.Root(), install.AppID)) // only if empty
	s.reloadAppLayers()
	return nil
}

// removeOrgBlueprint removes one organization's blueprint for an app
// version another organization installed. The files stay.
func (s *Server) removeOrgBlueprint(row store.AppOrgBlueprint) *appRemovalError {
	count, err := s.store.CountGuildsForBlueprint(row.BlueprintID)
	if err != nil {
		return removalError(http.StatusInternalServerError, "%v", err)
	}
	if count > 0 {
		return &appRemovalError{status: http.StatusConflict, body: map[string]interface{}{
			"detail":      fmt.Sprintf("%d guild(s) use this app; delete them first", count),
			"guild_count": count,
		}}
	}
	if err := s.store.DeleteBlueprint(row.BlueprintID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return removalError(http.StatusInternalServerError, "delete blueprint: %v", err)
	}
	if err := s.store.DeleteAppOrgBlueprint(row.AppID, row.Version, row.OrgID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return removalError(http.StatusInternalServerError, "delete install record: %v", err)
	}
	return nil
}

// versionHasActiveUpgrade reports whether an update in flight moves a chat
// to or from an app version.
func (s *Server) versionHasActiveUpgrade(appID, appVersion string) (bool, error) {
	upgrades, err := s.store.ListActiveAppGuildUpgrades()
	if err != nil {
		return false, err
	}
	for _, upgrade := range upgrades {
		if upgrade.AppID == appID && (upgrade.FromVersion == appVersion || upgrade.ToVersion == appVersion) {
			return true, nil
		}
	}
	return false, nil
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

var errInstalledPackageDamaged = errors.New("installed package damaged")

func (s *Server) exportPackage(blueprintID string) (*app.Package, error) {
	// A blueprint installed from a package exports that package unchanged.
	if install, err := s.store.GetAppInstallForBlueprint(blueprintID); err == nil {
		dir := filepath.Join(applayers.Root(), install.AppID, install.Version)
		pkg, err := app.ReadDir(dir)
		if err != nil {
			// Rebuilding would give an unsigned package with another id, which
			// isn't what was installed.
			return nil, fmt.Errorf("%w: the installed files of %s %s don't match the package (%v); reinstall the app", errInstalledPackageDamaged, install.AppID, install.Version, err)
		}
		return pkg, nil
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

	agents, catalogAgents, platform, err := s.exportAgents(doc.Spec)
	if err != nil {
		return nil, err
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
		Agents:        agents,
		Platform:      platform,
		CatalogAgents: catalogAgents,
	})
}

// exportAgents reads what an exported blueprint's agents need from the app
// version they belong to: its own registry entries and catalog entries by
// class name, and the host's platform entries.
func (s *Server) exportAgents(spec map[string]interface{}) (agents map[string]registry.AgentRegistryEntry, catalog map[string]json.RawMessage, platform map[string]registry.AgentRegistryEntry, err error) {
	reg, err := s.agentRegistry()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load agent registry: %w", err)
	}
	platform = reg.PlatformEntries()
	catalog = map[string]json.RawMessage{}
	var guildSpec protocol.GuildSpec
	if data, err := json.Marshal(spec); err == nil {
		_ = json.Unmarshal(data, &guildSpec)
	}
	appRef := guildSpec.App()
	if appRef == nil {
		return nil, catalog, platform, nil
	}
	agents = reg.AppEntries(*appRef)
	for _, className := range app.SpecAgentClasses(spec) {
		if _, ok := agents[className]; !ok {
			continue
		}
		entry, err := catalogAgentFor(s.store, appRef, className)
		if err != nil {
			continue
		}
		raw, err := catalogAgentDoc(entry)
		if err != nil {
			return nil, nil, nil, err
		}
		catalog[className] = raw
	}
	return agents, catalog, platform, nil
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
