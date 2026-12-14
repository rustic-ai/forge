package app

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Limits applied when reading a package.
const (
	MaxPackageBytes      = 64 << 20
	maxUncompressedBytes = 256 << 20
	maxEntries           = 2000
)

// zipEpoch is the fixed modification time written for every entry, so the
// same contents always give the same bytes.
var zipEpoch = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// BlueprintDoc is blueprint.json: the resolved GuildSpec and the catalog
// fields Forge stores with it. It mirrors the blueprint create request.
type BlueprintDoc struct {
	Name           string                 `json:"name"`
	Description    string                 `json:"description"`
	Version        string                 `json:"version"`
	Exposure       string                 `json:"exposure,omitempty"`
	Icon           string                 `json:"icon,omitempty"`
	IntroMsg       string                 `json:"intro_msg,omitempty"`
	CategoryName   string                 `json:"category_name,omitempty"`
	Tags           []string               `json:"tags,omitempty"`
	Commands       []string               `json:"commands,omitempty"`
	StarterPrompts []string               `json:"starter_prompts,omitempty"`
	AgentIcons     map[string]string      `json:"agent_icons,omitempty"`
	Spec           map[string]interface{} `json:"spec"`
}

// ErrPackageTooLarge is returned for a package over MaxPackageBytes.
var ErrPackageTooLarge = errors.New("the package is too large")

// Package is an app package held in memory.
type Package struct {
	Manifest  Manifest
	Blueprint BlueprintDoc
	// files holds every file except manifest.json and signatures, by package path.
	files map[string][]byte
	// signatures holds signatures/*.json by package path. They sign
	// manifest.json and are not listed in it.
	signatures map[string][]byte
	// manifestRaw is manifest.json exactly as read. Signatures cover these
	// bytes, so a package that was read is written back with them unchanged.
	manifestRaw []byte
}

