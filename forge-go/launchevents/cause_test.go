package launchevents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testdata/launch_failure_causes.json is generated from core, as Studio's
// cypress/fixtures/launchFailureCauses.json is. Regenerate it from rustic-ai/core with:
//
//	poetry run python -c 'import json; from rustic_ai.core.agents.system.launch import LaunchFailureCause as C; print(json.dumps({"causes": [c.value for c in C]}, indent=2))'
func TestAllCauses_EqualsCoresEnum(t *testing.T) {
	raw, err := os.ReadFile("testdata/launch_failure_causes.json")
	require.NoError(t, err)
	var fixture struct {
		Causes []Cause `json:"causes"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	assert.Equal(t, fixture.Causes, AllCauses)
}

func TestVerdict_TheCauseDecidesWhenSet(t *testing.T) {
	// dependency_install_failed alone is retried; its cause decides.
	assert.False(t, Verdict(ReasonDependencyInstall, ""))
	assert.True(t, Verdict(ReasonDependencyInstall, CauseDependencyUnresolvable))
	assert.True(t, Verdict(ReasonDependencyInstall, CausePackageMismatch))
	// An intake refusal for an effect not agreed ends its launch: Retry leads to the agreement.
	assert.True(t, Verdict(ReasonSpawnRejected, CauseConsentRequired))
	assert.False(t, Verdict(ReasonDependencyInstall, CauseNetwork))
	// unknown falls back to the reason.
	assert.False(t, Verdict(ReasonDependencyInstall, CauseUnknown))
	assert.True(t, Verdict(ReasonCredentialMissing, CauseUnknown))
	// A temporary cause makes a reason that is final alone retried.
	assert.False(t, Verdict(ReasonCredentialMissing, CauseTimeout))
	for _, c := range AllCauses {
		final := Verdict(ReasonInternalError, c)
		if c == CauseUnknown {
			continue
		}
		assert.Equal(t, !IsTemporaryCause(c), final, "cause %s", c)
	}
}

func TestReadCause_AnUnknownCauseIsUnknown(t *testing.T) {
	assert.Equal(t, CauseNetwork, ReadCause("network"))
	assert.Equal(t, CauseUnknown, ReadCause("cosmic_rays"))
	assert.Equal(t, Cause(""), ReadCauseOrNone(""))
	assert.Equal(t, CauseUnknown, ReadCauseOrNone("cosmic_rays"))
}

func TestCauseForErrno(t *testing.T) {
	cases := map[syscall.Errno]Cause{
		syscall.ENOENT: CauseProgramNotRunnable, syscall.ENOEXEC: CauseProgramNotRunnable,
		syscall.EACCES: CausePermissionDenied, syscall.EPERM: CausePermissionDenied,
		syscall.EAGAIN: CauseResourcesExhausted, syscall.ENOMEM: CauseResourcesExhausted,
		syscall.ENOSPC: CauseDiskFull, syscall.ETIMEDOUT: CauseTimeout, syscall.ECONNREFUSED: CauseNetwork,
	}
	for errno, want := range cases {
		err := fmt.Errorf("start: %w", &os.PathError{Op: "fork/exec", Path: "/x", Err: errno})
		assert.Equal(t, want, CauseForErrno(err), "errno %v", errno)
	}
	assert.Equal(t, Cause(""), CauseForErrno(errors.New("plain")))
	assert.Equal(t, Cause(""), CauseForStartError(&os.PathError{Op: "fork/exec", Err: syscall.E2BIG}))
}

func TestCauseForFileError(t *testing.T) {
	assert.Equal(t, CauseDiskFull, CauseForFileError(&os.PathError{Op: "write", Err: syscall.ENOSPC}))
	assert.Equal(t, CausePermissionDenied, CauseForFileError(&os.PathError{Op: "open", Err: syscall.EACCES}))
	assert.Equal(t, CauseUnknown, CauseForFileError(errors.New("odd")))
}

func TestCauseForNetworkError(t *testing.T) {
	assert.Equal(t, CauseNetwork, CauseForNetworkError(errors.New("dial tcp: connection refused")))
	assert.Equal(t, CauseTimeout, CauseForNetworkError(errors.New("context deadline exceeded")))
	assert.Equal(t, CauseUnknown, CauseForNetworkError(errors.New("bad frame")))
}

func TestFingerprint_IgnoresWhatChangesBetweenAttempts(t *testing.T) {
	a := Fingerprint(ReasonDependencyInstall, CauseUnknown,
		"2026-12-13T10:00:01Z uv pid 4321 failed after 3.2s in /tmp/forge-abc/x for launch 01JF0000000000000000000000 hash deadbeefdeadbeef")
	b := Fingerprint(ReasonDependencyInstall, CauseUnknown,
		"2026-12-13T10:05:44Z uv pid 9999 failed after 1.1s in /tmp/forge-xyz/y for launch 01JF1111111111111111111111 hash 0123456789abcdef")
	assert.Equal(t, a, b)
	assert.NotEqual(t, a, Fingerprint(ReasonDependencyInstall, CauseUnknown, "a different failure"))
	assert.NotEqual(t, a, Fingerprint(ReasonExecFailed, CauseUnknown,
		"2026-12-13T10:00:01Z uv pid 4321 failed after 3.2s in /tmp/forge-abc/x for launch 01JF0000000000000000000000 hash deadbeefdeadbeef"))
}

func TestCutMessage_KeepsValidUTF8(t *testing.T) {
	long := strings.Repeat("é", MessageLimit)
	cut := CutMessage(long)
	assert.LessOrEqual(t, len(cut), MessageLimit)
	assert.True(t, utf8.ValidString(cut))
	assert.Equal(t, "short", CutMessage("short"))
}

func TestFailedWith_CarriesTheCauseAndItsVerdict(t *testing.T) {
	e := FailedWith("g", "a", "L", ReasonDependencyInstall, CauseDependencyUnresolvable, "x")
	assert.True(t, e.Terminal)
	if assert.NotNil(t, e.Cause) {
		assert.Equal(t, CauseDependencyUnresolvable, *e.Cause)
	}
	plain := Failed("g", "a", "L", ReasonDependencyInstall, "x")
	assert.Nil(t, plain.Cause)
	assert.False(t, plain.Terminal)
}
