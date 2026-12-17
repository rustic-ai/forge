// Package appstore reads and writes app store catalogs (rustic-store.json)
// and store sources (store.yaml), and fetches catalogs and packages from
// stores without reaching private networks.
package appstore

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
)

const (
	// CatalogFile is the catalog's file name, served beside the store's site.
	CatalogFile = "rustic-store.json"
	// CatalogSchema is the catalog schema version this package reads and
	// writes.
	CatalogSchema = 1
	// MaxCatalogBytes limits a catalog's size.
	MaxCatalogBytes = 5 << 20
)

// Catalog is a store's list of apps and where to download each version.
type Catalog struct {
	Schema      int          `json:"schema"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Homepage    string       `json:"homepage,omitempty"`
	Icon        string       `json:"icon,omitempty"`
	GeneratedAt time.Time    `json:"generated_at"`
	Apps        []CatalogApp `json:"apps"`
	// Dependencies are signed dependency implementations (.rdep packages)
	// an admin can add.
	Dependencies []CatalogDependency `json:"dependencies,omitempty"`
}

// CatalogApp is one app and its versions, newest first.
type CatalogApp struct {
	ID        string         `json:"id"`
	Publisher string         `json:"publisher,omitempty"`
	Listing   CatalogListing `json:"listing"`
	// Page is the app's page on the store's website.
	Page string `json:"page,omitempty"`
	// Created is the day the app was first made (2026-03-10), from its
	// packages; UpdatedAt is when its newest version was packed.
	Created   string           `json:"created,omitempty"`
	UpdatedAt *time.Time       `json:"updated_at,omitempty"`
	Versions  []CatalogVersion `json:"versions"`
}

// CatalogListing is what a store card shows: the newest version's listing,
// trimmed. The full listing is in each package.
type CatalogListing struct {
	Name             string   `json:"name"`
	Tagline          string   `json:"tagline,omitempty"`
	ShortDescription string   `json:"short_description,omitempty"`
	Category         string   `json:"category,omitempty"`
	Tags             []string `json:"tags,omitempty"`
	Icon             string   `json:"icon,omitempty"`
}

// CatalogVersion is one downloadable version of an app.
type CatalogVersion struct {
	Version string `json:"version"`
	// URL is where the package is downloaded from; relative URLs are
	// relative to the catalog.
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`

	ReleasedAt *time.Time `json:"released_at,omitempty"`
	// UpdatedAt is when the version was packed (its manifest's updated_at).
	UpdatedAt    *time.Time        `json:"updated_at,omitempty"`
	Engines      map[string]string `json:"engines,omitempty"`
	ReleaseNotes string            `json:"release_notes,omitempty"`
	Requires     *CatalogRequires  `json:"requires,omitempty"`
	// SignedBy describes the package's signatures as the store's exporter saw
	// them. It is informational: Forge checks the signatures in the package.
	SignedBy []CatalogSigner `json:"signed_by,omitempty"`
	// Yanked, when set, says why this version should no longer be installed.
	Yanked *string `json:"yanked,omitempty"`
}

// CatalogRequires lists the keys and sign-ins a version needs, by label,
// and the dependencies its agents need.
type CatalogRequires struct {
	Secrets []string `json:"secrets"`
	OAuth   []string `json:"oauth"`
	// Needs lists each distinct need (key and type) across the version's
	// agents, so a store can show which apps need each type.
	Needs []CatalogNeed `json:"needs,omitempty"`
}

