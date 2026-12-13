package control

import (
	"errors"
	"fmt"
	"strings"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

// prepareFailure classifies a failed preparation for the server (launch-preparation-failures.md,
// "From the node"): a uv failure keeps its cause and uv's output, an app version this machine has
// no copy of is forge_misconfigured, and anything else is unknown.
func prepareFailure(kind string, err error) *protocol.PrepareFailure {
	stage := uvfailure.StagePackages
	if kind == protocol.PrepareRuntimePython {
		stage = uvfailure.StagePython
	}
	failure := &protocol.PrepareFailure{Reason: string(launchevents.ReasonDependencyInstall)}
	var uvErr *uvfailure.Error
	var missingApp *registry.AppNotInstalledError
	var appFiles *lockedenv.AppFilesError
	switch {
	case errors.As(err, &missingApp):
		failure.Reason = string(launchevents.ReasonInternalError)
		failure.Cause = string(launchevents.CauseForgeMisconfigured)
		failure.Message = fmt.Sprintf("This machine has no copy of %s %s", missingApp.App, missingApp.Version)
	case errors.As(err, &appFiles):
		failure.Reason = string(launchevents.ReasonInternalError)
		failure.Cause = string(launchevents.CauseForgeMisconfigured)
		if errors.Is(err, lockedenv.ErrAppFilesMismatch) {
			failure.Message = fmt.Sprintf("This machine's copy of %s %s doesn't match the installed one", appFiles.App, appFiles.Version)
		} else {
			failure.Message = fmt.Sprintf("This machine has no copy of %s %s", appFiles.App, appFiles.Version)
		}
		failure.Lines = scrubbedLines(err.Error())
	case errors.As(err, &uvErr):
		failure.Cause = string(uvErr.LaunchCause())
		failure.Message = uvErr.Message(stage)
		output := uvErr.Output
		if strings.TrimSpace(output) == "" {
			output = uvErr.Detail
		}
		failure.Lines = scrubbedLines(output)
	default:
		failure.Cause = string(launchevents.CauseUnknown)
		failure.Lines = scrubbedLines(err.Error())
		failure.Message = lastOf(failure.Lines)
		if failure.Message == "" {
			failure.Message = stage + "failed"
		}
	}
	failure.Message = launchevents.CutMessage(agentlog.Scrub(failure.Message))
	failure.Terminal = launchevents.Verdict(launchevents.Reason(failure.Reason), launchevents.Cause(failure.Cause))
	return failure
}

// scrubbedLines splits text into its lines, scrubbed of secrets and capped, the newest kept.
func scrubbedLines(text string) []string {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = agentlog.Scrub(line)
	}
	return protocol.CapLines(lines, protocol.MaxPrepareLines, protocol.MaxPrepareLineBytes)
}

func lastOf(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
