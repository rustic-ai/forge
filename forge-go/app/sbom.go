package app

import (
	"bytes"
	"fmt"
	"net/url"
	"sort"
	"strings"

	cdx "github.com/CycloneDX/cyclonedx-go"
)

// SBOM component properties Forge sets.
const (
	PropertyProvidedBy = "rustic:provided-by" // "host" for platform packages
	PropertyAgents     = "rustic:agents"      // agent classes whose environment includes it
)

// sbomBuilder merges uv's per-environment CycloneDX exports into one SBOM for
// the package. Components are keyed by purl, so a package shared by several
// environments appears once.
type sbomBuilder struct {
	app          cdx.Component
	components   map[string]*cdx.Component
	agents       map[string]map[string]bool // purl -> agent classes
	dependencies map[string]map[string]bool // purl -> purls it depends on
}

func newSBOMBuilder(manifest Manifest) *sbomBuilder {
	purl := fmt.Sprintf("pkg:generic/%s@%s", manifest.ID, manifest.Version)
	app := cdx.Component{
		BOMRef:      purl,
		Type:        cdx.ComponentTypeApplication,
		Name:        manifest.ID,
		Version:     manifest.Version,
		Description: manifest.Listing.Name,
		Publisher:   manifest.Publisher,
		PackageURL:  purl,
	}
	if manifest.License != "" {
		app.Licenses = &cdx.Licenses{licenseChoice(manifest.License)}
	}
	return &sbomBuilder{
		app:          app,
		components:   map[string]*cdx.Component{},
		agents:       map[string]map[string]bool{},
		dependencies: map[string]map[string]bool{},
	}
}

// addEnvironment adds one environment's components. platform maps
// normalized names of host-provided packages to their versions; licenses
// maps normalized names to licences.
func (b *sbomBuilder) addEnvironment(data []byte, classes []string, platform map[string]string, licenses map[string]string) error {
	bom := new(cdx.BOM)
	if err := cdx.NewBOMDecoder(bytes.NewReader(data), cdx.BOMFileFormatJSON).Decode(bom); err != nil {
		return err
	}
	refToPurl := map[string]string{}
	if bom.Components != nil {
		for _, component := range *bom.Components {
			purl := component.PackageURL
			if purl == "" {
				continue
			}
			refToPurl[component.BOMRef] = purl
			existing, ok := b.components[purl]
			if !ok {
				copied := component
				copied.BOMRef = purl
				copied.Properties = nil
				name := normalizePackageName(component.Name)
				if license := licenses[name]; license != "" {
					copied.Licenses = &cdx.Licenses{licenseChoice(license)}
				}
				if _, provided := platform[name]; provided {
					copied.Properties = &[]cdx.Property{{Name: PropertyProvidedBy, Value: "host"}}
				}
				b.components[purl] = &copied
				existing = &copied
			}
			if existing.Licenses == nil {
				if license := licenses[normalizePackageName(component.Name)]; license != "" {
					existing.Licenses = &cdx.Licenses{licenseChoice(license)}
				}
			}
			if b.agents[purl] == nil {
				b.agents[purl] = map[string]bool{}
			}
			for _, class := range classes {
				b.agents[purl][class] = true
			}
		}
	}
	if bom.Dependencies != nil {
		for _, dependency := range *bom.Dependencies {
			from, ok := refToPurl[dependency.Ref]
			if !ok || dependency.Dependencies == nil {
				continue
			}
			if b.dependencies[from] == nil {
				b.dependencies[from] = map[string]bool{}
			}
			for _, ref := range *dependency.Dependencies {
				if to, ok := refToPurl[ref]; ok {
					b.dependencies[from][to] = true
				}
			}
		}
	}
	return nil
}

// addImage lists a docker agent's image. It returns a warning when the image
// isn't pinned by digest.
func (b *sbomBuilder) addImage(image string) string {
	repository, digest, pinned := strings.Cut(image, "@")
	tag := ""
	if !pinned {
		repository = image
		if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
			repository, tag = image[:i], image[i+1:]
		}
	}
	name := repository
	if i := strings.LastIndex(repository, "/"); i >= 0 {
		name = repository[i+1:]
	}
	component := cdx.Component{
		Type: cdx.ComponentTypeContainer,
		Name: repository,
	}
	warning := ""
	if pinned {
		component.Version = digest
		component.PackageURL = fmt.Sprintf("pkg:oci/%s@%s?repository_url=%s", url.PathEscape(name), url.PathEscape(digest), url.QueryEscape(repository))
	} else {
		component.Version = tag
		component.PackageURL = fmt.Sprintf("pkg:oci/%s?repository_url=%s", url.PathEscape(name), url.QueryEscape(repository))
		if tag != "" {
			component.PackageURL = fmt.Sprintf("pkg:oci/%s?repository_url=%s&tag=%s", url.PathEscape(name), url.QueryEscape(repository), url.QueryEscape(tag))
		}
		warning = fmt.Sprintf("image %s isn't pinned by digest (image@sha256:…), so the SBOM can't say exactly what it runs", image)
	}
	component.BOMRef = component.PackageURL
	b.components[component.PackageURL] = &component
	return warning
}

