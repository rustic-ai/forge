package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// dockerCause classifies an error from the Docker daemon or a registry
// (launch-verdicts-and-agent-status.md, "Images and containers"). image says the error came from
// resolving an image, where not found and refused are the image's; elsewhere an invalid request
// is the container's configuration.
func dockerCause(err error, image bool) launchevents.Cause {
	if err == nil {
		return ""
	}
	if client.IsErrConnectionFailed(err) {
		return launchevents.CauseRuntimeUnreachable
	}
	lower := strings.ToLower(err.Error())
	switch {
	case cerrdefs.IsDeadlineExceeded(err) || strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return launchevents.CauseTimeout
	case cerrdefs.IsResourceExhausted(err) || strings.Contains(lower, "toomanyrequests") || strings.Contains(lower, "too many requests"):
		return launchevents.CauseServiceError
	case strings.Contains(lower, "no space left on device"):
		return launchevents.CauseDiskFull
	}
	if image {
		switch {
		case cerrdefs.IsNotFound(err) || strings.Contains(lower, "manifest unknown") || strings.Contains(lower, "not found"):
			return launchevents.CauseImageNotFound
		case cerrdefs.IsUnauthorized(err) || cerrdefs.IsPermissionDenied(err) || strings.Contains(lower, "unauthorized") ||
			strings.Contains(lower, "denied"):
			return launchevents.CauseRegistryRefused
		case cerrdefs.IsUnavailable(err) || strings.Contains(lower, "service unavailable"):
			return launchevents.CauseServiceError
		}
		if c := launchevents.CauseForNetworkError(err); c == launchevents.CauseNetwork {
			return c
		}
		return launchevents.CauseUnknown
	}
	switch {
	case cerrdefs.IsInvalidArgument(err) || cerrdefs.IsConflict(err) || strings.Contains(lower, "invalid"):
		return launchevents.CauseInvalidContainerConfig
	case cerrdefs.IsUnavailable(err):
		return launchevents.CauseRuntimeUnreachable
	case cerrdefs.IsNotFound(err) && strings.Contains(lower, "image"):
		return launchevents.CauseImageNotFound
	}
	return launchevents.CauseUnknown
}

// pullStreamError reads a pull's progress stream to its end and returns the error the registry
// reported in it, if any: the daemon answers a pull with a stream, and a refused or missing image
// is a message in that stream, not the pull call's error.
func pullStreamError(stream io.Reader) error {
	dec := json.NewDecoder(stream)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("reading the pull's progress: %w", err)
		}
		if msg.ErrorDetail != nil && msg.ErrorDetail.Message != "" {
			return errors.New(msg.ErrorDetail.Message)
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}
