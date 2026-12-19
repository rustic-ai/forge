package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Build resolves an app source folder into a package and checks it against
// host. The returned report lists what blocks it (Errors, Conflicts) and what
// couldn't be checked (Warnings). The package is nil when the source itself
// can't be read.
func Build(dir string, host *Host) (*Package, Report, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, Report{}, err
	}
	manifest, err := readSourceManifest(root)
	if err != nil {
		return nil, Report{}, err
	}

	entry := manifest.Blueprint.Entry
	if entry == "" {
		return nil, Report{}, fmt.Errorf("blueprint.entry is required in %s", SourceManifestFile)
	}
	spec, err := readSpec(root, entry)
	if err != nil {
		return nil, Report{}, err
	}
	if name, _ := spec["name"].(string); name == "" {
		spec["name"] = manifest.Listing.Name
	}
	if description, _ := spec["description"].(string); description == "" {
		spec["description"] = firstNonEmpty(manifest.Listing.ShortDescription, manifest.Listing.Tagline, manifest.Listing.Description, manifest.Listing.Name)
	}
	if err := validateSpec(spec); err != nil {
		return nil, Report{}, err
	}

	extra := map[string][]byte{}
	for _, item := range []struct{ configured, fallback, packaged string }{
		{manifest.Contents.Registry, RegistryFile, RegistryFile},
		{manifest.Contents.Profiles, ProfilesFile, ProfilesFile},
		{manifest.Contents.Agents, AgentsFile, AgentsFile},
	} {
		data, err := readOptional(root, item.configured, item.fallback)
		if err != nil {
			return nil, Report{}, err
		}
		if len(bytes.TrimSpace(data)) > 0 {
			extra[item.packaged] = data
		}
	}

	assetsDir := manifest.Contents.Assets
	if assetsDir == "" {
		assetsDir = "assets"
	}
	assets, err := readAssets(root, assetsDir)
	if err != nil {
		return nil, Report{}, err
	}
	for name, data := range assets {
		extra[name] = data
	}

	blueprint := BlueprintDoc{
		Name:           manifest.Listing.Name,
		Description:    firstNonEmpty(manifest.Listing.ShortDescription, manifest.Listing.Tagline, manifest.Listing.Description),
		Version:        manifest.Version,
		Exposure:       firstNonEmpty(manifest.Blueprint.Exposure, "private"),
		IntroMsg:       manifest.Blueprint.Intro,
		CategoryName:   manifest.Listing.Category,
		Tags:           manifest.Listing.Tags,
		Commands:       manifest.Blueprint.Commands,
		StarterPrompts: manifest.Blueprint.StarterPrompts,
		Spec:           spec,
	}
	if manifest.Listing.Icon != "" {
		name, err := assetName(manifest.Listing.Icon, assetsDir)
		if err != nil {
			return nil, Report{}, fmt.Errorf("listing.icon: %w", err)
		}
		manifest.Listing.Icon = name
		if blueprint.Icon, err = dataURI(name, assets[name]); err != nil {
			return nil, Report{}, fmt.Errorf("listing.icon: %w", err)
		}
	}
	for i, shot := range manifest.Listing.Screenshots {
		name, err := assetName(shot, assetsDir)
		if err != nil {
			return nil, Report{}, fmt.Errorf("listing.screenshots: %w", err)
		}
		if _, ok := assets[name]; !ok {
			return nil, Report{}, fmt.Errorf("listing.screenshots: %s is not in %s", shot, assetsDir)
		}
		manifest.Listing.Screenshots[i] = name
	}
	if len(manifest.Blueprint.AgentIcons) > 0 {
		blueprint.AgentIcons = map[string]string{}
		agentNames := specAgentNames(spec)
		for agent, icon := range manifest.Blueprint.AgentIcons {
			if !agentNames[agent] {
				return nil, Report{}, fmt.Errorf("blueprint.agent_icons: no agent is named %q", agent)
			}
			name, err := assetName(icon, assetsDir)
			if err != nil {
				return nil, Report{}, fmt.Errorf("blueprint.agent_icons.%s: %w", agent, err)
			}
			manifest.Blueprint.AgentIcons[agent] = name
			if blueprint.AgentIcons[agent], err = dataURI(name, assets[name]); err != nil {
				return nil, Report{}, fmt.Errorf("blueprint.agent_icons.%s: %w", agent, err)
			}
		}
	}

	// Packages always carry blueprint.json and fixed file names.
	manifest.Blueprint.Entry = ""
	manifest.Contents = Contents{}
	manifest.BuiltWith = version.Version
	manifest.Requirements = nil
	updated, err := buildTime()
	if err != nil {
		return nil, Report{}, err
	}
	manifest.UpdatedAt = &updated
	if manifest.Created != nil && manifest.Created.After(updated) {
		return nil, Report{}, fmt.Errorf("created (%s) in %s is after the time of this build (%s)", manifest.Created, SourceManifestFile, updated.Format(time.RFC3339))
	}

	if err := raiseForgeFloor(&manifest, extra[RegistryFile], spec); err != nil {
		return nil, Report{}, err
	}
	pkg, err := NewPackage(manifest, blueprint, extra)
	if err != nil {
		return nil, Report{}, err
	}
	report := Check(pkg, host)
	report.Errors = append(report.Errors, LaunchFormProblems(pkg.Manifest, pkg.Blueprint.Spec)...)
	report.Warnings = append(report.Warnings, LaunchFormWarnings(pkg.Blueprint.Spec)...)
	requirements := report.Requirements
	pkg.Manifest.Requirements = &requirements
	return pkg, report, nil
}