func (b *sbomBuilder) encode() ([]byte, error) {
	bom := cdx.NewBOM()
	app := b.app
	bom.Metadata = &cdx.Metadata{
		Tools: &cdx.ToolsChoice{Components: &[]cdx.Component{{
			Type: cdx.ComponentTypeApplication, Name: "forge app pack",
		}}},
		Component: &app,
	}
	purls := make([]string, 0, len(b.components))
	for purl := range b.components {
		purls = append(purls, purl)
	}
	sort.Strings(purls)
	components := make([]cdx.Component, 0, len(purls))
	for _, purl := range purls {
		component := *b.components[purl]
		if classes := sortedKeys(b.agents[purl]); len(classes) > 0 {
			properties := []cdx.Property{}
			if component.Properties != nil {
				properties = append(properties, *component.Properties...)
			}
			properties = append(properties, cdx.Property{Name: PropertyAgents, Value: strings.Join(classes, ",")})
			component.Properties = &properties
		}
		components = append(components, component)
	}
	bom.Components = &components

	dependencies := []cdx.Dependency{}
	appDeps := purls
	dependencies = append(dependencies, cdx.Dependency{Ref: app.BOMRef, Dependencies: &appDeps})
	for _, purl := range purls {
		if deps := sortedKeys(b.dependencies[purl]); len(deps) > 0 {
			dependencies = append(dependencies, cdx.Dependency{Ref: purl, Dependencies: &deps})
		}
	}
	bom.Dependencies = &dependencies

	var buf bytes.Buffer
	encoder := cdx.NewBOMEncoder(&buf, cdx.BOMFileFormatJSON)
	encoder.SetPretty(true)
	if err := encoder.EncodeVersion(bom, cdx.SpecVersion1_5); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// licenseChoice records an SPDX-looking value as an expression and anything
// else as a licence name.
func licenseChoice(value string) cdx.LicenseChoice {
	if looksLikeSPDX(value) {
		return cdx.LicenseChoice{Expression: value}
	}
	return cdx.LicenseChoice{License: &cdx.License{Name: value}}
}

func spdxRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '+'
}

func looksLikeSPDX(value string) bool {
	if value == "" {
		return false
	}
	for _, token := range strings.Fields(strings.NewReplacer("(", " ", ")", " ").Replace(value)) {
		switch token {
		case "AND", "OR", "WITH":
			continue
		}
		for _, r := range token {
			if !spdxRune(r) {
				return false
			}
		}
	}
	return true
}

// SBOMSummary is what the install review shows about an SBOM.
type SBOMSummary struct {
	Packages     int                 `json:"packages"`
	HostProvided int                 `json:"host_provided"`
	Agents       []SBOMAgentPackages `json:"agents"`
	Images       []string            `json:"images,omitempty"`
}

// SBOMAgentPackages lists the packages one agent class's environment adds.
type SBOMAgentPackages struct {
	ClassName string        `json:"class_name"`
	Packages  []SBOMPackage `json:"packages"`
}

// SBOMPackage is one package in the summary.
type SBOMPackage struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	License  string `json:"license,omitempty"`
	PURL     string `json:"purl"`
	FromHost bool   `json:"from_host,omitempty"`
}

// ReadSBOM decodes a package's SBOM, or returns nil if it has none.
func (p *Package) ReadSBOM() (*cdx.BOM, error) {
	if p.Manifest.SBOM == "" {
		return nil, nil
	}
	bom := new(cdx.BOM)
	if err := cdx.NewBOMDecoder(bytes.NewReader(p.files[p.Manifest.SBOM]), cdx.BOMFileFormatJSON).Decode(bom); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p.Manifest.SBOM, err)
	}
	return bom, nil
}

// SummarizeSBOM groups an SBOM's packages by agent for the install review.
func SummarizeSBOM(bom *cdx.BOM) *SBOMSummary {
	if bom == nil {
		return nil
	}
	summary := &SBOMSummary{Agents: []SBOMAgentPackages{}}
	byAgent := map[string][]SBOMPackage{}
	if bom.Components != nil {
		for _, component := range *bom.Components {
			if component.Type == cdx.ComponentTypeContainer {
				summary.Images = append(summary.Images, firstNonEmpty(component.PackageURL, component.Name))
				continue
			}
			item := SBOMPackage{Name: component.Name, Version: component.Version, PURL: component.PackageURL, License: componentLicense(component)}
			var agents []string
			if component.Properties != nil {
				for _, property := range *component.Properties {
					switch property.Name {
					case PropertyProvidedBy:
						item.FromHost = property.Value == "host"
					case PropertyAgents:
						agents = strings.Split(property.Value, ",")
					}
				}
			}
			summary.Packages++
			if item.FromHost {
				summary.HostProvided++
			}
			for _, agent := range agents {
				byAgent[agent] = append(byAgent[agent], item)
			}
		}
	}
	for _, agent := range sortedKeys(func() map[string]bool {
		set := map[string]bool{}
		for agent := range byAgent {
			set[agent] = true
		}
		return set
	}()) {
		summary.Agents = append(summary.Agents, SBOMAgentPackages{ClassName: agent, Packages: byAgent[agent]})
	}
	return summary
}

// PackageURLs lists the SBOM's pkg:pypi identifiers, sorted.
func PackageURLs(bom *cdx.BOM) []string {
	if bom == nil || bom.Components == nil {
		return nil
	}
	var purls []string
	for _, component := range *bom.Components {
		if strings.HasPrefix(component.PackageURL, "pkg:pypi/") {
			purls = append(purls, component.PackageURL)
		}
	}
	sort.Strings(purls)
	return purls
}

func componentLicense(component cdx.Component) string {
	if component.Licenses == nil {
		return ""
	}
	var parts []string
	for _, choice := range *component.Licenses {
		switch {
		case choice.Expression != "":
			parts = append(parts, choice.Expression)
		case choice.License != nil:
			parts = append(parts, firstNonEmpty(choice.License.ID, choice.License.Name))
		}
	}
	return strings.Join(parts, " AND ")
}