// CatalogNeed is a dependency an app version's agents need: its key, the
// type it must provide and the capabilities the implementation must have.
type CatalogNeed struct {
	Key          string   `json:"key"`
	Type         string   `json:"type"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// CatalogSigner is one signature on a package, as the exporter checked it.
type CatalogSigner struct {
	Type             string `json:"type"`
	Display          string `json:"display,omitempty"`
	Issuer           string `json:"issuer,omitempty"`
	Subject          string `json:"subject,omitempty"`
	SourceRepository string `json:"source_repository,omitempty"`
	SourceRef        string `json:"source_ref,omitempty"`
	KeyID            string `json:"key_id,omitempty"`
	// Publisher is set when the exporter's trust store vouched for the
	// signer.
	Publisher string `json:"publisher,omitempty"`
}

// CatalogDependency is one dependency implementation and its versions,
// newest first, as apps are listed.
type CatalogDependency struct {
	ID          string `json:"id"`
	Publisher   string `json:"publisher,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	// Versions are the implementation's downloadable .rdep packages.
	Versions []CatalogDependencyVersion `json:"versions"`
}

// CatalogDependencyVersion is one downloadable version of an
// implementation.
type CatalogDependencyVersion struct {
	Version string `json:"version"`
	// URL is where the .rdep package is downloaded from; relative URLs are
	// relative to the catalog.
	URL          string          `json:"url"`
	SHA256       string          `json:"sha256"`
	Size         int64           `json:"size"`
	ProvidedType string          `json:"provided_type"`
	Capabilities []string        `json:"capabilities,omitempty"`
	SignedBy     []CatalogSigner `json:"signed_by,omitempty"`
	// Engines is the implementation's engines (engines.forge), when it has
	// any. A Forge whose version it doesn't accept doesn't list the version.
	Engines map[string]string `json:"engines,omitempty"`
}

// ForgeAccepts reports whether forgeVersion satisfies the version's
// engines.forge. An unreadable range is not accepted.
func (v CatalogDependencyVersion) ForgeAccepts(forgeVersion string) bool {
	ok, err := app.EngineSatisfied(v.Engines[app.EngineForge], forgeVersion)
	return err == nil && ok
}

// DependencyRelease is one version of an implementation with the fields of
// the implementation it belongs to.
type DependencyRelease struct {
	CatalogDependencyVersion
	ID          string
	Publisher   string
	DisplayName string
	Description string
}

// Dependency returns the catalog's entry for an implementation version, or nil.
func (c *Catalog) Dependency(id, version string) *DependencyRelease {
	for _, release := range c.DependencyReleases() {
		if release.ID == id && release.Version == version {
			return &release
		}
	}
	return nil
}

// DependencyReleases lists every version of every implementation.
func (c *Catalog) DependencyReleases() []DependencyRelease {
	var out []DependencyRelease
	for _, dep := range c.Dependencies {
		for _, version := range dep.Versions {
			out = append(out, DependencyRelease{
				CatalogDependencyVersion: version, ID: dep.ID,
				Publisher: dep.Publisher, DisplayName: dep.DisplayName, Description: dep.Description,
			})
		}
	}
	return out
}

// AddDependencyVersion adds a version of an implementation, creating its
// entry when it is the first, and keeps versions newest first.
func (c *Catalog) AddDependencyVersion(dep CatalogDependency, version CatalogDependencyVersion) {
	for i := range c.Dependencies {
		if c.Dependencies[i].ID == dep.ID {
			entry := &c.Dependencies[i]
			entry.Versions = append(entry.Versions, version)
			sortDependencyVersions(entry.Versions)
			// The newest version names, describes and publishes the
			// implementation, whatever order the packages were read in.
			if entry.Versions[0].Version == version.Version {
				entry.Publisher, entry.DisplayName, entry.Description = dep.Publisher, dep.DisplayName, dep.Description
			}
			return
		}
	}
	dep.Versions = []CatalogDependencyVersion{version}
	c.Dependencies = append(c.Dependencies, dep)
	sort.SliceStable(c.Dependencies, func(i, j int) bool { return c.Dependencies[i].ID < c.Dependencies[j].ID })
}

func sortDependencyVersions(versions []CatalogDependencyVersion) {
	sort.SliceStable(versions, func(i, j int) bool {
		return app.CompareVersions(versions[i].Version, versions[j].Version) > 0
	})
}

