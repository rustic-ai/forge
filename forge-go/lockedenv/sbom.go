package lockedenv

import (
	"bytes"
	"fmt"
	"net/url"
	"sort"
	"strings"

	cdx "github.com/CycloneDX/cyclonedx-go"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Runtime SBOM properties.
const (
	PropertyAgents       = "rustic:agents"
	PropertyEnvironment  = "rustic:environment:" // + agent id: locked, re-resolved, not-built or error
	PropertyNotLocked    = "rustic:not-locked"   // agent ids that run without a lock
	PropertyEnvStatusErr = "error"
	envNotBuilt          = "not-built"
)

// GuildSBOM is a CycloneDX SBOM of what a guild's locked agents run on this
// node, read from their environments' environment.json. Agents without a
// lock are named in a metadata property; their packages are resolved at
// launch and aren't recorded.
func GuildSBOM(guildID, guildName string, agents []protocol.AgentSpec) ([]byte, error) {
	bom := cdx.NewBOM()
	ref := "urn:rustic:guild:" + url.PathEscape(guildID)
	metadata := &cdx.Metadata{Component: &cdx.Component{BOMRef: ref, Type: cdx.ComponentTypeApplication, Name: firstNonEmpty(guildName, guildID)}}
	var properties []cdx.Property
	var notLocked []string

	components := map[string]*cdx.Component{}
	agentsOf := map[string]map[string]bool{}
	for _, agent := range agents {
		id := firstNonEmpty(agent.ID, agent.Name, agent.ClassName)
		if agent.ForgeLock == nil {
			notLocked = append(notLocked, id)
			continue
		}
		status := envNotBuilt
		if Ready(agent.ForgeLock) {
			env, err := Read(Dir(agent.ForgeLock))
			if err != nil {
				status = PropertyEnvStatusErr
			} else {
				status = env.Status
				for _, line := range env.Packages {
					component := freezeComponent(line)
					if component == nil {
						continue
					}
					if _, ok := components[component.BOMRef]; !ok {
						components[component.BOMRef] = component
						agentsOf[component.BOMRef] = map[string]bool{}
					}
					agentsOf[component.BOMRef][id] = true
				}
			}
		}
		properties = append(properties, cdx.Property{Name: PropertyEnvironment + id, Value: status})
	}
	if len(notLocked) > 0 {
		sort.Strings(notLocked)
		properties = append(properties, cdx.Property{Name: PropertyNotLocked, Value: strings.Join(notLocked, ",")})
	}
	sort.Slice(properties, func(i, j int) bool { return properties[i].Name < properties[j].Name })
	if len(properties) > 0 {
		metadata.Properties = &properties
	}
	bom.Metadata = metadata

	refs := make([]string, 0, len(components))
	for ref := range components {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	list := make([]cdx.Component, 0, len(refs))
	for _, ref := range refs {
		component := *components[ref]
		ids := make([]string, 0, len(agentsOf[ref]))
		for id := range agentsOf[ref] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		component.Properties = &[]cdx.Property{{Name: PropertyAgents, Value: strings.Join(ids, ",")}}
		list = append(list, component)
	}
	bom.Components = &list

	var buf bytes.Buffer
	encoder := cdx.NewBOMEncoder(&buf, cdx.BOMFileFormatJSON)
	encoder.SetPretty(true)
	if err := encoder.EncodeVersion(bom, cdx.SpecVersion1_5); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// freezeComponent turns a `pip freeze` line into a component.
func freezeComponent(line string) *cdx.Component {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
		return nil
	}
	if name, version, ok := strings.Cut(line, "=="); ok {
		name, version = strings.TrimSpace(name), strings.TrimSpace(version)
		purl := fmt.Sprintf("pkg:pypi/%s@%s", url.PathEscape(normalizeName(name)), url.PathEscape(version))
		return &cdx.Component{BOMRef: purl, Type: cdx.ComponentTypeLibrary, Name: name, Version: version, PackageURL: purl}
	}
	if name, source, ok := strings.Cut(line, " @ "); ok {
		name = strings.TrimSpace(name)
		return &cdx.Component{BOMRef: "urn:rustic:local:" + url.PathEscape(name), Type: cdx.ComponentTypeLibrary, Name: name, Description: strings.TrimSpace(source)}
	}
	return nil
}

func normalizeName(name string) string {
	name = strings.ToLower(name)
	return strings.NewReplacer("_", "-", ".", "-").Replace(name)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
