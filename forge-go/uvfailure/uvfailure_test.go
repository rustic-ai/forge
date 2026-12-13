package uvfailure

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// fixtures maps each recorded output in testdata/ to the cause it shows and text its Line must
// contain. Every file in testdata/*.txt must be listed here, and every entry must exist.
var fixtures = []struct {
	file  string
	cause launchevents.Cause
	line  []string
}{
	{"not_found", launchevents.CauseDependencyUnresolvable, []string{"nosuchpkg was not found in the package registry"}},
	{"no_matching_version", launchevents.CauseDependencyUnresolvable, []string{"there is no version of alpha==9.9"}},
	{"no_matching_range", launchevents.CauseDependencyUnresolvable, []string{"only alpha<=1.1 is available", "alpha>=2"}},
	{"conflict", launchevents.CauseDependencyUnresolvable, []string{"delta depend on gamma==2.0", "beta depend on gamma==1.0"}},
	{"build_failure", launchevents.CauseDependencyUnresolvable, []string{"Failed to build `brokenbuild==1.0`"}},
	{"hash_mismatch", launchevents.CauseDependencyUnresolvable, []string{"Hash mismatch for `badhash==1.0`"}},
	{"no_platform_wheel", launchevents.CauseDependencyUnresolvable, []string{"otherplat==1.0 has no wheels with a matching platform tag"}},
	{"no_python_version", launchevents.CauseDependencyUnresolvable, []string{"does not satisfy Python>=3.99", "futurepy==1.0"}},
	{"disk_full", launchevents.CauseDiskFull, []string{"No space left on device (os error 28)"}},
	{"connection_refused", launchevents.CauseNetwork, []string{"Connection refused"}},
	{"dns", launchevents.CauseNetwork, []string{"dns error", "failed to lookup address"}},
	{"timeout", launchevents.CauseTimeout, []string{"operation timed out"}},
	{"service_unavailable", launchevents.CauseServiceError, []string{"503 Service Unavailable", "/simple/alpha/"}},
	{"too_many_requests", launchevents.CauseServiceError, []string{"429 Too Many Requests"}},
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".txt"))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(data)
}

func TestClassifyRecordedOutput(t *testing.T) {
	for _, f := range fixtures {
		t.Run(f.file, func(t *testing.T) {
			got := Classify(readFixture(t, f.file))
			if got.Cause != f.cause {
				t.Fatalf("cause = %q, want %q (line %q)", got.Cause, f.cause, got.Line)
			}
			for _, want := range f.line {
				if !strings.Contains(got.Line, want) {
					t.Errorf("line %q does not contain %q", got.Line, want)
				}
			}
			assertClean(t, got.Line)
		})
	}
}

// TestClassifyTailOfOutput classifies each fixture as Forge sees it: the last 2 KiB of stderr.
func TestClassifyTailOfOutput(t *testing.T) {
	for _, f := range fixtures {
		out := strings.TrimSpace(readFixture(t, f.file))
		if len(out) > 2048 {
			out = out[len(out)-2048:]
		}
		if got := Classify("exit status 2: " + out); got.Cause != f.cause {
			t.Errorf("%s: cause = %q, want %q", f.file, got.Cause, f.cause)
		}
	}
}

func assertClean(t *testing.T, line string) {
	t.Helper()
	if n := utf8.RuneCountInString(line); n > MaxLine {
		t.Errorf("line has %d characters, want at most %d", n, MaxLine)
	}
	for _, d := range []string{"error:", "×", "╰─▶", "├─▶", "Caused by:", "\x1b", "\n"} {
		if strings.HasPrefix(line, d) || (d == "\x1b" || d == "\n") && strings.Contains(line, d) {
			t.Errorf("line %q keeps decoration %q", line, d)
		}
	}
}

func TestEveryFixtureExistsAndIsListed(t *testing.T) {
	listed := map[string]bool{}
	for _, f := range fixtures {
		listed[f.file] = true
		if info, err := os.Stat(filepath.Join("testdata", f.file+".txt")); err != nil {
			t.Errorf("fixture %s: %v", f.file, err)
		} else if info.Size() == 0 {
			t.Errorf("fixture %s is empty", f.file)
		}
	}
	files, err := filepath.Glob(filepath.Join("testdata", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".txt")
		if !listed[name] {
			t.Errorf("testdata/%s.txt is not in the fixture table", name)
		}
	}
	// Each cause uvfailure recognises has a recorded fixture.
	covered := map[launchevents.Cause]bool{}
	for _, f := range fixtures {
		covered[f.cause] = true
	}
	for _, r := range rules {
		if !covered[r.cause] {
			t.Errorf("cause %q has no fixture", r.cause)
		}
	}
}

