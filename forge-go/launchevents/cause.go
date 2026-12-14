package launchevents

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Cause is LaunchFailureCause: what went wrong, beside the reason, which says which stage failed.
// The verdict of a failure with a cause is decided from the cause.
type Cause string

const (
	CauseDependencyUnresolvable Cause = "dependency_unresolvable"
	CausePackageMismatch        Cause = "package_mismatch"
	// CauseConsentRequired is an agent with an effect its guild's owner hasn't agreed to: intake
	// refuses its spawn (effect-consent.md, "A refusal at intake"). Retry leads to the agreement.
	CauseConsentRequired        Cause = "consent_required"
	CauseDiskFull               Cause = "disk_full"
	CausePermissionDenied       Cause = "permission_denied"
	CauseProgramNotRunnable     Cause = "program_not_runnable"
	CauseAgentError             Cause = "agent_error"
	CauseImageNotFound          Cause = "image_not_found"
	CauseRegistryRefused        Cause = "registry_refused"
	CauseInvalidContainerConfig Cause = "invalid_container_config"
	CauseForgeMisconfigured     Cause = "forge_misconfigured"
	CauseNetwork                Cause = "network"
	CauseTimeout                Cause = "timeout"
	CauseServiceError           Cause = "service_error"
	CauseResourcesExhausted     Cause = "resources_exhausted"
	CauseRuntimeUnreachable     Cause = "runtime_unreachable"
	CauseUnknown                Cause = "unknown"
)

// AllCauses lists every cause, in core's order.
var AllCauses = []Cause{
	CauseDependencyUnresolvable, CausePackageMismatch, CauseConsentRequired, CauseDiskFull, CausePermissionDenied,
	CauseProgramNotRunnable, CauseAgentError, CauseImageNotFound, CauseRegistryRefused,
	CauseInvalidContainerConfig, CauseForgeMisconfigured, CauseNetwork, CauseTimeout, CauseServiceError,
	CauseResourcesExhausted, CauseRuntimeUnreachable, CauseUnknown,
}

// finalCauses is FINAL_CAUSES: causes no retry clears.
var finalCauses = map[Cause]bool{
	CauseDependencyUnresolvable: true,
	CausePackageMismatch:        true,
	CauseConsentRequired:        true,
	CauseDiskFull:               true,
	CausePermissionDenied:       true,
	CauseProgramNotRunnable:     true,
	CauseAgentError:             true,
	CauseImageNotFound:          true,
	CauseRegistryRefused:        true,
	CauseInvalidContainerConfig: true,
	CauseForgeMisconfigured:     true,
}

// IsKnownCause reports whether cause is one of core's causes.
func IsKnownCause(cause Cause) bool {
	for _, c := range AllCauses {
		if c == cause {
			return true
		}
	}
	return false
}

// ReadCause reads a cause from the wire: empty is no cause, and one this Forge doesn't know is
// unknown.
func ReadCause(value string) Cause {
	c := Cause(strings.TrimSpace(value))
	if c == "" || IsKnownCause(c) {
		return c
	}
	return CauseUnknown
}

// ReadCauseOrNone reads a cause from the wire as ReadCause does, leaving an absent one empty.
func ReadCauseOrNone(value string) Cause {
	if value == "" {
		return ""
	}
	return ReadCause(value)
}

// Verdict is the one rule for whether a failure ends its launch: from its cause when it has one
// other than unknown, else from its reason. agent_class_not_found's own rule (try another node)
// is the scheduler's, applied before this.
func Verdict(reason Reason, cause Cause) bool {
	if cause != "" && cause != CauseUnknown {
		return finalCauses[cause]
	}
	return IsTerminal(reason)
}

// IsTemporaryCause reports a classified cause that an outage produces: repeating is what an outage
// does, so such failures keep their retries.
func IsTemporaryCause(cause Cause) bool {
	switch cause {
	case CauseNetwork, CauseTimeout, CauseServiceError, CauseResourcesExhausted, CauseRuntimeUnreachable:
		return true
	}
	return false
}

