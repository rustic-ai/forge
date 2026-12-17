package uvfailure

import (
	"fmt"
	"strings"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// The stages a failure's message starts with (launch-verdicts-and-agent-status.md, "Messages").
const (
	StagePackages = "Installing packages: "
	StagePython   = "Installing Python: "
)

// Error is a failed uv run, classified: its cause and the line naming the problem. Its text is
// the run's error and its output's tail, as before, so logs and the infra event keep the full
// output.
type Error struct {
	Err    error
	Detail string // the output's tail, as written into the error's text
	// Output is uv's whole output, scrubbed as the detail is: the launch's log keeps it.
	Output string
	Result Result
}

// New classifies a failed uv run from its raw output. detail is what the error's text carries
// (the caller's trimmed and scrubbed tail); clean scrubs the extracted line the same way.
func New(err error, output, detail string, clean func(string) string) error {
	if err == nil {
		return nil
	}
	result := Classify(output)
	if clean != nil && result.Line != "" {
		result.Line = clean(result.Line)
	}
	if clean != nil {
		output = clean(output)
	}
	return &Error{Err: err, Detail: detail, Output: output, Result: result}
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%v: %s", e.Err, e.Detail)
}

func (e *Error) Unwrap() error { return e.Err }

// LaunchCause is the failure's cause; unknown when no pattern matched.
func (e *Error) LaunchCause() launchevents.Cause { return e.Result.Cause }

// FailureLine is the message a launch failure is reported with: the stage and the line naming the
// problem, or "" when nothing named it.
func (e *Error) FailureLine(stage string) string {
	if e.Result.Line == "" {
		return ""
	}
	return stage + e.Result.Line
}

// Message is FailureLine, or when nothing named the problem, the stage and the output's last line.
func (e *Error) Message(stage string) string {
	if line := e.FailureLine(stage); line != "" {
		return line
	}
	if last := lastLine(e.Output); last != "" {
		return stage + shorten(last)
	}
	if last := lastLine(e.Detail); last != "" {
		return stage + shorten(last)
	}
	return stage + e.Err.Error()
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(ansiPattern.ReplaceAllString(text, "")), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := undecorate(strings.TrimSpace(lines[i])); line != "" {
			return line
		}
	}
	return ""
}