func TestClassifyUnknown(t *testing.T) {
	for name, out := range map[string]string{
		"empty":      "",
		"blank":      "  \n\n\t\n",
		"unrelated":  "error: unexpected argument '--frobnicate' found\n\nUsage: uv pip install [OPTIONS]",
		"not found":  "error: HTTP status client error (404 Not Found) for url (http://127.0.0.1/x)",
		"python":     "error: No interpreter found for Python 3.99 in managed installations",
		"permission": "error: failed to create directory `/opt/x`: Permission denied (os error 13)",
	} {
		t.Run(name, func(t *testing.T) {
			got := Classify(out)
			if got.Cause != launchevents.CauseUnknown || got.Line != "" {
				t.Errorf("Classify = %+v, want unknown with no line", got)
			}
		})
	}
}

func TestClassifyStripsANSI(t *testing.T) {
	out := "\x1b[31m\x1b[1m×\x1b[0m No solution found when resolving dependencies:\n" +
		"  \x1b[31m╰─▶\x1b[0m Because \x1b[1mnosuchpkg\x1b[0m was not found in the package registry and you require\n" +
		"      nosuchpkg, we can conclude that your requirements are unsatisfiable.\n"
	got := Classify(out)
	if got.Cause != launchevents.CauseDependencyUnresolvable || got.Line != "nosuchpkg was not found in the package registry" {
		t.Errorf("Classify = %+v", got)
	}
}

func TestClassifyShortensLongLines(t *testing.T) {
	long := "error: Failed to fetch: `http://x/`\n  Caused by: error sending request for url (http://x/" +
		strings.Repeat("a", 500) + ")\n"
	got := Classify(long)
	if got.Cause != launchevents.CauseNetwork {
		t.Fatalf("cause = %q", got.Cause)
	}
	if n := utf8.RuneCountInString(got.Line); n != MaxLine {
		t.Errorf("line has %d characters, want %d", n, MaxLine)
	}
}

func TestError_CarriesTheCauseAndTheNamingLine(t *testing.T) {
	output := "  × No solution found when resolving dependencies:\n  ╰─▶ Because nosuchpkg was not found in the package registry and you require\n      nosuchpkg, we can conclude that your requirements are unsatisfiable.\n"
	err := New(errors.New("exit status 1"), output, "tail", nil)
	var uvErr *Error
	if !errors.As(err, &uvErr) {
		t.Fatalf("not a uv error: %v", err)
	}
	if uvErr.LaunchCause() != launchevents.CauseDependencyUnresolvable {
		t.Fatalf("cause = %s", uvErr.LaunchCause())
	}
	if got := uvErr.FailureLine(StagePackages); got != "Installing packages: nosuchpkg was not found in the package registry" {
		t.Fatalf("line = %q", got)
	}
	if err.Error() != "exit status 1: tail" {
		t.Fatalf("text = %q", err.Error())
	}
	unknown := New(errors.New("exit status 2"), "something else", "", nil).(*Error)
	if unknown.LaunchCause() != launchevents.CauseUnknown || unknown.FailureLine(StagePackages) != "" {
		t.Fatalf("unknown output classified: %+v", unknown.Result)
	}
	if New(nil, "x", "x", nil) != nil {
		t.Fatal("no error makes no error")
	}
}

// A message starts with the stage; with nothing naming the problem, the output's last line follows it.
func TestError_MessageNamesTheStage(t *testing.T) {
	named := New(errors.New("exit status 1"), readFixture(t, "not_found"), "", nil).(*Error)
	if got := named.Message(StagePython); !strings.HasPrefix(got, "Installing Python: ") || !strings.Contains(got, "nosuchpkg was not found") {
		t.Fatalf("message = %q", got)
	}
	unknown := New(errors.New("exit status 2"), "starting\n  error: the last thing went wrong\n\n", "", nil).(*Error)
	if got := unknown.Message(StagePackages); got != "Installing packages: the last thing went wrong" {
		t.Fatalf("fallback message = %q", got)
	}
	silent := New(errors.New("exit status 3"), "", "", nil).(*Error)
	if got := silent.Message(StagePackages); got != "Installing packages: exit status 3" {
		t.Fatalf("silent message = %q", got)
	}
}
