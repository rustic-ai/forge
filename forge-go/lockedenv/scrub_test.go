package lockedenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

// uv's output is scrubbed where it is produced: a token in an index URL, with and without a
// password, and the value of a secret variable never leave the node.
func TestRunUV_ScrubsItsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as uv")
	}
	script := filepath.Join(t.TempDir(), "uv")
	body := "#!/bin/sh\n" +
		"echo 'error: Failed to fetch: https://pypitoken1234@pypi.example.com/simple/nosuchpkg/' >&2\n" +
		"echo 'Caused by: https://__token__:pypi-AgEIcHlwaS5vcmc@upload.example.com/simple/' >&2\n" +
		"echo \"  ╰─▶ index refused $PRIVATE_INDEX_PASSWORD\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PRIVATE_INDEX_PASSWORD=correct-horse-battery")
	_, err := runUV(context.Background(), script, nil, env)
	var uvErr *uvfailure.Error
	if !errors.As(err, &uvErr) {
		t.Fatalf("not a uv failure: %v", err)
	}
	for _, text := range []string{uvErr.Output, uvErr.Error(), uvErr.Result.Line} {
		for _, secret := range []string{"pypitoken1234", "pypi-AgEIcHlwaS5vcmc", "__token__", "correct-horse-battery"} {
			if strings.Contains(text, secret) {
				t.Errorf("%q leaked into %q", secret, text)
			}
		}
	}
	if !strings.Contains(uvErr.Output, "https://<secret>@pypi.example.com/simple/nosuchpkg/") {
		t.Errorf("output = %q", uvErr.Output)
	}
}