// NewPackage assembles a package from its parts and fills in the manifest's
// file hashes. extra holds the optional files (registry.yaml, profiles.yaml,
// agents.json and assets/...), keyed by package path.
func NewPackage(manifest Manifest, blueprint BlueprintDoc, extra map[string][]byte) (*Package, error) {
	blueprintJSON, err := json.MarshalIndent(blueprint, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode blueprint: %w", err)
	}
	files := map[string][]byte{BlueprintFile: append(blueprintJSON, '\n')}
	for name, data := range extra {
		if err := checkPackagePath(name); err != nil {
			return nil, err
		}
		if name == ManifestFile || name == BlueprintFile {
			return nil, fmt.Errorf("%s is written by the packager", name)
		}
		if len(data) == 0 {
			continue
		}
		files[name] = data
	}
	manifest.Files = map[string]string{}
	for name, data := range files {
		manifest.Files[name] = sha256Hex(data)
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &Package{Manifest: manifest, Blueprint: blueprint, files: files}, nil
}

// File returns a file from the package, or nil.
func (p *Package) File(name string) []byte {
	return p.files[name]
}

// FileNames lists every file except manifest.json, sorted.
func (p *Package) FileNames() []string {
	names := make([]string, 0, len(p.files))
	for name := range p.files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RegistryEntries parses the agent registry entries the app adds.
func (p *Package) RegistryEntries() ([]registry.AgentRegistryEntry, error) {
	data := p.files[RegistryFile]
	if len(data) == 0 {
		return nil, nil
	}
	entries, err := registry.ParseEntries(data, RegistryFile)
	if err != nil {
		if note := forgeEngineNote(p.Manifest.ID, p.Manifest.Engines); note != "" {
			return nil, fmt.Errorf("%w%s", err, note)
		}
		return nil, err
	}
	// The host keeps the first entry for a class and skips later ones, so a
	// class listed twice would show one definition at review and run
	// another. Packages may not do that.
	classes, ids := map[string]bool{}, map[string]bool{}
	for _, entry := range entries {
		if classes[entry.ClassName] {
			return nil, fmt.Errorf("%s lists agent class %s more than once", RegistryFile, entry.ClassName)
		}
		classes[entry.ClassName] = true
		if entry.ID != "" {
			if ids[entry.ID] {
				return nil, fmt.Errorf("%s lists entry id %s more than once", RegistryFile, entry.ID)
			}
			ids[entry.ID] = true
		}
	}
	return entries, nil
}

// CatalogAgents parses agents.json: catalog agent entries keyed by class name.
func (p *Package) CatalogAgents() (map[string]json.RawMessage, error) {
	data := p.files[AgentsFile]
	if len(data) == 0 {
		return nil, nil
	}
	agents := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &agents); err != nil {
		return nil, fmt.Errorf("parse %s: %w", AgentsFile, err)
	}
	return agents, nil
}

// ManifestJSON returns manifest.json as stored in the package: the bytes it
// was read with, or the encoded Manifest for a package built in memory.
func (p *Package) ManifestJSON() ([]byte, error) {
	if p.manifestRaw != nil {
		return append([]byte(nil), p.manifestRaw...), nil
	}
	data, err := json.MarshalIndent(p.Manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Pack writes the package as a zip. The same package always gives the same bytes.
func (p *Package) Pack() ([]byte, error) {
	manifestJSON, err := p.ManifestJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	write := func(name string, data []byte) error {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: zipEpoch}
		header.SetMode(0o644)
		w, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	if err := write(ManifestFile, manifestJSON); err != nil {
		return nil, err
	}
	for _, name := range p.FileNames() {
		if err := write(name, p.files[name]); err != nil {
			return nil, err
		}
	}
	for _, name := range p.SignatureNames() {
		if err := write(name, p.signatures[name]); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteDir writes manifest.json and every file into dir, which must not exist yet.
func (p *Package) WriteDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	manifestJSON, err := p.ManifestJSON()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), manifestJSON, 0o644); err != nil {
		return err
	}
	write := func(name string, data []byte) error {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	}
	for _, name := range p.FileNames() {
		if err := write(name, p.files[name]); err != nil {
			return err
		}
	}
	for _, name := range p.SignatureNames() {
		if err := write(name, p.signatures[name]); err != nil {
			return err
		}
	}
	return nil
}

// SignatureNames lists the package's signature files, sorted.
func (p *Package) SignatureNames() []string {
	names := make([]string, 0, len(p.signatures))
	for name := range p.signatures {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Signature returns a signature file by package path, or nil.
func (p *Package) Signature(name string) []byte {
	return p.signatures[name]
}

// AddSignature adds a signature file under signatures/ and returns its
// package path. The manifest is frozen first, so the signature stays valid
// when the package is written.
func (p *Package) AddSignature(kind string, data []byte) (string, error) {
	if !signatureKindPattern.MatchString(kind) {
		return "", fmt.Errorf("invalid signature type %q", kind)
	}
	if p.manifestRaw == nil {
		raw, err := p.ManifestJSON()
		if err != nil {
			return "", err
		}
		p.manifestRaw = raw
	}
	if p.signatures == nil {
		p.signatures = map[string][]byte{}
	}
	for i := 1; ; i++ {
		name := fmt.Sprintf("%s%s-%d.json", SignaturesDir, kind, i)
		if _, taken := p.signatures[name]; !taken {
			p.signatures[name] = append([]byte(nil), data...)
			return name, nil
		}
	}
}

// RemoveSignatures drops every signature.
func (p *Package) RemoveSignatures() {
	p.signatures = nil
}

// Read opens a package, checks its paths, sizes and hashes, and parses it.
func Read(data []byte) (*Package, error) {
	if len(data) > MaxPackageBytes {
		return nil, fmt.Errorf("%w (the limit is %d MiB)", ErrPackageTooLarge, MaxPackageBytes>>20)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("not a %s package: %w", Extension, err)
	}
	if len(reader.File) > maxEntries {
		return nil, fmt.Errorf("package has more than %d files", maxEntries)
	}
	files := map[string][]byte{}
	var total int64
	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		if err := checkPackagePath(entry.Name); err != nil {
			return nil, err
		}
		if !entry.Mode().IsRegular() {
			return nil, fmt.Errorf("package entry %s is not a regular file", entry.Name)
		}
		if _, dup := files[entry.Name]; dup {
			return nil, fmt.Errorf("package has %s twice", entry.Name)
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name, err)
		}
		content, err := io.ReadAll(io.LimitReader(rc, maxUncompressedBytes-total+1))
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name, err)
		}
		total += int64(len(content))
		if total > maxUncompressedBytes {
			return nil, fmt.Errorf("package unpacks to more than %d MB", maxUncompressedBytes>>20)
		}
		files[entry.Name] = content
	}

	return fromFiles(files)
}

