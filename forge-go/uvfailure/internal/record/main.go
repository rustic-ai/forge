// Command record records uv's stderr for each failure kind uvfailure classifies, into
// uvfailure/testdata. It serves every index itself on 127.0.0.1 and runs uv with --no-cache, a
// temporary cache and UV_PYTHON_DOWNLOADS=never, so nothing is fetched from the internet. The one
// exception by design is the dns fixture, whose host ends in .invalid and so never resolves.
//
// Run from forge-go:
//
//	go run ./uvfailure/internal/record [-out uvfailure/testdata] [-only kind,kind]
//
// It needs uv and a Python uv can find on PATH. disk_full needs macOS (hdiutil) and is skipped
// elsewhere, keeping the existing fixture.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// dist is one file in the local index.
type dist struct {
	project  string
	filename string
	data     []byte
	// requiresPython, when set, is advertised in the index and the wheel's metadata.
	requiresPython string
}

func main() {
	out := flag.String("out", "uvfailure/testdata", "directory to write fixtures into")
	only := flag.String("only", "", "comma-separated kinds to record (default: all)")
	flag.Parse()

	want := map[string]bool{}
	for _, k := range strings.Split(*only, ",") {
		if k = strings.TrimSpace(k); k != "" {
			want[k] = true
		}
	}
	selected := func(kind string) bool { return len(want) == 0 || want[kind] }

	work, err := os.MkdirTemp("", "uvfailure-record-")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(work) }()
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}

	index := serveIndex(buildDists())
	defer func() { _ = index.Close() }()
	indexURL := "http://" + index.Addr().String() + "/simple"

	venv := filepath.Join(work, "venv")
	if _, err := uv(work, nil, "venv", "--no-cache", venv); err != nil {
		log.Fatalf("uv venv: %v", err)
	}

	install := func(index string, reqs ...string) []string {
		args := []string{"pip", "install", "--no-cache", "--python", venv, "--index-url", index}
		return append(args, reqs...)
	}
	installHashed := func(index, line string) []string {
		req := filepath.Join(work, "requirements-hashed.txt")
		if err := os.WriteFile(req, []byte(line+"\n"), 0o644); err != nil {
			log.Fatal(err)
		}
		return []string{"pip", "install", "--no-cache", "--python", venv, "--index-url", index, "-r", req}
	}
	compiles := 0
	compile := func(index string, reqs ...string) []string {
		compiles++
		req := filepath.Join(work, fmt.Sprintf("requirements-%d.in", compiles))
		if err := os.WriteFile(req, []byte(strings.Join(reqs, "\n")+"\n"), 0o644); err != nil {
			log.Fatal(err)
		}
		return []string{"pip", "compile", "--no-cache", "--index-url", index, req}
	}

	closedPort := freePort()
	hang := serveHang()
	defer func() { _ = hang.Close() }()
	unavailable := serveStatus(http.StatusServiceUnavailable)
	defer func() { _ = unavailable.Close() }()
	tooMany := serveStatus(http.StatusTooManyRequests)
	defer func() { _ = tooMany.Close() }()

	type scenario struct {
		kind string
		args []string
		env  []string
	}
	scenarios := []scenario{
		{"not_found", compile(indexURL, "nosuchpkg"), nil},
		{"no_matching_version", compile(indexURL, "alpha==9.9"), nil},
		{"conflict", compile(indexURL, "beta", "delta"), nil},
		{"build_failure", install(indexURL, "brokenbuild"), nil},
		{"hash_mismatch", installHashed(indexURL, "badhash==1.0 --hash=sha256:"+strings.Repeat("0", 64)), nil},
		{"no_matching_range", compile(indexURL, "alpha>=2"), nil},
		{"no_platform_wheel", install(indexURL, "otherplat"), nil},
		{"no_python_version", install(indexURL, "futurepy"), nil},
		{"connection_refused", compile(fmt.Sprintf("http://127.0.0.1:%d/simple", closedPort), "alpha"), nil},
		{"dns", compile("http://no-such-host.invalid/simple", "alpha"), nil},
		{"timeout", compile("http://"+hang.Addr().String()+"/simple", "alpha"), []string{"UV_HTTP_TIMEOUT=2"}},
		{"service_unavailable", compile("http://"+unavailable.Addr().String()+"/simple", "alpha"), nil},
		{"too_many_requests", compile("http://"+tooMany.Addr().String()+"/simple", "alpha"), nil},
	}
	for _, s := range scenarios {
		if !selected(s.kind) {
			continue
		}
		stderr, err := uv(work, s.env, s.args...)
		if err == nil {
			log.Fatalf("%s: uv succeeded, expected a failure", s.kind)
		}
		write(*out, s.kind, stderr, work)
	}

	if selected("disk_full") {
		if runtime.GOOS != "darwin" {
			log.Printf("disk_full: skipped (needs hdiutil); keeping the existing fixture")
		} else if stderr, ok := recordDiskFull(work, indexURL); ok {
			write(*out, "disk_full", stderr, work)
		}
	}
}

