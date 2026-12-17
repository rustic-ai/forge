package dependencies

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// A .rdep package publishes one dependency implementation: manifest.json,
// which lists the SHA-256 of implementation.yaml, the implementation, and
// signatures over manifest.json under signatures/, as .rustic packages are
// signed.
const (
	DepExtension          = ".rdep"
	DepSchemaVersion      = 1
	DepManifestFile       = "manifest.json"
	DepImplementationFile = "implementation.yaml"
	DepSignaturesDir      = "signatures/"
	maxDepPackageBytes    = 4 << 20
)

var (
	depSignatureFilePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.json$`)
	depSignatureKindPattern = regexp.MustCompile(`^[a-z0-9]+$`)
	depZipEpoch             = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
)

// DepManifest is a .rdep package's manifest.json.
type DepManifest struct {
	Schema       int               `json:"schema"`
	Kind         string            `json:"kind"`
	ID           string            `json:"id"`
	Version      string            `json:"version"`
	ProvidedType string            `json:"provided_type"`
	Publisher    string            `json:"publisher,omitempty"`
	Files        map[string]string `json:"files"`
	// Engines repeats implementation.yaml's engines, so a store reads them
	// from the manifest. Written only when the implementation has any.
	Engines map[string]string `json:"engines,omitempty"`
}

// DepPackage is a .rdep package in memory.
type DepPackage struct {
	Manifest       DepManifest
	Implementation *Implementation
	implementation []byte
	manifestRaw    []byte
	signatures     map[string][]byte
}

// NewDepPackage builds an unsigned package from implementation YAML.
func NewDepPackage(implementationYAML []byte, publisher string) (*DepPackage, error) {
	impl, err := ParseImplementation(implementationYAML, DepImplementationFile)
	if err != nil {
		return nil, err
	}
	return &DepPackage{
		Manifest: DepManifest{
			Schema: DepSchemaVersion, Kind: "dependency", ID: impl.ID, Version: impl.Version, ProvidedType: impl.ProvidedType,
			Publisher: strings.TrimSpace(publisher),
			Files:     map[string]string{DepImplementationFile: depSHA256(implementationYAML)},
			Engines:   copyEngines(impl.Engines),
		},
		Implementation: impl,
		implementation: append([]byte(nil), implementationYAML...),
	}, nil
}

// FileName is the conventional file name of the package.
func (p *DepPackage) FileName() string {
	return p.Manifest.ID + "-" + p.Manifest.Version + DepExtension
}

// ManifestJSON returns the bytes signatures are made over.
func (p *DepPackage) ManifestJSON() ([]byte, error) {
	if p.manifestRaw != nil {
		return append([]byte(nil), p.manifestRaw...), nil
	}
	data, err := json.MarshalIndent(p.Manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// SignatureNames lists the signature files, sorted.
func (p *DepPackage) SignatureNames() []string {
	names := make([]string, 0, len(p.signatures))
	for name := range p.signatures {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Signatures returns the signature files by package path.
func (p *DepPackage) Signatures() map[string][]byte {
	out := make(map[string][]byte, len(p.signatures))
	for name, data := range p.signatures {
		out[name] = append([]byte(nil), data...)
	}
	return out
}

// AddSignature adds a signature file and returns its path. The manifest is
// frozen first, so the signature stays valid when the package is written.
func (p *DepPackage) AddSignature(kind string, data []byte) (string, error) {
	if !depSignatureKindPattern.MatchString(kind) {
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
		name := fmt.Sprintf("%s%s-%d.json", DepSignaturesDir, kind, i)
		if _, taken := p.signatures[name]; !taken {
			p.signatures[name] = append([]byte(nil), data...)
			return name, nil
		}
	}
}

// RemoveSignatures drops every signature.
func (p *DepPackage) RemoveSignatures() {
	p.signatures = nil
}

// Pack writes the package as a zip. The same package gives the same bytes.
func (p *DepPackage) Pack() ([]byte, error) {
	manifest, err := p.ManifestJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	write := func(name string, data []byte) error {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: depZipEpoch}
		header.SetMode(0o644)
		w, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	if err := write(DepManifestFile, manifest); err != nil {
		return nil, err
	}
	if err := write(DepImplementationFile, p.implementation); err != nil {
		return nil, err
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

// ReadDepPackage opens a .rdep package and checks its layout, hashes and
// implementation. It does not check signatures.
func ReadDepPackage(data []byte) (*DepPackage, error) {
	if len(data) > maxDepPackageBytes {
		return nil, fmt.Errorf("dependency package is larger than %d MiB", maxDepPackageBytes>>20)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("not a %s package: %w", DepExtension, err)
	}
	files := map[string][]byte{}
	signatures := map[string][]byte{}
	var total int64
	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		name := entry.Name
		rest, isSignature := strings.CutPrefix(name, DepSignaturesDir)
		switch {
		case name == DepManifestFile || name == DepImplementationFile:
		case isSignature && depSignatureFilePattern.MatchString(rest):
		default:
			return nil, fmt.Errorf("unexpected file %q in a dependency package", name)
		}
		if !entry.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", name)
		}
		if _, dup := files[name]; dup {
			return nil, fmt.Errorf("the package has %s twice", name)
		}
		if _, dup := signatures[name]; dup {
			return nil, fmt.Errorf("the package has %s twice", name)
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(io.LimitReader(rc, maxDepPackageBytes-total+1))
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		total += int64(len(content))
		if total > maxDepPackageBytes {
			return nil, fmt.Errorf("dependency package unpacks to more than %d MiB", maxDepPackageBytes>>20)
		}
		if isSignature {
			signatures[name] = content
		} else {
			files[name] = content
		}
	}
	raw, ok := files[DepManifestFile]
	if !ok {
		return nil, errors.New("the package has no manifest.json")
	}
	var manifest DepManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("manifest.json: %w%s", err, needsNewerForge(lenientEngines(raw)))
	}
	if manifest.Schema != DepSchemaVersion || manifest.Kind != "dependency" {
		return nil, fmt.Errorf("manifest.json is not a schema %d dependency manifest", DepSchemaVersion)
	}
	implementation, ok := files[DepImplementationFile]
	if !ok {
		return nil, errors.New("the package has no implementation.yaml")
	}
	if len(manifest.Files) != 1 || manifest.Files[DepImplementationFile] != depSHA256(implementation) {
		return nil, errors.New("implementation.yaml doesn't match the hash manifest.json lists")
	}
	impl, err := ParseImplementation(implementation, DepImplementationFile)
	if err != nil {
		return nil, err
	}
	if impl.ID != manifest.ID || impl.Version != manifest.Version || impl.ProvidedType != manifest.ProvidedType {
		return nil, errors.New("manifest.json and implementation.yaml name different implementations")
	}
	if !sameEngines(impl.Engines, manifest.Engines) {
		return nil, errors.New("manifest.json and implementation.yaml list different engines")
	}
	return &DepPackage{
		Manifest: manifest, Implementation: impl, implementation: implementation,
		manifestRaw: append([]byte(nil), raw...), signatures: signatures,
	}, nil
}

func copyEngines(engines map[string]string) map[string]string {
	if len(engines) == 0 {
		return nil
	}
	out := make(map[string]string, len(engines))
	for engine, constraint := range engines {
		out[engine] = constraint
	}
	return out
}

func sameEngines(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for engine, constraint := range a {
		if other, ok := b[engine]; !ok || other != constraint {
			return false
		}
	}
	return true
}

func depSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// VerifyTrusted checks a package's signatures against the trusted
// publishers. An implementation runs code in every agent bound to it, so it
// must be signed by a trusted publisher whatever the app trust mode: an
// unsigned package, an invalid signature or an unknown signer is refused.
func VerifyTrusted(ctx context.Context, pkg *DepPackage) (signing.TrustResult, error) {
	evaluator, err := signing.NewEvaluator()
	if err != nil {
		return signing.TrustResult{}, fmt.Errorf("load trusted publishers: %w", err)
	}
	return verifyTrusted(ctx, evaluator, pkg)
}

func verifyTrusted(ctx context.Context, evaluator *signing.Evaluator, pkg *DepPackage) (signing.TrustResult, error) {
	manifest, err := pkg.ManifestJSON()
	if err != nil {
		return signing.TrustResult{}, err
	}
	trust := evaluator.Evaluate(ctx, pkg.Manifest.ID, manifest, pkg.Signatures(), nil)
	if err := signing.CheckPolicy(registry.AppTrustTrusted, trust, false); err != nil {
		return trust, fmt.Errorf("implementation %s %s: %w", pkg.Manifest.ID, pkg.Manifest.Version, err)
	}
	return trust, nil
}
