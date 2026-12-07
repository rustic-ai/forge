package dependencies

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const testImplementationYAML = `id: ai.rustic.example
version: 1.2.0
display_name: Example
class_name: example.Resolver
provided_type: example.Thing
package: example-resolver==1.2.0
`

func TestDepPackageRoundTripsDeterministically(t *testing.T) {
	pkg, err := NewDepPackage([]byte(testImplementationYAML), "Example Co")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.FileName() != "ai.rustic.example-1.2.0.rdep" {
		t.Fatalf("file name = %s", pkg.FileName())
	}
	if _, err := pkg.AddSignature("ed25519", []byte(`{"sig":"x"}`)); err != nil {
		t.Fatal(err)
	}
	first, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	second, _ := pkg.Pack()
	if !bytes.Equal(first, second) {
		t.Fatal("packing twice gave different bytes")
	}
	read, err := ReadDepPackage(first)
	if err != nil {
		t.Fatal(err)
	}
	if read.Implementation.ID != "ai.rustic.example" || read.Manifest.Publisher != "Example Co" {
		t.Fatalf("read = %+v", read.Manifest)
	}
	if names := read.SignatureNames(); len(names) != 1 || names[0] != "signatures/ed25519-1.json" {
		t.Fatalf("signatures = %v", names)
	}
	want, _ := pkg.ManifestJSON()
	got, _ := read.ManifestJSON()
	if !bytes.Equal(want, got) {
		t.Fatal("the signed manifest bytes changed")
	}
}

func repack(t *testing.T, data []byte, edit func(name string, body []byte) (string, []byte)) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, file := range reader.File {
		rc, _ := file.Open()
		body, _ := io.ReadAll(rc)
		_ = rc.Close()
		name, body := edit(file.Name, body)
		if name == "" {
			continue
		}
		w, _ := writer.Create(name)
		_, _ = w.Write(body)
	}
	_ = writer.Close()
	return buf.Bytes()
}

func TestReadDepPackageRefusesTamperingAndStrayFiles(t *testing.T) {
	pkg, err := NewDepPackage([]byte(testImplementationYAML), "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := pkg.Pack()
	cases := map[string][]byte{
		"tampered": repack(t, data, func(name string, body []byte) (string, []byte) {
			if name == DepImplementationFile {
				return name, []byte(strings.Replace(string(body), "1.2.0\n", "1.2.0\n#\n", 1))
			}
			return name, body
		}),
		"stray file": repack(t, data, func(name string, body []byte) (string, []byte) {
			if name == DepImplementationFile {
				return "setup.py", body
			}
			return name, body
		}),
		"no manifest": repack(t, data, func(name string, body []byte) (string, []byte) {
			if name == DepManifestFile {
				return "", nil
			}
			return name, body
		}),
		"not a zip": []byte("nope"),
	}
	for name, bad := range cases {
		if _, err := ReadDepPackage(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVerifyTrustedRefusesUnsignedImplementations(t *testing.T) {
	// The app trust mode doesn't matter: implementations always need a
	// trusted publisher.
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustWarn)
	pkg, err := NewDepPackage([]byte(testImplementationYAML), "Example Co")
	if err != nil {
		t.Fatal(err)
	}
	_, err = verifyTrusted(context.Background(), &signing.Evaluator{Store: &signing.TrustStore{}}, pkg)
	if err == nil || !errors.Is(err, signing.ErrNotAllowed) {
		t.Fatalf("an unsigned implementation was accepted: %v", err)
	}
}
