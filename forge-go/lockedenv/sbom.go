package lockedenv

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	cdx "github.com/CycloneDX/cyclonedx-go"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Runtime SBOM properties.
const (
	PropertyAgents      = "rustic:agents"
	PropertyEnvironment = "rustic:environment:" // + agent id: locked, re-resolved, not-built or unknown
	PropertyNode        = "rustic:node:"        // + agent id: the node that built the agent's environment
	PropertyNotLocked   = "rustic:not-locked"   // agent ids that run without a lock
	envNotBuilt         = "not-built"
	// envUnknown: no node reported the environment and it isn't on the
	// node serving the SBOM, so it may be built on another node.
	envUnknown = "unknown"
)

// Record is what a node reports about an agent's locked environment after
// launching it, so the API server can describe agents on every node.
type Record struct {
	Node string `json:"node"`
	Environment
}

// RecordFor reads the environment an agent was launched with on this node.
func RecordFor(lock *protocol.AgentLock, requirements []string, node string) (*Record, error) {
	dir := Dir(lock, requirements...)
	env, err := readReady(dir, lock)
	if err != nil {
		return nil, err
	}
	if env.Key == "" {
		env.Key = filepath.Base(dir)
	}
	return &Record{Node: node, Environment: *env}, nil
}

// FindEnvironment returns a finished environment on this node built from
// lock, whatever requirements it was built with; the most recent if there
// are several. It returns nil when there is none.
func FindEnvironment(lock *protocol.AgentLock) *Environment {
	envs := forgepath.Resolve("envs")
	entries, err := os.ReadDir(envs)
	if err != nil {
		return nil
	}
	var found *Environment
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		env, err := readReady(filepath.Join(envs, entry.Name()), lock)
		if err != nil || env.App != lock.App || env.Version != lock.Version {
			continue
		}
		if env.Key == "" {
			env.Key = entry.Name()
		}
		if found == nil || env.BuiltAt > found.BuiltAt {
			found = env
		}
	}
	return found
}

// GuildSBOM is a CycloneDX SBOM of what a guild's locked agents run. For
// each agent it uses the environment the agent's node recorded (recorded
// may be nil when there is no shared record store), else an environment on
// this node built from the agent's lock. An agent with neither is
// "not-built" when records were consulted, or "unknown" when they weren't,
// since it may have been built on another node. Agents without a lock are
// named in a metadata property; their packages are resolved at launch and
// aren't recorded.
func GuildSBOM(guildID, guildName string, agents []protocol.AgentSpec, recorded func(agentID string) *Record) ([]byte, error) {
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
		var env *Environment
		node := ""
		if recorded != nil {
			if record := recorded(id); record != nil && strings.EqualFold(record.LockHash, agent.ForgeLock.SHA256) {
				env, node = &record.Environment, record.Node
			}
		}
		if env == nil {
			env = FindEnvironment(agent.ForgeLock)
		}
		status := envUnknown
		switch {
		case env != nil:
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
		case recorded != nil:
			status = envNotBuilt
		}
		properties = append(properties, cdx.Property{Name: PropertyEnvironment + id, Value: status})
		if node != "" {
			properties = append(properties, cdx.Property{Name: PropertyNode + id, Value: node})
		}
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