// uv runs uv in dir with an isolated cache and no Python downloads, returning its stderr.
func uv(dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.Command("uv", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"UV_CACHE_DIR="+filepath.Join(dir, "cache"),
		"UV_PYTHON_DOWNLOADS=never",
		"UV_NO_PROGRESS=1",
		"UV_HTTP_RETRIES=0",
		"UV_NO_CONFIG=1",
		"NO_COLOR=1",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

// write saves a fixture, replacing the temporary work directory and the ephemeral ports in it
// with stable placeholders.
func write(out, kind, stderr, work string) {
	text := stderr
	for _, dir := range []string{work, resolved(work)} {
		text = strings.ReplaceAll(text, dir, "<tmp>")
	}
	// uv's --no-cache keeps its own temporary cache under the system temp directory.
	sys := strings.TrimSuffix(os.TempDir(), "/")
	for _, dir := range []string{resolved(sys), sys} {
		text = strings.ReplaceAll(text, dir, "<systmp>")
	}
	text = portPattern(text)
	path := filepath.Join(out, kind+".txt")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("%s: wrote %s (%d bytes)", kind, path, len(text))
}

func resolved(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return r
	}
	return dir
}

// portPattern replaces 127.0.0.1:<port> with 127.0.0.1:<port> placeholders.
func portPattern(s string) string {
	var b strings.Builder
	const host = "127.0.0.1:"
	for {
		i := strings.Index(s, host)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i+len(host)])
		s = s[i+len(host):]
		j := 0
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j > 0 {
			b.WriteString("<port>")
		}
		s = s[j:]
	}
}

func buildDists() []dist {
	var ds []dist
	add := func(project, version string, requires []string, tag string) {
		name, data := wheel(project, version, requires, tag, nil)
		ds = append(ds, dist{project: project, filename: name, data: data})
	}
	// alpha exists, but only as 1.0 and 1.1.
	add("alpha", "1.0", nil, "py3-none-any")
	add("alpha", "1.1", nil, "py3-none-any")
	// beta and delta need different versions of gamma.
	add("gamma", "1.0", nil, "py3-none-any")
	add("gamma", "2.0", nil, "py3-none-any")
	add("beta", "1.0", []string{"gamma==1.0"}, "py3-none-any")
	add("delta", "1.0", []string{"gamma==2.0"}, "py3-none-any")
	// otherplat has a wheel for Windows only.
	add("otherplat", "1.0", nil, "py3-none-win_amd64")
	// futurepy needs a Python that does not exist yet.
	name, data := wheel("futurepy", "1.0", []string{"Requires-Python: >=3.99"}, "py3-none-any", nil)
	ds = append(ds, dist{project: "futurepy", filename: name, data: data, requiresPython: ">=3.99"})
	// badhash is pinned in its requirements file with a hash it does not have.
	add("badhash", "1.0", nil, "py3-none-any")
	// brokenbuild is an sdist whose build fails.
	ds = append(ds, dist{project: "brokenbuild", filename: "brokenbuild-1.0.tar.gz", data: brokenSdist()})
	// bigpkg carries a large file, for disk_full.
	big := map[string][]byte{"bigpkg/blob.bin": bytes.Repeat([]byte("x"), 8<<20)}
	name, data = wheel("bigpkg", "1.0", nil, "py3-none-any", big)
	ds = append(ds, dist{project: "bigpkg", filename: name, data: data})
	return ds
}

// wheel builds a minimal, valid wheel.
func wheel(project, version string, requires []string, tag string, extra map[string][]byte) (string, []byte) {
	filename := fmt.Sprintf("%s-%s-%s.whl", project, version, tag)
	distInfo := fmt.Sprintf("%s-%s.dist-info", project, version)
	meta := fmt.Sprintf("Metadata-Version: 2.1\nName: %s\nVersion: %s\n", project, version)
	for _, r := range requires {
		if strings.HasPrefix(r, "Requires-Python:") {
			meta += r + "\n"
			continue
		}
		meta += "Requires-Dist: " + r + "\n"
	}
	files := map[string][]byte{
		project + "/__init__.py":    []byte("\n"),
		distInfo + "/METADATA":      []byte(meta),
		distInfo + "/WHEEL":         []byte("Wheel-Version: 1.0\nGenerator: uvfailure-record\nRoot-Is-Purelib: true\nTag: " + tag + "\n"),
		distInfo + "/top_level.txt": []byte(project + "\n"),
	}
	for k, v := range extra {
		files[k] = v
	}
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	var record strings.Builder
	for _, n := range names {
		sum := sha256.Sum256(files[n])
		fmt.Fprintf(&record, "%s,sha256=%s,%d\n", n, base64.RawURLEncoding.EncodeToString(sum[:]), len(files[n]))
	}
	record.WriteString(distInfo + "/RECORD,,\n")
	files[distInfo+"/RECORD"] = []byte(record.String())
	names = append(names, distInfo+"/RECORD")

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			log.Fatal(err)
		}
		if _, err := w.Write(files[n]); err != nil {
			log.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		log.Fatal(err)
	}
	return filename, buf.Bytes()
}

