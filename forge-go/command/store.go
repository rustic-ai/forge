package command

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/appstore"
)

// GitHubAPIEnv overrides the GitHub API URL store exports read releases
// from (for GitHub Enterprise, and tests).
const GitHubAPIEnv = "FORGE_GITHUB_API_URL"

const (
	formatJekyll = "jekyll"
	formatJSON   = "json"

	generatedListFile = ".rustic-store-generated"
	exportCacheDir    = ".rustic-store-cache"
	maxReleasePages   = 10
)

var (
	storeExportConfig   string
	storeExportOut      string
	storeExportFormat   string
	storeExportTrust    string
	storeExportDomain   bool
	storeExportRequire  string
	storeExportRegistry string
)

// StoreCmd groups the app store commands.
var StoreCmd = &cobra.Command{
	Use:   "store",
	Short: "Build app store sites and catalogs",
}

var storeExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Turn store.yaml and its packages into a store site's data and catalog",
	Long: `Reads store.yaml, collects the packages it lists (files, URLs and the
.rustic assets of GitHub releases), checks each one, and writes:

  rustic-store.json             the catalog Forge reads when the store is added
  packages/<id>-<version>.rustic the packages (unless host_packages is false)
  assets/apps/<id>/...          icons and screenshots
  _apps/<id>.md, _data/store.json  pages and data for the Jekyll theme
                                   (--format jekyll, the default)
  apps/<id>.json                 the same data as JSON (--format json)
  dependencies/<id>-<version>.rdep  the dependency implementations store.yaml
                                    lists under dependencies:

Files it wrote on an earlier run and no longer writes are removed; it never
touches other files. Set GITHUB_TOKEN to raise GitHub's rate limit.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		host := &app.Host{}
		if storeExportRegistry != "" {
			loaded, warnings := app.LoadHost(storeExportRegistry)
			for _, warning := range warnings {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			host = loaded
		}
		return exportStore(cmd.Context(), storeExportOptions{
			ConfigPath:  storeExportConfig,
			OutDir:      storeExportOut,
			Format:      storeExportFormat,
			TrustPath:   storeExportTrust,
			DomainCheck: storeExportDomain,
			Require:     storeExportRequire,
			Host:        host,
			Client:      appstore.NewClient(),
			Out:         cmd.OutOrStdout(),
			Warn:        cmd.ErrOrStderr(),
		})
	},
}

func init() {
	storeExportCmd.Flags().StringVar(&storeExportConfig, "config", "store.yaml", "the store's source file")
	storeExportCmd.Flags().StringVar(&storeExportOut, "out", ".", "the site folder to write into")
	storeExportCmd.Flags().StringVar(&storeExportFormat, "format", formatJekyll, "jekyll or json")
	storeExportCmd.Flags().StringVar(&storeExportTrust, "trust", "", "trusted publishers file, so pages can say who verified a publisher")
	storeExportCmd.Flags().BoolVar(&storeExportDomain, "domain-check", false, "also check publishers' /.well-known/rustic-publisher.json")
	storeExportCmd.Flags().StringVar(&storeExportRequire, "require", requireNone, "fail unless every package is at least: none, signed or verified")
	storeExportCmd.Flags().StringVar(&storeExportRegistry, "registry", "", "host agent registry, to describe agents the apps take from the host")
	storeExportCmd.SilenceUsage = true
	StoreCmd.AddCommand(storeExportCmd)
	RootCmd.AddCommand(StoreCmd)
}

type storeExportOptions struct {
	ConfigPath  string
	OutDir      string
	Format      string
	TrustPath   string
	DomainCheck bool
	Require     string
	Host        *app.Host
	Client      *appstore.Client
	Out         io.Writer
	Warn        io.Writer
	// Now is when the catalog was generated (tests fix it).
	Now time.Time
}

// collected is one package and where it came from.
type collected struct {
	data       []byte
	origin     string // for messages
	sourceURL  string // set for url and github_releases sources
	releasedAt *time.Time
}

// exportedVersion is one package after checking.
type exportedVersion struct {
	pkg    *app.Package
	src    collected
	sha256 string
	trust  signing.TrustResult
	report app.Report
}

// Page data. JSON is valid YAML, so the same structs are Jekyll front
// matter and the json format's files.

type pageListing struct {
	Name             string   `json:"name"`
	Tagline          string   `json:"tagline,omitempty"`
	ShortDescription string   `json:"short_description,omitempty"`
	Category         string   `json:"category,omitempty"`
	Tags             []string `json:"tags"`
	GreatFor         []string `json:"great_for"`
	Icon             string   `json:"icon,omitempty"`
	Screenshots      []string `json:"screenshots"`
}

type pageTrust struct {
	Status    string `json:"status"`
	Publisher string `json:"publisher,omitempty"`
	Signer    string `json:"signer,omitempty"`
	Type      string `json:"type,omitempty"`
	Source    string `json:"source,omitempty"`
	Problem   string `json:"problem,omitempty"`
}

type pageVersion struct {
	Version          string            `json:"version"`
	ReleasedAt       *time.Time        `json:"released_at,omitempty"`
	UpdatedAt        *time.Time        `json:"updated_at,omitempty"`
	Size             int64             `json:"size"`
	SHA256           string            `json:"sha256"`
	Download         string            `json:"download"`
	Engines          map[string]string `json:"engines"`
	ReleaseNotesHTML string            `json:"release_notes_html,omitempty"`
	Yanked           *string           `json:"yanked,omitempty"`
	Trust            pageTrust         `json:"trust"`
}

type pageRequirements struct {
	Secrets []string `json:"secrets"`
	OAuth   []string `json:"oauth"`
}

type pageApp struct {
	// Jekyll fields; left out of the json format.
	Layout           string `json:"layout,omitempty"`
	Title            string `json:"title,omitempty"`
	Permalink        string `json:"permalink,omitempty"`
	RenderWithLiquid *bool  `json:"render_with_liquid,omitempty"`

	AppID           string            `json:"app_id"`
	Publisher       string            `json:"publisher,omitempty"`
	Page            string            `json:"page"`
	Listing         pageListing       `json:"listing"`
	DescriptionHTML string            `json:"description_html,omitempty"`
	Newest          string            `json:"newest"`
	Created         string            `json:"created,omitempty"`
	UpdatedAt       *time.Time        `json:"updated_at,omitempty"`
	Trust           pageTrust         `json:"trust"`
	Requirements    pageRequirements  `json:"requirements"`
	Agents          []app.AgentAccess `json:"agents"`
	Software        *app.SBOMSummary  `json:"software,omitempty"`
	Versions        []pageVersion     `json:"versions"`
	Exposure        string            `json:"exposure,omitempty"`
	StarterPrompts  []string          `json:"starter_prompts"`
}

type siteCard struct {
	AppID            string     `json:"app_id"`
	Name             string     `json:"name"`
	Tagline          string     `json:"tagline,omitempty"`
	ShortDescription string     `json:"short_description,omitempty"`
	Category         string     `json:"category,omitempty"`
	Tags             []string   `json:"tags"`
	Icon             string     `json:"icon,omitempty"`
	Page             string     `json:"page"`
	Newest           string     `json:"newest"`
	Created          string     `json:"created,omitempty"`
	UpdatedAt        *time.Time `json:"updated_at,omitempty"`
	Publisher        string     `json:"publisher,omitempty"`
	Trust            string     `json:"trust"`
}

type siteData struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Homepage    string     `json:"homepage,omitempty"`
	Icon        string     `json:"icon,omitempty"`
	URL         string     `json:"url,omitempty"`
	Catalog     string     `json:"catalog"`
	GeneratedAt time.Time  `json:"generated_at"`
	Categories  []string   `json:"categories"`
	Apps        []siteCard `json:"apps"`
}

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

// markdownHTML renders Markdown without raw HTML (goldmark drops it unless
// told otherwise) and without dangerous link schemes.
func markdownHTML(source string) string {
	if strings.TrimSpace(source) == "" {
		return ""
	}
	var out bytes.Buffer
	if err := markdown.Convert([]byte(source), &out); err != nil {
		return ""
	}
	return out.String()
}

func exportStore(ctx context.Context, opts storeExportOptions) error {
	if opts.Format == "" {
		opts.Format = formatJekyll
	}
	if opts.Format != formatJekyll && opts.Format != formatJSON {
		return fmt.Errorf("unknown --format %q (use jekyll or json)", opts.Format)
	}
	require := strings.ToLower(strings.TrimSpace(opts.Require))
	switch require {
	case "", requireNone, requireSigned, requireVerified:
	default:
		return fmt.Errorf("unknown --require %q (use none, signed or verified)", opts.Require)
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	if opts.Host == nil {
		opts.Host = &app.Host{}
	}
	data, err := os.ReadFile(opts.ConfigPath)
	if err != nil {
		return err
	}
	config, err := appstore.ParseConfig(data)
	if err != nil {
		return err
	}
	baseDir := filepath.Dir(opts.ConfigPath)
	outDir, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	sources, err := collectPackages(ctx, opts, config, baseDir, outDir)
	if err != nil {
		return err
	}

	evaluator := &signing.Evaluator{Store: &signing.TrustStore{}}
	if opts.TrustPath != "" {
		trustStore, err := signing.LoadTrustStores([]string{opts.TrustPath})
		if err != nil {
			return err
		}
		evaluator.Store = trustStore
	}
	if opts.DomainCheck {
		evaluator.Domain = signing.NewDomainVerifier()
	}

	// Check every package; group versions by app.
	byApp := map[string][]*exportedVersion{}
	seen := map[string]*exportedVersion{}
	left := map[string]bool{}
	for _, src := range sources {
		pkg, err := app.Read(src.data)
		if err != nil {
			return fmt.Errorf("%s: %w", src.origin, err)
		}
		// An unlisted app's packages are left out before anything else is
		// checked, so one the store doesn't list can't fail the export.
		if !config.Lists(pkg.Manifest.ID) {
			left[pkg.Manifest.ID] = true
			continue
		}
		sum := sha256.Sum256(src.data)
		version := &exportedVersion{pkg: pkg, src: src, sha256: hex.EncodeToString(sum[:])}
		key := pkg.Manifest.ID + "@" + pkg.Manifest.Version
		if previous, ok := seen[key]; ok {
			if previous.sha256 != version.sha256 {
				return fmt.Errorf("%s and %s are both %s %s but differ; a version must not change once published",
					previous.src.origin, src.origin, pkg.Manifest.ID, pkg.Manifest.Version)
			}
			continue
		}
		seen[key] = version
		manifest, err := pkg.ManifestJSON()
		if err != nil {
			return err
		}
		signatures := map[string][]byte{}
		for _, name := range pkg.SignatureNames() {
			signatures[name] = pkg.Signature(name)
		}
		version.trust = evaluator.Evaluate(ctx, pkg.Manifest.ID, manifest, signatures, nil)
		if err := checkRequirement(version.trust, require); err != nil {
			return fmt.Errorf("%s (%s %s): %w", src.origin, pkg.Manifest.ID, pkg.Manifest.Version, err)
		}
		version.report = app.Check(pkg, opts.Host)
		byApp[pkg.Manifest.ID] = append(byApp[pkg.Manifest.ID], version)
	}
	for key := range config.Yanked {
		id, _, _ := strings.Cut(key, "@")
		if seen[key] == nil && config.Lists(id) {
			_, _ = fmt.Fprintf(opts.Warn, "warning: yanked %s matches no package\n", key)
		}
	}

	ids := make([]string, 0, len(byApp))
	for id := range byApp {
		ids = append(ids, id)
		sort.SliceStable(byApp[id], func(i, j int) bool {
			return app.CompareVersions(byApp[id][i].pkg.Manifest.Version, byApp[id][j].pkg.Manifest.Version) > 0
		})
	}
	sort.Strings(ids)

	w := &siteWriter{root: outDir, written: map[string]bool{}}
	catalog := appstore.Catalog{
		Schema: appstore.CatalogSchema, Name: config.Name, Description: config.Description,
		Homepage: config.Homepage, Icon: config.Icon, GeneratedAt: opts.Now, Apps: []appstore.CatalogApp{},
	}
	site := siteData{
		Name: config.Name, Description: config.Description, Homepage: config.Homepage, Icon: config.Icon,
		URL: config.URL, Catalog: appstore.CatalogFile, GeneratedAt: opts.Now, Categories: []string{}, Apps: []siteCard{},
	}
	categories := map[string]bool{}
	versionCount := 0
	for _, id := range ids {
		versions := byApp[id]
		page, entry, err := exportApp(w, config, opts, versions)
		if err != nil {
			return err
		}
		versionCount += len(versions)
		catalog.Apps = append(catalog.Apps, entry)
		site.Apps = append(site.Apps, siteCard{
			AppID: id, Name: page.Listing.Name, Tagline: page.Listing.Tagline, ShortDescription: page.Listing.ShortDescription,
			Category: page.Listing.Category, Tags: page.Listing.Tags, Icon: page.Listing.Icon, Page: page.Page,
			Newest: page.Newest, Created: page.Created, UpdatedAt: page.UpdatedAt, Publisher: page.Publisher, Trust: page.Trust.Status,
		})
		if page.Listing.Category != "" && !categories[page.Listing.Category] {
			categories[page.Listing.Category] = true
			site.Categories = append(site.Categories, page.Listing.Category)
		}
		if err := writePage(w, opts.Format, page); err != nil {
			return err
		}
	}
	sort.Strings(site.Categories)
	sort.SliceStable(site.Apps, func(i, j int) bool {
		return strings.ToLower(site.Apps[i].Name) < strings.ToLower(site.Apps[j].Name)
	})

	dependencyCount, err := exportDependencies(ctx, w, config, baseDir, evaluator, require, &catalog)
	if err != nil {
		return err
	}

	catalogJSON, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return err
	}
	// The catalog must read back as written.
	if _, _, err := appstore.Parse(catalogJSON); err != nil {
		return fmt.Errorf("the generated catalog doesn't parse: %w", err)
	}
	if err := w.write(appstore.CatalogFile, append(catalogJSON, '\n')); err != nil {
		return err
	}
	if opts.Format == formatJekyll {
		siteJSON, err := json.MarshalIndent(site, "", "  ")
		if err != nil {
			return err
		}
		if err := w.write("_data/store.json", append(siteJSON, '\n')); err != nil {
			return err
		}
	}
	removed, err := w.finish()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(opts.Out, "Exported %d app(s), %d version(s) to %s", len(ids), versionCount, outDir)
	if dependencyCount > 0 {
		_, _ = fmt.Fprintf(opts.Out, " and %d dependency implementation(s)", dependencyCount)
	}
	if len(left) > 0 {
		_, _ = fmt.Fprintf(opts.Out, " (left out %d unlisted app(s))", len(left))
	}
	if removed > 0 {
		_, _ = fmt.Fprintf(opts.Out, " (removed %d stale file(s))", removed)
	}
	_, _ = fmt.Fprintln(opts.Out)
	return nil
}

func trustSummary(result signing.TrustResult) pageTrust {
	summary := pageTrust{Status: result.Status, Publisher: result.Publisher, Source: result.Source, Problem: result.Problem}
	if signer := result.Signer; signer != nil {
		summary.Signer, summary.Type = signer.Display, signer.Type
	}
	return summary
}

func catalogSigners(result signing.TrustResult) []appstore.CatalogSigner {
	signers := []appstore.CatalogSigner{}
	for _, checked := range result.Signatures {
		signer := checked.Signer
		if signer == nil {
			continue
		}
		entry := appstore.CatalogSigner{
			Type: signer.Type, Display: signer.Display, Issuer: signer.Issuer, Subject: signer.Subject,
			SourceRepository: signer.SourceRepository, SourceRef: signer.SourceRef,
		}
		if signer.Type == "ed25519" {
			entry.KeyID = signer.Identity
		}
		if result.Status == signing.StatusVerified && result.Signer != nil && result.Signer.Identity == signer.Identity {
			entry.Publisher = result.Publisher
		}
		signers = append(signers, entry)
	}
	return signers
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

var imageExtensions = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true}

// copyAsset copies an image from the package into assets/apps/<id>/ and
// returns its site path, or "" when the package doesn't have it.
func copyAsset(w *siteWriter, pkg *app.Package, name, target string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	ext := strings.ToLower(path.Ext(name))
	if !imageExtensions[ext] {
		return "", nil
	}
	data := pkg.File(path.Join("assets", strings.TrimPrefix(name, "assets/")))
	if data == nil {
		data = pkg.File(name)
	}
	if data == nil {
		return "", nil
	}
	rel := path.Join("assets", "apps", pkg.Manifest.ID, target+ext)
	if err := w.write(rel, data); err != nil {
		return "", err
	}
	return rel, nil
}

// exportApp writes an app's packages and images and returns its page data
// and catalog entry. versions are newest first.
func exportApp(w *siteWriter, config *appstore.Config, opts storeExportOptions, versions []*exportedVersion) (pageApp, appstore.CatalogApp, error) {
	newest := versions[0]
	pkg := newest.pkg
	id := pkg.Manifest.ID
	listing := pkg.Manifest.Listing

	page := pageApp{
		AppID: id, Publisher: pkg.Manifest.Publisher, Page: "apps/" + id + "/", Newest: pkg.Manifest.Version,
		DescriptionHTML: markdownHTML(listing.Description), Trust: trustSummary(newest.trust),
		Listing: pageListing{
			Name: valueOr(listing.Name, id), Tagline: listing.Tagline, ShortDescription: listing.ShortDescription,
			Category: listing.Category, Tags: nonNil(listing.Tags), GreatFor: nonNil(listing.GreatFor), Screenshots: []string{},
		},
		Requirements:   pageRequirements{Secrets: []string{}, OAuth: []string{}},
		Agents:         app.AgentAccesses(pkg, opts.Host, newest.report.SharedAgents),
		Versions:       []pageVersion{},
		Exposure:       pkg.Manifest.Blueprint.Exposure,
		StarterPrompts: nonNil(pkg.Manifest.Blueprint.StarterPrompts),
		Created:        appCreated(versions),
		UpdatedAt:      versionUpdated(newest),
	}
	if opts.Format == formatJekyll {
		noLiquid := false
		page.Layout, page.Title, page.Permalink, page.RenderWithLiquid = "app", page.Listing.Name, "/"+page.Page, &noLiquid
	}
	for _, secret := range newest.report.Requirements.Secrets {
		page.Requirements.Secrets = append(page.Requirements.Secrets, valueOr(secret.Label, secret.Key))
	}
	for _, need := range newest.report.Requirements.OAuth {
		page.Requirements.OAuth = append(page.Requirements.OAuth, valueOr(need.Label, need.Provider))
	}
	if bom, err := pkg.ReadSBOM(); err == nil && bom != nil {
		page.Software = app.SummarizeSBOM(bom)
	}

	icon, err := copyAsset(w, pkg, listing.Icon, "icon")
	if err != nil {
		return page, appstore.CatalogApp{}, err
	}
	page.Listing.Icon = icon
	for i, screenshot := range listing.Screenshots {
		rel, err := copyAsset(w, pkg, screenshot, fmt.Sprintf("screenshots/%d", i+1))
		if err != nil {
			return page, appstore.CatalogApp{}, err
		}
		if rel != "" {
			page.Listing.Screenshots = append(page.Listing.Screenshots, rel)
		}
	}

	entry := appstore.CatalogApp{
		ID: id, Publisher: pkg.Manifest.Publisher, Page: page.Page, Versions: []appstore.CatalogVersion{},
		Created: page.Created, UpdatedAt: page.UpdatedAt,
		Listing: appstore.CatalogListing{
			Name: page.Listing.Name, Tagline: listing.Tagline, ShortDescription: listing.ShortDescription,
			Category: listing.Category, Tags: listing.Tags, Icon: icon,
		},
	}
	for _, version := range versions {
		manifest := version.pkg.Manifest
		download := version.src.sourceURL
		if config.HostsPackages() {
			download = path.Join("packages", manifest.PackageFileName())
			if err := w.write(download, version.src.data); err != nil {
				return page, entry, err
			}
		} else if download == "" {
			return page, entry, fmt.Errorf("%s has no URL to link to; host_packages: false needs url or github_releases sources", version.src.origin)
		}
		var yanked *string
		if reason, ok := config.Yanked[manifest.ID+"@"+manifest.Version]; ok {
			reason = valueOr(strings.TrimSpace(reason), "withdrawn by the store")
			yanked = &reason
		}
		engines := manifest.Engines
		if engines == nil {
			engines = map[string]string{}
		}
		requires := &appstore.CatalogRequires{Secrets: []string{}, OAuth: []string{}}
		for _, secret := range version.report.Requirements.Secrets {
			requires.Secrets = append(requires.Secrets, valueOr(secret.Label, secret.Key))
		}
		for _, need := range version.report.Requirements.OAuth {
			requires.OAuth = append(requires.OAuth, valueOr(need.Label, need.Provider))
		}
		needs, err := version.pkg.ResolvedNeeds(opts.Host)
		if err != nil {
			return page, entry, fmt.Errorf("%s %s: read its needs: %w", manifest.ID, manifest.Version, err)
		}
		for _, need := range needs {
			catalogNeed := appstore.CatalogNeed{Key: need.Key, Type: need.Type}
			if len(need.Capabilities) > 0 {
				catalogNeed.Capabilities = need.Capabilities
			}
			requires.Needs = append(requires.Needs, catalogNeed)
		}
		entry.Versions = append(entry.Versions, appstore.CatalogVersion{
			Version: manifest.Version, URL: download, SHA256: version.sha256, Size: int64(len(version.src.data)),
			ReleasedAt: version.src.releasedAt, UpdatedAt: manifest.UpdatedAt, Engines: engines, ReleaseNotes: manifest.Listing.ReleaseNotes,
			Requires: requires, SignedBy: catalogSigners(version.trust), Yanked: yanked,
		})
		page.Versions = append(page.Versions, pageVersion{
			Version: manifest.Version, ReleasedAt: version.src.releasedAt, UpdatedAt: manifest.UpdatedAt, Size: int64(len(version.src.data)),
			SHA256: version.sha256, Download: download, Engines: engines,
			ReleaseNotesHTML: markdownHTML(manifest.Listing.ReleaseNotes), Yanked: yanked, Trust: trustSummary(version.trust),
		})
	}
	return page, entry, nil
}

// appCreated is the day an app was first made: the newest version's
// created, else the newest older version's that has one (packages from
// before the field have none).
func appCreated(versions []*exportedVersion) string {
	for _, version := range versions {
		if created := version.pkg.Manifest.Created; created != nil {
			return created.String()
		}
	}
	return ""
}

// versionUpdated is when a version was packed, else when it was released.
func versionUpdated(version *exportedVersion) *time.Time {
	if version.pkg.Manifest.UpdatedAt != nil {
		return version.pkg.Manifest.UpdatedAt
	}
	return version.src.releasedAt
}

func writePage(w *siteWriter, format string, page pageApp) error {
	data, err := json.MarshalIndent(page, "", "  ")
	if err != nil {
		return err
	}
	if format == formatJSON {
		return w.write(path.Join("apps", page.AppID+".json"), append(data, '\n'))
	}
	// JSON is YAML, so it is the page's front matter as is.
	var body bytes.Buffer
	body.WriteString("---\n")
	body.Write(data)
	body.WriteString("\n---\n")
	return w.write(path.Join("_apps", page.AppID+".md"), body.Bytes())
}

// collectPackages reads every package store.yaml lists.
func collectPackages(ctx context.Context, opts storeExportOptions, config *appstore.Config, baseDir, outDir string) ([]collected, error) {
	var out []collected
	for _, source := range config.Packages {
		switch {
		case source.Path != "":
			pattern := source.Path
			if !filepath.IsAbs(pattern) {
				pattern = filepath.Join(baseDir, pattern)
			}
			matches, err := filepath.Glob(pattern)
			if err != nil {
				return nil, fmt.Errorf("packages path %q: %w", source.Path, err)
			}
			if len(matches) == 0 {
				_, _ = fmt.Fprintf(opts.Warn, "warning: packages path %q matches no files\n", source.Path)
			}
			sort.Strings(matches)
			for _, match := range matches {
				if info, err := os.Stat(match); err != nil || info.IsDir() {
					continue
				}
				data, err := os.ReadFile(match)
				if err != nil {
					return nil, err
				}
				out = append(out, collected{data: data, origin: match})
			}
		case source.URL != "":
			data, err := cachedDownload(ctx, opts.Client, outDir, source.URL, 0)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", source.URL, err)
			}
			out = append(out, collected{data: data, origin: source.URL, sourceURL: source.URL})
		case source.GitHubReleases != "":
			found, err := githubReleasePackages(ctx, opts, source.GitHubReleases, outDir)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}

type githubRelease struct {
	TagName     string     `json:"tag_name"`
	Draft       bool       `json:"draft"`
	PublishedAt *time.Time `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		Size               int64  `json:"size"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func githubReleasePackages(ctx context.Context, opts storeExportOptions, repo, outDir string) ([]collected, error) {
	api := strings.TrimRight(valueOr(os.Getenv(GitHubAPIEnv), "https://api.github.com"), "/")
	header := http.Header{"Accept": {"application/vnd.github+json"}, "X-GitHub-Api-Version": {"2022-11-28"}}
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	var out []collected
	for page := 1; page <= maxReleasePages; page++ {
		listURL := fmt.Sprintf("%s/repos/%s/releases?per_page=100&page=%d", api, repo, page)
		data, err := opts.Client.Get(ctx, listURL, header, 8<<20)
		if err != nil {
			return nil, fmt.Errorf("listing %s's releases: %w", repo, err)
		}
		var releases []githubRelease
		if err := json.Unmarshal(data, &releases); err != nil {
			return nil, fmt.Errorf("listing %s's releases: %w", repo, err)
		}
		for _, release := range releases {
			if release.Draft {
				continue
			}
			for _, asset := range release.Assets {
				if !strings.HasSuffix(asset.Name, ".rustic") {
					continue
				}
				if asset.Size <= 0 || asset.Size > app.MaxPackageBytes {
					_, _ = fmt.Fprintf(opts.Warn, "warning: skipping %s from %s %s: its size is out of range\n", asset.Name, repo, release.TagName)
					continue
				}
				data, err := cachedDownload(ctx, opts.Client, outDir, asset.BrowserDownloadURL, asset.Size)
				if err != nil {
					return nil, fmt.Errorf("%s from %s %s: %w", asset.Name, repo, release.TagName, err)
				}
				out = append(out, collected{
					data: data, origin: fmt.Sprintf("%s from %s %s", asset.Name, repo, release.TagName),
					sourceURL: asset.BrowserDownloadURL, releasedAt: release.PublishedAt,
				})
			}
		}
		if len(releases) < 100 {
			break
		}
	}
	return out, nil
}

// cachedDownload fetches a package, keeping a copy in the output folder's
// cache (Jekyll leaves dot folders out of the site). A cached copy is used
// when its size matches; with size 0 the size isn't known and the cache is
// used as is.
func cachedDownload(ctx context.Context, client *appstore.Client, outDir, rawURL string, size int64) ([]byte, error) {
	sum := sha256.Sum256([]byte(rawURL))
	cachePath := filepath.Join(outDir, exportCacheDir, hex.EncodeToString(sum[:])+".rustic")
	if data, err := os.ReadFile(cachePath); err == nil && (size == 0 || int64(len(data)) == size) {
		return data, nil
	}
	data, err := client.Get(ctx, rawURL, http.Header{"Accept": {"application/octet-stream"}}, app.MaxPackageBytes)
	if err != nil {
		return nil, err
	}
	if size > 0 && int64(len(data)) != size {
		return nil, fmt.Errorf("downloaded %d bytes, expected %d", len(data), size)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err == nil {
		_ = writeFileAtomic(cachePath, data)
	}
	return data, nil
}

// siteWriter writes generated files and remembers them, so a later export
// removes the ones it no longer writes and nothing else.
type siteWriter struct {
	root    string
	written map[string]bool
}

func (w *siteWriter) write(rel string, data []byte) error {
	rel = path.Clean(filepath.ToSlash(rel))
	if rel == "." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return fmt.Errorf("refusing to write outside the site: %s", rel)
	}
	full := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if existing, err := os.ReadFile(full); err == nil && bytes.Equal(existing, data) {
		w.written[rel] = true
		return nil
	}
	if err := writeFileAtomic(full, data); err != nil {
		return err
	}
	w.written[rel] = true
	return nil
}

// finish removes files the previous export wrote that this one didn't, and
// records this export's files.
func (w *siteWriter) finish() (int, error) {
	listPath := filepath.Join(w.root, generatedListFile)
	removed := 0
	if file, err := os.Open(listPath); err == nil {
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			rel := path.Clean(strings.TrimSpace(scanner.Text()))
			if rel == "." || rel == "" || strings.HasPrefix(rel, "../") || path.IsAbs(rel) || w.written[rel] {
				continue
			}
			full := filepath.Join(w.root, filepath.FromSlash(rel))
			if err := os.Remove(full); err == nil {
				removed++
				removeEmptyParents(w.root, filepath.Dir(full))
			} else if !errors.Is(err, os.ErrNotExist) {
				_ = file.Close()
				return removed, err
			}
		}
		_ = file.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	files := make([]string, 0, len(w.written))
	for rel := range w.written {
		files = append(files, rel)
	}
	sort.Strings(files)
	return removed, writeFileAtomic(listPath, []byte(strings.Join(files, "\n")+"\n"))
}

func removeEmptyParents(root, dir string) {
	for dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// exportDependencies copies the .rdep packages store.yaml lists into
// dependencies/ and adds them to the catalog. Each must read, and meet the
// export's --require.
func exportDependencies(ctx context.Context, w *siteWriter, config *appstore.Config, baseDir string, evaluator *signing.Evaluator, require string, catalog *appstore.Catalog) (int, error) {
	seen := map[string]string{}
	count := 0
	for _, pattern := range config.Dependencies {
		matches, err := filepath.Glob(filepath.Join(baseDir, filepath.FromSlash(pattern)))
		if err != nil {
			return 0, fmt.Errorf("dependencies: %w", err)
		}
		if len(matches) == 0 {
			return 0, fmt.Errorf("dependencies: %s matches no file", pattern)
		}
		sort.Strings(matches)
		for _, file := range matches {
			data, err := os.ReadFile(file)
			if err != nil {
				return 0, err
			}
			pkg, err := readDepPackage(data)
			if err != nil {
				return 0, fmt.Errorf("%s: %w", file, err)
			}
			manifest, err := pkg.ManifestJSON()
			if err != nil {
				return 0, err
			}
			trust := evaluator.Evaluate(ctx, pkg.Manifest.ID, manifest, pkg.Signatures(), nil)
			if err := checkRequirement(trust, require); err != nil {
				return 0, fmt.Errorf("%s (%s %s): %w", file, pkg.Manifest.ID, pkg.Manifest.Version, err)
			}
			sum := sha256.Sum256(data)
			digest := hex.EncodeToString(sum[:])
			key := pkg.Manifest.ID + "@" + pkg.Manifest.Version
			if previous, ok := seen[key]; ok {
				if previous != digest {
					return 0, fmt.Errorf("two different packages are both dependency %s; a version must not change once published", key)
				}
				continue
			}
			seen[key] = digest
			rel := path.Join("dependencies", pkg.FileName())
			if path.Dir(rel) != "dependencies" {
				return 0, fmt.Errorf("%s: refusing to write %s outside dependencies/", file, pkg.FileName())
			}
			if err := w.write(rel, data); err != nil {
				return 0, err
			}
			catalog.AddDependencyVersion(appstore.CatalogDependency{
				ID: pkg.Manifest.ID, Publisher: dependencyPublisher(pkg.Implementation.Publisher, trust.Publisher),
				DisplayName: pkg.Implementation.DisplayName, Description: pkg.Implementation.Description,
			}, appstore.CatalogDependencyVersion{
				Version: pkg.Manifest.Version, URL: rel, SHA256: digest, Size: int64(len(data)),
				ProvidedType: pkg.Manifest.ProvidedType, Capabilities: append([]string(nil), pkg.Implementation.Capabilities...),
				SignedBy: catalogSigners(trust), Engines: pkg.Manifest.Engines,
			})
			count++
		}
	}
	return count, nil
}

// dependencyPublisher is the publisher a store lists for an implementation:
// the one it names, as an app's manifest does, or else the trusted signer's.
func dependencyPublisher(named, signer string) string {
	if named = strings.TrimSpace(named); named != "" {
		return named
	}
	return signer
}