// Parse decodes and checks a catalog. Apps and versions that are malformed
// are dropped with a warning rather than failing the whole catalog. Versions
// are sorted newest first.
func Parse(data []byte) (*Catalog, []string, error) {
	if len(data) > MaxCatalogBytes {
		return nil, nil, fmt.Errorf("the catalog is larger than %d MiB", MaxCatalogBytes>>20)
	}
	var catalog Catalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, nil, fmt.Errorf("the catalog isn't valid JSON: %w", err)
	}
	if catalog.Schema != CatalogSchema {
		return nil, nil, fmt.Errorf("the catalog has schema %d; this Forge reads schema %d", catalog.Schema, CatalogSchema)
	}
	catalog.Name = strings.TrimSpace(catalog.Name)
	if catalog.Name == "" {
		return nil, nil, fmt.Errorf("the catalog has no name")
	}
	var warnings []string
	seenApps := map[string]bool{}
	apps := make([]CatalogApp, 0, len(catalog.Apps))
	for _, entry := range catalog.Apps {
		if !app.ValidAppID(entry.ID) {
			warnings = append(warnings, fmt.Sprintf("skipped an app with id %q, which isn't a valid app id", entry.ID))
			continue
		}
		if seenApps[entry.ID] {
			warnings = append(warnings, fmt.Sprintf("skipped a second entry for %s", entry.ID))
			continue
		}
		seenApps[entry.ID] = true
		if strings.TrimSpace(entry.Listing.Name) == "" {
			entry.Listing.Name = entry.ID
		}
		seenVersions := map[string]bool{}
		versions := make([]CatalogVersion, 0, len(entry.Versions))
		for _, version := range entry.Versions {
			if problem := checkVersion(version); problem != "" {
				warnings = append(warnings, fmt.Sprintf("skipped %s %s: %s", entry.ID, version.Version, problem))
				continue
			}
			if seenVersions[version.Version] {
				warnings = append(warnings, fmt.Sprintf("skipped a second entry for %s %s", entry.ID, version.Version))
				continue
			}
			seenVersions[version.Version] = true
			version.SHA256 = strings.ToLower(version.SHA256)
			versions = append(versions, version)
		}
		if len(versions) == 0 {
			warnings = append(warnings, fmt.Sprintf("skipped %s, which has no usable versions", entry.ID))
			continue
		}
		sort.SliceStable(versions, func(i, j int) bool {
			return app.CompareVersions(versions[i].Version, versions[j].Version) > 0
		})
		entry.Versions = versions
		apps = append(apps, entry)
	}
	catalog.Apps = apps
	deps, depWarnings := parseDependencies(catalog.Dependencies)
	warnings = append(warnings, depWarnings...)
	catalog.Dependencies = deps
	return &catalog, warnings, nil
}

// parseDependencies checks a catalog's implementations as Parse checks its
// apps: malformed entries and versions are dropped with a warning.
func parseDependencies(entries []CatalogDependency) ([]CatalogDependency, []string) {
	var warnings []string
	seen := map[string]bool{}
	out := make([]CatalogDependency, 0, len(entries))
	for _, dep := range entries {
		switch {
		case !app.ValidAppID(dep.ID):
			warnings = append(warnings, fmt.Sprintf("skipped a dependency with id %q, which isn't a valid id", dep.ID))
			continue
		case seen[dep.ID]:
			warnings = append(warnings, fmt.Sprintf("skipped a second entry for dependency %s", dep.ID))
			continue
		}
		seen[dep.ID] = true
		seenVersions := map[string]bool{}
		versions := make([]CatalogDependencyVersion, 0, len(dep.Versions))
		for _, version := range dep.Versions {
			key := dep.ID + "@" + version.Version
			if problem := checkDependencyVersion(version); problem != "" {
				warnings = append(warnings, fmt.Sprintf("skipped dependency %s: %s", key, problem))
				continue
			}
			if seenVersions[version.Version] {
				warnings = append(warnings, fmt.Sprintf("skipped a second entry for dependency %s", key))
				continue
			}
			seenVersions[version.Version] = true
			version.SHA256 = strings.ToLower(version.SHA256)
			versions = append(versions, version)
		}
		if len(versions) == 0 {
			warnings = append(warnings, fmt.Sprintf("skipped dependency %s, which has no usable versions", dep.ID))
			continue
		}
		sortDependencyVersions(versions)
		dep.Versions = versions
		out = append(out, dep)
	}
	return out, warnings
}