// brokenSdist builds an sdist with an in-tree build backend that raises. An in-tree backend needs
// no build requirements, so uv builds it without fetching setuptools from the internet.
func brokenSdist() []byte {
	files := []struct{ name, body string }{
		{"brokenbuild-1.0/PKG-INFO", "Metadata-Version: 2.1\nName: brokenbuild\nVersion: 1.0\n"},
		{"brokenbuild-1.0/pyproject.toml", "[build-system]\nrequires = []\nbuild-backend = \"backend\"\nbackend-path = [\".\"]\n"},
		{"brokenbuild-1.0/backend.py", "def _fail(*args, **kwargs):\n" +
			"    raise RuntimeError(\"brokenbuild cannot be built on this machine\")\n\n" +
			"get_requires_for_build_wheel = _fail\n" +
			"prepare_metadata_for_build_wheel = _fail\n" +
			"build_wheel = _fail\n" +
			"build_sdist = _fail\n"},
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), ModTime: time.Unix(0, 0)}
		if err := tw.WriteHeader(hdr); err != nil {
			log.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			log.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		log.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

// serveIndex serves a PEP 503 simple index of ds on 127.0.0.1.
func serveIndex(ds []dist) net.Listener {
	byProject := map[string][]dist{}
	files := map[string]dist{}
	for _, d := range ds {
		byProject[d.project] = append(byProject[d.project], d)
		files[d.filename] = d
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/simple/", func(w http.ResponseWriter, r *http.Request) {
		project := strings.Trim(strings.TrimPrefix(r.URL.Path, "/simple/"), "/")
		if project == "" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, "<!DOCTYPE html><html><body>\n")
			for p := range byProject {
				_, _ = fmt.Fprintf(w, "<a href=\"/simple/%s/\">%s</a>\n", p, p)
			}
			_, _ = fmt.Fprint(w, "</body></html>\n")
			return
		}
		entries, ok := byProject[project]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "<!DOCTYPE html><html><body>\n")
		for _, d := range entries {
			sum := sha256.Sum256(d.data)
			attr := ""
			if d.requiresPython != "" {
				attr = fmt.Sprintf(" data-requires-python=\"%s\"", html.EscapeString(d.requiresPython))
			}
			_, _ = fmt.Fprintf(w, "<a href=\"/files/%s#sha256=%s\"%s>%s</a>\n", d.filename, hex.EncodeToString(sum[:]), attr, d.filename)
		}
		_, _ = fmt.Fprint(w, "</body></html>\n")
	})
	mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
		d, ok := files[strings.TrimPrefix(r.URL.Path, "/files/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, d.filename, time.Unix(0, 0), bytes.NewReader(d.data))
	})
	return serve(mux)
}

// serveStatus answers every request with status.
func serveStatus(status int) net.Listener {
	return serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		http.Error(w, http.StatusText(status), status)
	}))
}

// serveHang accepts connections and never answers.
func serveHang() net.Listener {
	ln := listen()
	go func() {
		var held []net.Conn
		for {
			c, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					_ = c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	return ln
}

func serve(h http.Handler) net.Listener {
	ln := listen()
	go func() { _ = http.Serve(ln, h) }()
	return ln
}

func listen() net.Listener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	return ln
}

// freePort returns a port on 127.0.0.1 that nothing listens on.
func freePort() int {
	ln := listen()
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// recordDiskFull installs bigpkg (an 8 MiB file) into a venv on a 4 MiB disk image the tool
// creates, mounts privately and detaches.
func recordDiskFull(work, indexURL string) (string, bool) {
	image := filepath.Join(work, "small.dmg")
	mount := filepath.Join(work, "small")
	if err := run("hdiutil", "create", "-size", "4m", "-fs", "HFS+", "-volname", "uvfailure", image); err != nil {
		log.Printf("disk_full: hdiutil create: %v", err)
		return "", false
	}
	if err := os.MkdirAll(mount, 0o755); err != nil {
		log.Fatal(err)
	}
	if err := run("hdiutil", "attach", "-nobrowse", "-mountpoint", mount, image); err != nil {
		log.Printf("disk_full: hdiutil attach: %v", err)
		return "", false
	}
	defer func() { _ = run("hdiutil", "detach", "-force", mount) }()

	venv := filepath.Join(mount, "venv")
	if _, err := uv(work, nil, "venv", "--no-cache", venv); err != nil {
		log.Printf("disk_full: uv venv: %v", err)
		return "", false
	}
	stderr, err := uv(work, []string{"UV_LINK_MODE=copy"}, "pip", "install", "--no-cache", "--python", venv,
		"--index-url", indexURL, "bigpkg")
	if err == nil {
		log.Printf("disk_full: uv succeeded, expected a failure")
		return "", false
	}
	return stderr, true
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}