func readSourceManifest(root string) (Manifest, error) {
	path := filepath.Join(root, SourceManifestFile)
	body, err := guild.ResolveYAMLFile(path, root)
	if err != nil {
		return Manifest{}, err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", SourceManifestFile, err)
	}
	if err := manifest.Validate(); err != nil {
		return Manifest{}, err
	}
	// Text pulled in with !code usually ends with a newline.
	manifest.Listing.Description = strings.TrimSpace(manifest.Listing.Description)
	manifest.Blueprint.Intro = strings.TrimSpace(manifest.Blueprint.Intro)
	trimLaunchPresetText(manifest.Blueprint.LaunchPresets)
	return manifest, nil
}

// readSpec resolves the blueprint entry (YAML with !include/!code, or JSON)
// into plain values, confined to the app folder.
func readSpec(root, entry string) (map[string]interface{}, error) {
	if filepath.IsAbs(entry) {
		return nil, fmt.Errorf("blueprint.entry must be relative to the app folder")
	}
	path := filepath.Join(root, filepath.FromSlash(entry))
	var body interface{}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		resolved, err := guild.ResolveYAMLFile(path, root)
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(resolved)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
	case ".json":
		if err := insideRoot(path, root); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, fmt.Errorf("parse %s: %w", entry, err)
		}
	default:
		return nil, fmt.Errorf("blueprint.entry must be a .yaml, .yml or .json file")
	}
	spec, ok := body.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%s must hold a guild spec object", entry)
	}
	return spec, nil
}

func validateSpec(spec map[string]interface{}) error {
	if problem := forgeOnlyPropertyProblem(spec); problem != "" {
		return fmt.Errorf("%s", problem)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	var parsed protocol.GuildSpec
	if err := json.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("blueprint is not a valid guild spec: %w", err)
	}
	if err := guild.Validate(&parsed); err != nil {
		return fmt.Errorf("blueprint is not a valid guild spec: %w", err)
	}
	return nil
}

// forgeOnlyPropertyProblem refuses a blueprint whose own properties carry one
// only Forge writes: whether a guild is a service, and whether it is shared
// with the organization, are decided at launch (service-at-install.md, "Only
// Forge writes the service properties"). It returns "" when there is none.
func forgeOnlyPropertyProblem(spec map[string]interface{}) string {
	properties, _ := spec["properties"].(map[string]interface{})
	if key := store.ForgeOnlyServiceProperty(properties); key != "" {
		return fmt.Sprintf("the blueprint sets the property %s, which only Forge sets: whether a guild is a service, and shared, is chosen at launch", key)
	}
	return ""
}

func specAgentNames(spec map[string]interface{}) map[string]bool {
	names := map[string]bool{}
	agents, _ := spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		if name, _ := agent["name"].(string); name != "" {
			names[name] = true
		}
	}
	return names
}

// readOptional reads configured (which must exist) or, when that is empty,
// fallback if it exists. Both are relative to root.
func readOptional(root, configured, fallback string) ([]byte, error) {
	name := configured
	if name == "" {
		name = fallback
	}
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := insideRoot(path, root); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && configured == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return data, nil
}

// readAssets collects the files under the assets folder, keyed by package
// path (assets/...). Hidden files are skipped; symlinks are refused.
func readAssets(root, dir string) (map[string][]byte, error) {
	base := filepath.Join(root, filepath.FromSlash(dir))
	if err := insideRoot(base, root); err != nil {
		return nil, err
	}
	assets := map[string][]byte{}
	info, err := os.Stat(base)
	if err != nil {
		if os.IsNotExist(err) {
			return assets, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", dir)
	}
	err = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") && path != base {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; assets must be regular files", path)
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		assets[AssetsDir+filepath.ToSlash(rel)] = data
		return nil
	})
	return assets, err
}

// assetName maps a source path such as assets/icon.png to its package path.
func assetName(sourcePath, assetsDir string) (string, error) {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(sourcePath)))
	prefix := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(assetsDir)), "/") + "/"
	if !strings.HasPrefix(clean, prefix) {
		return "", fmt.Errorf("%s must be under %s", sourcePath, assetsDir)
	}
	return AssetsDir + strings.TrimPrefix(clean, prefix), nil
}

func dataURI(name string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("%s is missing or empty", name)
	}
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if ext := strings.ToLower(filepath.Ext(name)); ext == ".svg" {
		mimeType = "image/svg+xml"
	}
	if !strings.HasPrefix(mimeType, "image/") {
		return "", fmt.Errorf("%s is not an image", name)
	}
	if i := strings.Index(mimeType, ";"); i >= 0 {
		mimeType = mimeType[:i]
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func insideRoot(path, root string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%s is outside the app folder", path)
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		resolvedRoot := root
		if r, err := filepath.EvalSymlinks(root); err == nil {
			resolvedRoot = r
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%s resolves outside the app folder", path)
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