// CauseForErrno classifies an operating-system error by its errno, or returns "" when it has none
// this knows.
func CauseForErrno(err error) Cause {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return ""
	}
	switch errno {
	case syscall.ENOENT, syscall.ENOEXEC:
		return CauseProgramNotRunnable
	case syscall.EACCES, syscall.EPERM:
		return CausePermissionDenied
	case syscall.EAGAIN, syscall.ENOMEM:
		return CauseResourcesExhausted
	case syscall.ENOSPC:
		return CauseDiskFull
	case syscall.ETIMEDOUT:
		return CauseTimeout
	case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EHOSTUNREACH,
		syscall.ENETUNREACH, syscall.ENETDOWN, syscall.EPIPE:
		return CauseNetwork
	}
	return ""
}

// CauseForStartError classifies an error from starting an agent's process. E2BIG has its own
// reason (launch_config_too_large) and no cause.
func CauseForStartError(err error) Cause {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == syscall.E2BIG {
		return ""
	}
	return CauseForErrno(err)
}

// CauseForFileError classifies an error writing a launch's files or preparing its directory: a
// full disk or a permission error no retry clears; anything else is unknown.
func CauseForFileError(err error) Cause {
	switch c := CauseForErrno(err); c {
	case CauseDiskFull, CausePermissionDenied, CauseResourcesExhausted:
		return c
	}
	return CauseUnknown
}

// CauseForNetworkError classifies an error reaching a service: a network error or a timeout, else
// unknown.
func CauseForNetworkError(err error) Cause {
	if err == nil {
		return ""
	}
	if errors.Is(err, syscall.ETIMEDOUT) || isTimeout(err) {
		return CauseTimeout
	}
	if c := CauseForErrno(err); c == CauseNetwork || c == CauseTimeout {
		return c
	}
	lower := strings.ToLower(err.Error())
	for _, s := range []string{"connection refused", "connection reset", "no such host", "network is unreachable", "broken pipe", "eof"} {
		if strings.Contains(lower, s) {
			return CauseNetwork
		}
	}
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") {
		return CauseTimeout
	}
	return CauseUnknown
}

func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// MessageLimit is the most of a failure's message an event or status carries.
const MessageLimit = 500

var normalizers = []struct {
	re   *regexp.Regexp
	with string
}{
	// ISO times and dates, then clock times.
	{regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`), "<time>"},
	{regexp.MustCompile(`\b\d{1,2}:\d{2}:\d{2}(\.\d+)?\b`), "<time>"},
	// Launch ids (ULIDs) and UUIDs, before hex and numbers.
	{regexp.MustCompile(`\b[0-9A-HJKMNP-TV-Z]{26}\b`), "<id>"},
	{regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`), "<id>"},
	// Temporary paths.
	{regexp.MustCompile(`(/private)?(/var/folders|/tmp|/var/tmp)/\S*`), "<tmp>"},
	{regexp.MustCompile(`(?i)[A-Z]:\\(Users\\[^\\\s]+\\AppData\\Local\\Temp|Windows\\Temp)\\\S*`), "<tmp>"},
	// Durations, then process ids, then long hex.
	{regexp.MustCompile(`\b\d+(\.\d+)?\s?(ms|µs|us|ns|s|sec|secs|seconds|m|min|minutes|h)\b`), "<duration>"},
	{regexp.MustCompile(`(?i)\b(pid|process)[ =:]*\d+\b`), "$1 <pid>"},
	{regexp.MustCompile(`\b(0x)?[0-9a-fA-F]{12,}\b`), "<hex>"},
	{regexp.MustCompile(`\s+`), " "},
}

// NormalizeMessage removes what changes between two identical failures: times, durations, process
// ids, temporary paths, launch ids and hex ids.
func NormalizeMessage(message string) string {
	s := message
	for _, n := range normalizers {
		s = n.re.ReplaceAllString(s, n.with)
	}
	return strings.TrimSpace(s)
}

// Fingerprint identifies a failure for the repeated-failure rule: its reason, cause and normalized
// message.
func Fingerprint(reason Reason, cause Cause, message string) string {
	sum := sha256.Sum256([]byte(string(reason) + "|" + string(cause) + "|" + NormalizeMessage(message)))
	return hex.EncodeToString(sum[:16])
}

// CutMessage keeps at most MessageLimit bytes of a failure's message, on a rune boundary. The
// message is extracted (the line naming the problem) before it is cut, so the cut drops detail,
// never the point.
func CutMessage(message string) string {
	if len(message) <= MessageLimit {
		return message
	}
	cut := message[:MessageLimit]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
