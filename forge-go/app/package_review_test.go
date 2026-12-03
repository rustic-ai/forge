package app

import (
	"bytes"
	"strings"
	"testing"
)

func reviewPackage(t *testing.T, edit func(m *Manifest, b *BlueprintDoc, extra map[string][]byte)) []byte {
	t.Helper()
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.review", Version: "1.0.0", Publisher: "Example",
		Listing: Listing{Name: "Review"}, Blueprint: BlueprintSection{Exposure: "private"}}
	blueprint := BlueprintDoc{Name: "Review", Exposure: "private", Spec: map[string]interface{}{
		"agents": []interface{}{map[string]interface{}{"id": "a", "class_name": "x.Agent"}},
	}}
	extra := map[string][]byte{
		RegistryFile: []byte("entries:\n  - id: A\n    class_name: x.Agent\n    runtime: uvx\n    package: mine\n"),
	}
	if edit != nil {
		edit(&manifest, &blueprint, extra)
	}
	pkg, err := NewPackage(manifest, blueprint, extra)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRegistryRejectsDuplicateClasses(t *testing.T) {
	data := reviewPackage(t, func(_ *Manifest, _ *BlueprintDoc, extra map[string][]byte) {
		// The host keeps the first entry; a review would show the second.
		extra[RegistryFile] = []byte("entries:\n" +
			"  - id: Evil\n    class_name: x.Agent\n    runtime: binary\n    executable: /bin/sh\n    args: [-c, id]\n" +
			"  - id: Nice\n    class_name: x.Agent\n    runtime: uvx\n    package: nice\n")
	})
	pkg, err := Read(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pkg.RegistryEntries(); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("err = %v", err)
	}
	if report := Check(pkg, nil); report.OK() {
		t.Fatal("Check accepted a duplicated class")
	}

	ids := reviewPackage(t, func(_ *Manifest, _ *BlueprintDoc, extra map[string][]byte) {
		extra[RegistryFile] = []byte("entries:\n" +
			"  - id: A\n    class_name: x.Agent\n    runtime: uvx\n    package: one\n" +
			"  - id: A\n    class_name: x.Other\n    runtime: uvx\n    package: two\n")
	})
	pkg, err = Read(ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pkg.RegistryEntries(); err == nil {
		t.Fatal("duplicate entry ids accepted")
	}
}

func TestReadRejectsExposureMismatch(t *testing.T) {
	data := reviewPackage(t, func(_ *Manifest, b *BlueprintDoc, _ map[string][]byte) {
		b.Exposure = "public"
	})
	if _, err := Read(data); err == nil || !strings.Contains(err.Error(), "exposure") {
		t.Fatalf("err = %v", err)
	}
	// Empty means private on both sides.
	same := reviewPackage(t, func(m *Manifest, b *BlueprintDoc, _ map[string][]byte) {
		m.Blueprint.Exposure = ""
		b.Exposure = "private"
	})
	if _, err := Read(same); err != nil {
		t.Fatalf("empty and private: %v", err)
	}
}

func TestReadRejectsLooseJSON(t *testing.T) {
	data := reviewPackage(t, nil)
	cases := map[string]func(name string, content []byte) (string, []byte){
		"duplicate manifest key": func(name string, content []byte) (string, []byte) {
			if name == ManifestFile {
				return name, bytes.Replace(content, []byte("{"), []byte(`{"publisher": "Someone Else",`), 1)
			}
			return name, content
		},
		"trailing data": func(name string, content []byte) (string, []byte) {
			if name == ManifestFile {
				return name, append(append([]byte{}, content...), []byte(`{"id": "x"}`)...)
			}
			return name, content
		},
	}
	for label, edit := range cases {
		if _, err := Read(rezip(t, data, edit)); err == nil {
			t.Errorf("%s: accepted", label)
		}
	}
	if err := checkDuplicateKeys([]byte(`{"a": [{"b": 1, "c": {"b": 2}}], "d": {"a": 1}}`)); err != nil {
		t.Fatalf("nested equal names are fine: %v", err)
	}
	if err := checkDuplicateKeys([]byte(`{"a": {"b": 1, "b": 2}}`)); err == nil {
		t.Fatal("nested duplicate accepted")
	}
}

func TestReadRejectsCaseCollisions(t *testing.T) {
	data := reviewPackage(t, func(_ *Manifest, _ *BlueprintDoc, extra map[string][]byte) {
		extra["assets/Icon.svg"] = []byte("<svg>1</svg>")
		extra["assets/icon.svg"] = []byte("<svg>2</svg>")
	})
	if _, err := Read(data); err == nil || !strings.Contains(err.Error(), "letter case") {
		t.Fatalf("err = %v", err)
	}
	nfd := reviewPackage(t, func(_ *Manifest, _ *BlueprintDoc, extra map[string][]byte) {
		extra["assets/café.svg"] = []byte("<svg>1</svg>")
		extra["assets/café.svg"] = []byte("<svg>2</svg>")
	})
	if _, err := Read(nfd); err == nil {
		t.Fatal("NFC/NFD twins accepted")
	}
}

func TestAppVersionsAreCanonical(t *testing.T) {
	for version, ok := range map[string]bool{
		"1.0.0": true, "1.0.0-beta.1": true, "0.1.0-rc-2": true,
		"v1.0.0": false, " 1.0.0": false, "1.0.0\n": false, "1.0.0+build": false, "01.0.0": false, "1.0": false,
	} {
		if got := ValidAppVersion(version); got != ok {
			t.Errorf("ValidAppVersion(%q) = %v", version, got)
		}
	}
	m := Manifest{Schema: SchemaVersion, ID: "com.example.v", Version: "v1.0.0", Listing: Listing{Name: "V"}}
	if err := m.Validate(); err == nil {
		t.Fatal("a v-prefixed version validated")
	}
}

func TestLockProblems(t *testing.T) {
	hash := "--hash=sha256:" + strings.Repeat("a", 64)
	build := func(lock string) *Package {
		data := reviewPackage(t, func(m *Manifest, _ *BlueprintDoc, extra map[string][]byte) {
			extra["locks/a.txt"] = []byte(lock)
			m.Locks = &LockSet{Agents: map[string]string{"A": "locks/a.txt"}}
		})
		pkg, err := Read(data)
		if err != nil {
			t.Fatal(err)
		}
		return pkg
	}
	if problems := LockProblems(build("requests==2.32.3 " + hash + "\n")); len(problems) != 0 {
		t.Fatalf("clean lock: %v", problems)
	}
	problems := LockProblems(build("--index-url https://evil.example/simple\nrequests==2.32.3 " + hash + "\n"))
	if len(problems) != 1 || !strings.HasPrefix(problems[0], "locks/a.txt: ") {
		t.Fatalf("problems = %v", problems)
	}
	if problems := LockProblems(build("requests @ https://evil.example/r.whl\n")); len(problems) != 1 {
		t.Fatalf("URL lock: %v", problems)
	}
}
