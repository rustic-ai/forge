package launchevents

import (
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewLaunchIDIsASortableULID(t *testing.T) {
	ulid := regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	first := NewLaunchID()
	time.Sleep(2 * time.Millisecond)
	second := NewLaunchID()
	assert.Regexp(t, ulid, first)
	assert.Regexp(t, ulid, second)
	assert.Less(t, first, second, "a later launch sorts after an earlier one")
}

func TestFailedFollowsTheReasonsTerminality(t *testing.T) {
	assert.True(t, Failed("g", "a", "L", ReasonCredentialMissing, "x").Terminal)
	assert.False(t, Failed("g", "a", "L", ReasonDependencyInstall, "x").Terminal)
	long := Failed("g", "a", "L", ReasonExecFailed, string(make([]byte, 900)))
	assert.Len(t, long.Message, 500)
}

func TestEventJSONHasEveryCoreField(t *testing.T) {
	raw, err := json.Marshal(Progress("g", "a", "L", PhasePreparing, "pulling image"))
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	for _, key := range []string{"guild_id", "agent_id", "launch_id", "phase", "reason", "terminal",
		"message", "attempt", "max_attempts", "next_retry_at", "detail", "at", "source"} {
		assert.Contains(t, fields, key)
	}
	assert.Nil(t, fields["reason"])
}

func TestLegacyReasonsMapOntoCoreReasons(t *testing.T) {
	assert.Equal(t, ReasonCredentialMissing, MapLegacyReason("credential_missing"))
	assert.Equal(t, ReasonDependencyInstall, MapLegacyReason("dependency_prep_failed"))
	assert.Equal(t, ReasonInternalError, MapLegacyReason("something_new"))
	for _, r := range AllReasons {
		assert.True(t, IsKnown(r))
	}
}

func TestPublishingWithoutABackendIsANoOp(t *testing.T) {
	var nilPublisher *Publisher
	assert.NoError(t, nilPublisher.Publish(t.Context(), Failed("g", "a", "L", ReasonCrashed, "")))
	p, err := NewPublisher(nil)
	require.NoError(t, err)
	assert.NoError(t, p.Publish(t.Context(), Failed("g", "a", "L", ReasonCrashed, "")))
}
