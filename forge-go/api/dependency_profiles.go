package api

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"gopkg.in/yaml.v3"
)

type dependencyCatalogMetadata struct {
	DisplayName  string   `yaml:"display_name"`
	Description  string   `yaml:"description"`
	Provider     string   `yaml:"provider"`
	ManagedBy    string   `yaml:"managed_by"`
	Capabilities []string `yaml:"capabilities"`
	Aliases      []string `yaml:"aliases"`
	Selectable   *bool    `yaml:"selectable"`
}

type configuredDependencyProfile struct {
	ClassName    string                          `yaml:"class_name"`
	ProvidedType string                          `yaml:"provided_type"`
	Properties   map[string]interface{}          `yaml:"properties"`
	Catalog      dependencyCatalogMetadata       `yaml:"catalog"`
	Requirements protocol.CredentialRequirements `yaml:"requirements,omitempty"`
}

func (p configuredDependencyProfile) selectable() bool {
	return p.Catalog.Selectable == nil || *p.Catalog.Selectable
}

func (p configuredDependencyProfile) runtimeSpec() protocol.DependencySpec {
	return protocol.DependencySpec{ClassName: p.ClassName, ProvidedType: p.ProvidedType, Properties: p.Properties}
}

func (p configuredDependencyProfile) availability(key string) DependencyAvailability {
	if scheduler.GlobalNodeRegistry.AnyHealthyNodeReadyFor([]string{key}) || len(scheduler.GlobalNodeRegistry.ListHealthy()) == 0 {
		return DependencyAvailability{Status: "ready", Reasons: []string{}}
	}
	return DependencyAvailability{Status: "unavailable", Reasons: []string{"profile is not configured on any eligible node"}}
}

func (p configuredDependencyProfile) publicEntry(key string) ConfiguredDependencyEntry {
	displayName := strings.TrimSpace(p.Catalog.DisplayName)
	if displayName == "" {
		displayName = key
	}
	return ConfiguredDependencyEntry{
		Key:          key,
		DisplayName:  displayName,
		Description:  p.Catalog.Description,
		ProvidedType: p.ProvidedType,
		Provider:     p.Catalog.Provider,
		Capabilities: append([]string{}, p.Catalog.Capabilities...),
		Aliases:      append([]string{}, p.Catalog.Aliases...),
		Availability: p.availability(key),
	}
}

func loadConfiguredDependencyProfiles(configPath string) (map[string]configuredDependencyProfile, error) {
	return loadConfiguredDependencyProfilesFor(configPath, nil)
}

// loadConfiguredDependencyProfilesFor loads the profiles as an installed app
// version sees them: the host config, then that version's profiles, then
// other apps'. Other versions of the same app are left out. With app nil
// every installed app's profiles apply, newest version first.
func loadConfiguredDependencyProfilesFor(configPath string, app *protocol.AppRef) (map[string]configuredDependencyProfile, error) {
	data, err := os.ReadFile(configPath)
	profiles := map[string]configuredDependencyProfile{}
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read dependency config: %w", err)
		}
	} else if profiles, err = parseConfiguredDependencyProfiles(data); err != nil {
		return nil, err
	}

	// Installed apps add profiles below the host config: a key the host
	// already defines is never replaced. A broken app layer is skipped.
	files := applayers.Files(applayers.ProfilesFile)
	if app != nil {
		files = applayers.FilesFor(applayers.ProfilesFile, app.ID, app.Version)
	}
	for _, file := range files {
		appData, err := os.ReadFile(file.Path)
		if err != nil {
			continue
		}
		appProfiles, err := parseConfiguredDependencyProfiles(appData)
		if err != nil {
			continue
		}
		for key, profile := range appProfiles {
			if _, exists := profiles[key]; !exists {
				profiles[key] = profile
			}
		}
	}
	return profiles, nil
}

func parseConfiguredDependencyProfiles(data []byte) (map[string]configuredDependencyProfile, error) {
	profiles := map[string]configuredDependencyProfile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&profiles); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse dependency config: %w", err)
	}
	for key, profile := range profiles {
		profile.ClassName = strings.TrimSpace(profile.ClassName)
		profile.ProvidedType = strings.TrimSpace(profile.ProvidedType)
		if profile.Properties == nil {
			profile.Properties = map[string]interface{}{}
		}
		profile.Requirements.Normalize()
		if err := profile.Requirements.Validate(); err != nil {
			return nil, fmt.Errorf("profile %q requirements: %w", key, err)
		}
		profiles[key] = profile
	}
	return profiles, nil
}

func safeConfiguredDependencyEntries(configPath, providedType, capability string, includeUnavailable bool) ([]ConfiguredDependencyEntry, error) {
	profiles, err := loadConfiguredDependencyProfiles(configPath)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(profiles))
	for key, profile := range profiles {
		if !profile.selectable() || (providedType != "" && profile.ProvidedType != providedType) {
			continue
		}
		if !includeUnavailable && profile.availability(key).Status != "ready" {
			continue
		}
		if capability != "" && !containsFold(profile.Catalog.Capabilities, capability) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]ConfiguredDependencyEntry, 0, len(keys))
	for _, key := range keys {
		out = append(out, profiles[key].publicEntry(key))
	}
	return out, nil
}

// ReadyDependencyProfileKeys evaluates a node's configured profiles without
// exposing requirement names in node registration payloads.
func ReadyDependencyProfileKeys(configPath string, _ func(string) (bool, error)) ([]string, error) {
	profiles, err := loadConfiguredDependencyProfiles(configPath)
	if err != nil {
		return nil, err
	}
	ready := make([]string, 0, len(profiles))
	for key, profile := range profiles {
		if profile.selectable() {
			ready = append(ready, key)
		}
	}
	sort.Strings(ready)
	return ready, nil
}

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}