// ReadDir loads a package unpacked by WriteDir, checking it as Read does.
// Files a host adds beside the package (installed.json) are ignored.
func ReadDir(dir string) (*Package, error) {
	files := map[string][]byte{}
	var total int64
	err := filepath.WalkDir(dir, func(full string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !strings.Contains(name, "/") && name != ManifestFile && checkPackagePath(name) != nil {
			return nil // a host file next to the package
		}
		if err := checkPackagePath(name); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("package entry %s is not a regular file", name)
		}
		if len(files) >= maxEntries {
			return fmt.Errorf("package has more than %d files", maxEntries)
		}
		content, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		total += int64(len(content))
		if total > maxUncompressedBytes {
			return fmt.Errorf("package unpacks to more than %d MB", maxUncompressedBytes>>20)
		}
		files[name] = content
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fromFiles(files)
}

// fromFiles parses and verifies a package's files, keyed by package path.
func fromFiles(files map[string][]byte) (*Package, error) {
	manifestJSON, ok := files[ManifestFile]
	if !ok {
		return nil, fmt.Errorf("package has no %s", ManifestFile)
	}
	if err := checkPathCollisions(files); err != nil {
		return nil, err
	}
	delete(files, ManifestFile)
	signatures := map[string][]byte{}
	for name, data := range files {
		if strings.HasPrefix(name, SignaturesDir) {
			signatures[name] = data
			delete(files, name)
		}
	}
	var manifest Manifest
	if err := decodeStrictJSON(manifestJSON, &manifest); err != nil {
		return nil, fmt.Errorf("parse %s: %w%s", ManifestFile, err, needsNewerForge(manifestJSON))
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}

	for name, data := range files {
		want, listed := manifest.Files[name]
		if !listed {
			return nil, fmt.Errorf("package file %s is not listed in the manifest", name)
		}
		if sha256Hex(data) != want {
			return nil, fmt.Errorf("package file %s does not match its hash", name)
		}
	}
	for name := range manifest.Files {
		if _, ok := files[name]; !ok {
			return nil, fmt.Errorf("package is missing %s", name)
		}
	}

	var blueprint BlueprintDoc
	if err := decodeStrictJSON(files[BlueprintFile], &blueprint); err != nil {
		return nil, fmt.Errorf("parse %s: %w", BlueprintFile, err)
	}
	if len(blueprint.Spec) == 0 {
		return nil, fmt.Errorf("%s has no spec", BlueprintFile)
	}
	// The manifest's exposure is what's checked and shown before install, so
	// blueprint.json may not say something else.
	if exposureOrPrivate(blueprint.Exposure) != exposureOrPrivate(manifest.Blueprint.Exposure) {
		return nil, fmt.Errorf("%s exposure %q differs from the manifest's %q", BlueprintFile, blueprint.Exposure, manifest.Blueprint.Exposure)
	}
	if err := checkManifestFiles(&manifest, files); err != nil {
		return nil, err
	}
	if len(signatures) == 0 {
		signatures = nil
	}
	return &Package{Manifest: manifest, Blueprint: blueprint, files: files, signatures: signatures, manifestRaw: manifestJSON}, nil
}

func exposureOrPrivate(exposure string) string {
	if exposure == "" {
		return "private"
	}
	return exposure
}

// needsNewerForge reads a manifest's id and engines leniently, before or after
// its strict decode failed, and returns the note naming the Forge version it
// needs when this Forge doesn't meet its engines.forge (compatibility-policy.md,
// "A readable refusal"); "" otherwise.
func needsNewerForge(manifestJSON []byte) string {
	var lenient struct {
		ID      string            `json:"id"`
		Engines map[string]string `json:"engines"`
	}
	if json.Unmarshal(manifestJSON, &lenient) != nil {
		return ""
	}
	return forgeEngineNote(lenient.ID, lenient.Engines)
}

// forgeEngineNote is needsNewerForge for a manifest already read.
func forgeEngineNote(id string, engines map[string]string) string {
	constraint := strings.TrimSpace(engines[EngineForge])
	if constraint == "" {
		return ""
	}
	if ok, err := EngineSatisfied(constraint, version.Version); err != nil || ok {
		return ""
	}
	return fmt.Sprintf(" (%s needs Forge %s; this is %s)", id, constraint, version.Version)
}

// decodeStrictJSON decodes one JSON value into out, refusing unknown fields,
// duplicate object keys and anything after the value. Signatures cover the
// raw bytes, so every reader must see the same document.
func decodeStrictJSON(data []byte, out interface{}) error {
	if err := checkDuplicateKeys(data); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON document")
	}
	return nil
}

