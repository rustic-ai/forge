// Package uvfailure classifies uv's error output: which launch failure cause it shows, and the one
// line that names the problem.
//
// uv's messages are text, not an interface. Every pattern here is tested against output recorded
// from real uv (testdata/, recorded by internal/record); a uv upgrade that rewords one fails the
// tests rather than silently turning a cause into unknown.
package uvfailure

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// MaxLine is the most characters Result.Line holds.
const MaxLine = 300

// Result is what uv's output shows.
type Result struct {
	Cause launchevents.Cause // CauseUnknown when no pattern matches
	Line  string             // the line naming the problem, trimmed of uv's decorations ("error:", "×", "╰─▶", ANSI codes); "" when unknown
}

// rule recognises one kind of failure in a logical line of uv's output. extract, when set, picks
// the part of the line that names the problem; it returns "" to use the whole line.
type rule struct {
	cause   launchevents.Cause
	pattern *regexp.Regexp
	extract func(line string, match []string) string
}

// clause returns the pattern's first group as the line.
func clause(_ string, match []string) string {
	if len(match) > 1 {
		return match[1]
	}
	return ""
}

// because returns a resolver explanation's first premise: "Because X, we can conclude ..." → X.
func because(line string, _ []string) string {
	m := becausePattern.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	return m[1]
}

// keepTail keeps the end of a long line, where uv puts the OS error after the paths it names.
func keepTail(line string, _ []string) string {
	runes := []rune(line)
	if len(runes) <= MaxLine {
		return line
	}
	return "…" + string(runes[len(runes)-(MaxLine-1):])
}

var becausePattern = regexp.MustCompile(`^Because (.+?), we can conclude`)

// rules in order of preference: the first rule matching any line decides the cause and the line.
// Specific rules come before the general ones of the same cause, and dependency and disk failures
// before the transport failures that can appear beside them.
var rules = []rule{
	{launchevents.CauseDiskFull, regexp.MustCompile(`(?i)No space left on device|os error 28\b`), keepTail},

	// Resolution and build failures.
	{launchevents.CauseDependencyUnresolvable,
		regexp.MustCompile(`(\S+ was not found in the (?:package registry|provided package locations))`), clause},
	{launchevents.CauseDependencyUnresolvable, regexp.MustCompile(`(there is no version of \S+)`), clause},
	{launchevents.CauseDependencyUnresolvable,
		regexp.MustCompile(`(\S+ has no wheels with a matching [^,(]*?tag(?: \([^)]*\))?)`), clause},
	{launchevents.CauseDependencyUnresolvable,
		regexp.MustCompile(`(\S+ has no (?:usable|compatible) wheels?[^,]*)`), clause},
	// The index served a file other than the one the app is locked to.
	{launchevents.CausePackageMismatch, regexp.MustCompile("^(Hash mismatch for `[^`]+`)"), clause},
	{launchevents.CauseDependencyUnresolvable,
		regexp.MustCompile("^(Failed to (?:download and )?build `[^`]+`)"), clause},
	{launchevents.CauseDependencyUnresolvable, becausePattern, because},
	{launchevents.CauseDependencyUnresolvable, regexp.MustCompile(`^No solution found when resolving`), nil},

	// Index answered with an error that a later attempt may not get.
	{launchevents.CauseServiceError,
		regexp.MustCompile(`HTTP status (?:server|client) error \((?:429|5\d\d)\b[^)]*\)`), nil},

	// The index did not answer in time.
	{launchevents.CauseTimeout, regexp.MustCompile(`(?i)operation timed out|\btimed out\b|network timeout`), nil},

	// The index could not be reached. The reason beats the generic "error sending request".
	{launchevents.CauseNetwork, regexp.MustCompile(`(?i)failed to lookup address|dns error`), nil},
	{launchevents.CauseNetwork,
		regexp.MustCompile(`(?i)connection refused|connection reset|network is unreachable|no route to host`), nil},
	{launchevents.CauseNetwork, regexp.MustCompile(`(?i)error sending request`), nil},
}

// Classify reads uv's output (typically the tail of its stderr) and returns the cause it shows and
// the line naming the problem.
func Classify(output string) Result {
	lines := logicalLines(output)
	for _, r := range rules {
		for i, line := range lines {
			m := r.pattern.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			text := line
			if r.extract != nil {
				if part := strings.TrimSpace(r.extract(line, m)); part != "" {
					text = part
				}
			}
			// "dns error" alone says little; the line after it gives the lookup's reason.
			if r.cause == launchevents.CauseNetwork && strings.EqualFold(text, "dns error") && i+1 < len(lines) {
				text = text + ": " + lines[i+1]
			}
			return Result{Cause: r.cause, Line: shorten(text)}
		}
	}
	return Result{Cause: launchevents.CauseUnknown}
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// markers start a new message in uv's output; uv's own decorations among them are trimmed.
var markers = []string{"×", "├─▶", "╰─▶", "│", "error:", "Caused by:", "warning:", "hint:", "help:"}

// decorations are the markers trimmed from a line.
var decorations = []string{"×", "├─▶", "╰─▶", "│", "error:", "Caused by:"}

// logicalLines splits uv's output into messages. uv wraps a resolver explanation at 80 columns and
// indents the continuation, so an indented line that starts no new message is joined to the one
// before it; a blank line ends a message.
func logicalLines(output string) []string {
	output = ansiPattern.ReplaceAllString(output, "")
	output = strings.ReplaceAll(output, "\r\n", "\n")
	var lines []string
	joinable := false
	for _, raw := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			joinable = false
			continue
		}
		marker := startsWithMarker(trimmed)
		indented := raw[0] == ' ' || raw[0] == '\t'
		if joinable && indented && !marker {
			lines[len(lines)-1] += " " + trimmed
			continue
		}
		lines = append(lines, undecorate(trimmed))
		joinable = true
	}
	return lines
}

func startsWithMarker(line string) bool {
	for _, m := range markers {
		if strings.HasPrefix(line, m) {
			return true
		}
	}
	return false
}

// undecorate trims uv's leading decorations, repeatedly ("error: × ..." happens).
func undecorate(line string) string {
	for {
		before := line
		for _, d := range decorations {
			line = strings.TrimSpace(strings.TrimPrefix(line, d))
		}
		if line == before {
			return line
		}
	}
}

// shorten keeps line under MaxLine characters.
func shorten(line string) string {
	if utf8.RuneCountInString(line) <= MaxLine {
		return line
	}
	runes := []rune(line)
	return string(runes[:MaxLine-1]) + "…"
}
