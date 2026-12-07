package appstore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/app"
)

// ConfigSchema is the store.yaml schema version this package reads.
const ConfigSchema = 1

var githubRepoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Config is a store's source file, store.yaml.
type Config struct {
	Schema      int    `yaml:"schema"`
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Homepage    string `yaml:"homepage"`
	// Icon is a path in the site, such as assets/store-icon.png.
	Icon string `yaml:"icon"`
	// URL is where the site is served.
	URL      string          `yaml:"url"`
	Packages []PackageSource `yaml:"packages"`
	// Dependencies are paths or globs, relative to store.yaml, of signed
	// dependency implementation packages (.rdep) the store publishes.
	Dependencies []string `yaml:"dependencies"`
	// Yanked maps "id@version" to why that version shouldn't be installed.
	Yanked map[string]string `yaml:"yanked"`
	// Unlisted maps an app id to why the store leaves the app out: none of
	// its packages are listed, whatever source they come from.
	Unlisted map[string]string `yaml:"unlisted"`
	// HostPackages copies packages into the site (the default). When false,
	// the catalog links to where each package came from.
	HostPackages *bool `yaml:"host_packages"`
}

// PackageSource is one place packages come from. Exactly one field is set.
type PackageSource struct {
	// Path is a file or glob, relative to store.yaml.
	Path string `yaml:"path,omitempty"`
	// GitHubReleases is "owner/repo": every .rustic asset of every release.
	GitHubReleases string `yaml:"github_releases,omitempty"`
	// URL is one package.
	URL string `yaml:"url,omitempty"`
}

// ParseConfig decodes store.yaml strictly: unknown keys are errors.
func ParseConfig(data []byte) (*Config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var config Config
	if err := decoder.Decode(&config); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("store.yaml is empty")
		}
		return nil, fmt.Errorf("store.yaml: %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return &config, nil
}

// Validate checks the config.
func (c *Config) Validate() error {
	if c.Schema != ConfigSchema {
		return fmt.Errorf("store.yaml: schema must be %d", ConfigSchema)
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("store.yaml: name is required")
	}
	if c.URL != "" {
		parsed, err := url.Parse(c.URL)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return fmt.Errorf("store.yaml: url must be an http(s) URL")
		}
	}
	for i, source := range c.Packages {
		set := 0
		for _, value := range []string{source.Path, source.GitHubReleases, source.URL} {
			if strings.TrimSpace(value) != "" {
				set++
			}
		}
		if set != 1 {
			return fmt.Errorf("store.yaml: packages[%d] must set exactly one of path, github_releases and url", i)
		}
		if source.GitHubReleases != "" && !githubRepoPattern.MatchString(source.GitHubReleases) {
			return fmt.Errorf("store.yaml: packages[%d].github_releases must be owner/repo", i)
		}
		if source.URL != "" {
			parsed, err := url.Parse(source.URL)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				return fmt.Errorf("store.yaml: packages[%d].url must be an https URL", i)
			}
		}
	}
	for key := range c.Yanked {
		id, version, ok := strings.Cut(key, "@")
		if !ok || !app.ValidAppID(id) || !app.ValidAppVersion(version) {
			return fmt.Errorf("store.yaml: yanked key %q must be <app id>@<version>", key)
		}
	}
	for id := range c.Unlisted {
		if !app.ValidAppID(id) {
			return fmt.Errorf("store.yaml: unlisted key %q must be an app id", id)
		}
	}
	return nil
}

// Lists reports whether the store lists the app: false when it's unlisted.
func (c *Config) Lists(appID string) bool {
	_, unlisted := c.Unlisted[appID]
	return !unlisted
}

// HostsPackages reports whether packages are copied into the site.
func (c *Config) HostsPackages() bool {
	return c.HostPackages == nil || *c.HostPackages
}
