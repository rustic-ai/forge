package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/logstore"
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
	failure.Message = launchevents.CutMessage(agentlog.ScrubOnNode(failure.Message))
	failure.Terminal = launchevents.Verdict(launchevents.Reason(failure.Reason), launchevents.Cause(failure.Cause))
	return failure
}

// preparationOutcomeWait bounds writing a unit's outcome to the log store.
const preparationOutcomeWait = 10 * time.Second

// writePreparationOutcome writes a preparation attempt's output and outcome to the log store, at
// preparations/{preparation_id}/{node_id}/{unit}.log, replacing an earlier attempt's: the tool's
// whole output, scrubbed, then a line with the outcome. The server reads a failed unit's lines from
// it; the cap on lines applies to the node's answer, not to the file.
func (h *ControlQueueHandler) writePreparationOutcome(ctx context.Context, req *protocol.PrepareRuntimeRequest, cached bool, err error) {
	if h.logStore == nil || req.PreparationID == "" || req.Unit == "" {
		return
	}
	key, keyErr := logstore.PreparationKey(req.PreparationID, h.nodeID, req.Unit)
	if keyErr != nil {
		slog.Warn("Not writing a preparation unit's outcome", "preparation_id", req.PreparationID, "unit", req.Unit, "error", keyErr)
		return
	}
	var lines []string
	switch {
	case err == nil && cached:
		lines = []string{"Prepared: already cached on this machine"}
	case err == nil:
		lines = []string{"Prepared"}
	default:
		failure := prepareFailure(req.Kind, err)
		lines = scrubbedOutput(failureOutput(err))
		outcome := "Failed"
		if failure.Cause != "" {
			outcome += " (" + failure.Cause + ")"
		}
		lines = append(lines, outcome+": "+failure.Message)
	}
	writeCtx, cancel := context.WithTimeout(ctx, preparationOutcomeWait)
	defer cancel()
	if writeErr := h.logStore.WriteText(writeCtx, key, lines); writeErr != nil {
		slog.Warn("Could not write a preparation unit's outcome to the log store", "key", key, "error", writeErr)
	}
}

// failureOutput is a failed preparation's tool output, or the error's text when it has none.
func failureOutput(err error) string {
	var uvErr *uvfailure.Error
	if errors.As(err, &uvErr) {
		if strings.TrimSpace(uvErr.Output) != "" {
			return uvErr.Output
		}
		return uvErr.Detail
	}
	return err.Error()
}

// scrubbedOutput splits text into its lines, scrubbed of secrets, all of them, with the node's
// folders named.
func scrubbedOutput(text string) []string {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = agentlog.ScrubOnNode(line)
	}
	return lines
}

// scrubbedLines splits text into its lines, scrubbed of secrets and capped, the newest kept.
func scrubbedLines(text string) []string {
	lines := scrubbedOutput(text)
	if lines == nil {
		return nil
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
