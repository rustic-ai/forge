package command

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/rustic-ai/forge/forge-go/app/signing"
)

var realIsTerminal = isTerminal

func TestSigstoreIDTokenChoice(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	defer func(login func(context.Context, signing.LoginOptions) (string, string, error)) { signLogin = login }(signLogin)
	defer func() { appSignToken, appSignLogin, appSignProvider = "", false, "" }()

	var gotProvider string
	logins := 0
	signLogin = func(_ context.Context, opts signing.LoginOptions) (string, string, error) {
		logins++
		gotProvider = opts.Provider
		return "browser-token", "dev@example.com", nil
	}
	run := func() (string, string, error) {
		var stderr bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetErr(&stderr)
		token, err := sigstoreIDToken(cmd)
		return token, stderr.String(), err
	}

	// An explicit token wins.
	appSignToken = "flag-token"
	t.Setenv("SIGSTORE_ID_TOKEN", "env-token")
	if token, _, _ := run(); token != "flag-token" {
		t.Fatalf("token = %q", token)
	}
	// Then the environment.
	appSignToken = ""
	if token, _, _ := run(); token != "env-token" || logins != 0 {
		t.Fatalf("token = %q, logins %d", token, logins)
	}
	// --login signs in even when the environment has a token, and warns
	// that the identity becomes public.
	appSignLogin, appSignProvider = true, "github"
	token, stderr, err := run()
	if err != nil || token != "browser-token" || logins != 1 || gotProvider != "github" {
		t.Fatalf("token %q err %v logins %d provider %q", token, err, logins, gotProvider)
	}
	if !strings.Contains(stderr, "public") || !strings.Contains(stderr, "Signed in as dev@example.com") {
		t.Fatalf("stderr = %q", stderr)
	}
	// Without a token or a terminal (CI), it says how to get one.
	defer func(f func(*os.File) bool) { isTerminal = f }(isTerminal)
	isTerminal = func(*os.File) bool { return false }
	appSignLogin = false
	t.Setenv("SIGSTORE_ID_TOKEN", "")
	if _, _, err := run(); err != signing.ErrNoAmbientToken || logins != 1 {
		t.Fatalf("err = %v, logins %d", err, logins)
	}
	// In a terminal, it signs in.
	isTerminal = func(*os.File) bool { return true }
	if token, _, err := run(); err != nil || token != "browser-token" || logins != 2 {
		t.Fatalf("terminal: token %q err %v logins %d", token, err, logins)
	}
	// /dev/null isn't a terminal, though it is a character device.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()
	if term := realIsTerminal(devNull); term {
		t.Fatal("/dev/null counted as a terminal")
	}
}