// checkDuplicateKeys reports an object that names the same key twice.
func checkDuplicateKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, _ := key.(string)
				if seen[name] {
					return fmt.Errorf("key %q appears more than once", name)
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
		}
		_, err = decoder.Token() // the closing delimiter
		return err
	}
	return walk()
}

// checkPathCollisions refuses names that differ only by letter case or
// Unicode normalisation: they collapse into one file on macOS and Windows
// disks, so the installed copy would no longer match its hashes.
func checkPathCollisions(files map[string][]byte) error {
	seen := map[string]string{}
	for name := range files {
		if !utf8.ValidString(name) {
			return fmt.Errorf("package path %q is not valid UTF-8", name)
		}
		folded := strings.ToLower(norm.NFC.String(name))
		if other, ok := seen[folded]; ok {
			return fmt.Errorf("package paths %q and %q differ only by letter case or normalisation", other, name)
		}
		seen[folded] = name
	}
	return nil
}

// checkPackagePath rejects names that could escape the folder a package is
// unpacked into, and names outside the known layout.
func checkPackagePath(name string) error {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
		return fmt.Errorf("invalid package path %q", name)
	}
	clean := path.Clean(name)
	if clean != name || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return fmt.Errorf("invalid package path %q", name)
	}
	for _, part := range strings.Split(clean, "/") {
		if part == ".." || strings.HasPrefix(part, ".") {
			return fmt.Errorf("invalid package path %q", name)
		}
	}
	switch clean {
	case ManifestFile, BlueprintFile, RegistryFile, ProfilesFile, AgentsFile, SBOMFile:
		return nil
	}
	if rest, ok := strings.CutPrefix(clean, LocksDir); ok && lockFilePattern.MatchString(rest) {
		return nil
	}
	if rest, ok := strings.CutPrefix(clean, SignaturesDir); ok && signatureFilePattern.MatchString(rest) {
		return nil
	}
	if strings.HasPrefix(clean, AssetsDir) && len(clean) > len(AssetsDir) {
		return nil
	}
	return fmt.Errorf("unexpected package file %q", name)
}

// Names allowed for lock and signature files: one level, no dots but the extension.
var (
	lockFilePattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.txt$`)
	signatureFilePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.json$`)
	signatureKindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9]*$`)
)

// checkManifestFiles checks that the files the manifest names for locks and
// the SBOM are in the package (and so covered by its hashes).
func checkManifestFiles(manifest *Manifest, files map[string][]byte) error {
	if manifest.SBOM != "" {
		if manifest.SBOM != SBOMFile {
			return fmt.Errorf("manifest sbom must be %s", SBOMFile)
		}
		if _, ok := files[SBOMFile]; !ok {
			return fmt.Errorf("package is missing %s", SBOMFile)
		}
	}
	if manifest.Locks != nil {
		if err := manifest.Locks.Validate(files); err != nil {
			return err
		}
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