func checkDependencyVersion(version CatalogDependencyVersion) string {
	switch {
	case !app.ValidAppVersion(version.Version):
		return "the version isn't valid"
	case strings.TrimSpace(version.ProvidedType) == "":
		return "it needs a provided_type"
	case strings.TrimSpace(version.URL) == "" || !validSHA256(version.SHA256) || version.Size <= 0:
		return "it needs a URL, a sha256 and a size"
	}
	if _, err := url.Parse(version.URL); err != nil {
		return "its download URL can't be parsed"
	}
	for engine, constraint := range version.Engines {
		if _, err := app.EngineSatisfied(constraint, "0.0.0"); err != nil {
			return fmt.Sprintf("its %s engine range is invalid", engine)
		}
	}
	return ""
}

func checkVersion(version CatalogVersion) string {
	switch {
	case !app.ValidAppVersion(version.Version):
		return "the version isn't valid"
	case strings.TrimSpace(version.URL) == "":
		return "it has no download URL"
	case !validSHA256(version.SHA256):
		return "its sha256 isn't 64 hex characters"
	case version.Size <= 0 || version.Size > app.MaxPackageBytes:
		return fmt.Sprintf("its size must be between 1 byte and %d MiB", app.MaxPackageBytes>>20)
	}
	if _, err := url.Parse(version.URL); err != nil {
		return "its download URL can't be parsed"
	}
	for engine, constraint := range version.Engines {
		if _, err := app.EngineSatisfied(constraint, "0.0.0"); err != nil {
			return fmt.Sprintf("its %s engine range is invalid", engine)
		}
	}
	return ""
}

func validSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Resolve makes every URL in the catalog absolute, relative to base (the
// catalog's own URL). URLs that can't be parsed are cleared.
func (c *Catalog) Resolve(base *url.URL) {
	c.Icon = resolveURL(base, c.Icon)
	c.Homepage = resolveURL(base, c.Homepage)
	for i := range c.Apps {
		entry := &c.Apps[i]
		entry.Page = resolveURL(base, entry.Page)
		entry.Listing.Icon = resolveURL(base, entry.Listing.Icon)
		for j := range entry.Versions {
			entry.Versions[j].URL = resolveURL(base, entry.Versions[j].URL)
		}
	}
	for i := range c.Dependencies {
		for j := range c.Dependencies[i].Versions {
			c.Dependencies[i].Versions[j].URL = resolveURL(base, c.Dependencies[i].Versions[j].URL)
		}
	}
}

func resolveURL(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	parsed, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	return base.ResolveReference(parsed).String()
}

// App returns the catalog's entry for id, or nil.
func (c *Catalog) App(id string) *CatalogApp {
	for i := range c.Apps {
		if c.Apps[i].ID == id {
			return &c.Apps[i]
		}
	}
	return nil
}

// Version returns the entry for version, or nil.
func (a *CatalogApp) Version(version string) *CatalogVersion {
	for i := range a.Versions {
		if a.Versions[i].Version == version {
			return &a.Versions[i]
		}
	}
	return nil
}

// Newest returns the newest version that isn't yanked and whose Forge engine
// range accepts forgeVersion, or nil.
func (a *CatalogApp) Newest(forgeVersion string) *CatalogVersion {
	for i := range a.Versions {
		version := &a.Versions[i]
		if version.Yanked != nil {
			continue
		}
		if ok, err := app.EngineSatisfied(version.Engines[app.EngineForge], forgeVersion); err != nil || !ok {
			continue
		}
		return version
	}
	return nil
}
