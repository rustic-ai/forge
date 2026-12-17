package supervisor

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

func TestDockerCause(t *testing.T) {
	image := map[string]struct {
		err  error
		want launchevents.Cause
	}{
		"missing image":  {fmt.Errorf("pull: %w", cerrdefs.ErrNotFound), launchevents.CauseImageNotFound},
		"manifest":       {errors.New("manifest unknown: manifest unknown"), launchevents.CauseImageNotFound},
		"refused":        {fmt.Errorf("pull: %w", cerrdefs.ErrUnauthenticated), launchevents.CauseRegistryRefused},
		"denied":         {errors.New("pull access denied for x, repository does not exist or may require 'docker login'"), launchevents.CauseRegistryRefused},
		"rate limited":   {errors.New("toomanyrequests: You have reached your pull rate limit"), launchevents.CauseServiceError},
		"disk":           {errors.New("write /var/lib/docker/x: no space left on device"), launchevents.CauseDiskFull},
		"registry dns":   {errors.New("Get https://registry/v2/: dial tcp: lookup registry: no such host"), launchevents.CauseNetwork},
		"something else": {errors.New("odd"), launchevents.CauseUnknown},
	}
	for name, tc := range image {
		assert.Equal(t, tc.want, dockerCause(tc.err, true), name)
	}
	assert.Equal(t, launchevents.CauseInvalidContainerConfig, dockerCause(fmt.Errorf("create: %w", cerrdefs.ErrInvalidArgument), false))
	assert.Equal(t, launchevents.CauseUnknown, dockerCause(errors.New("odd"), false))
}

func TestPullStreamError(t *testing.T) {
	require.NoError(t, pullStreamError(strings.NewReader(`{"status":"Pulling"}`+"\n"+`{"status":"Done"}`)))
	err := pullStreamError(strings.NewReader(`{"status":"Pulling"}` + "\n" +
		`{"errorDetail":{"message":"manifest for x:1 not found: manifest unknown"},"error":"manifest for x:1 not found"}`))
	require.Error(t, err)
	assert.Equal(t, launchevents.CauseImageNotFound, dockerCause(err, true))
}
