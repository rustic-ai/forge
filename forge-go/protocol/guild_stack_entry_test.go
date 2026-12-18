package protocol

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A message Forge decodes and encodes again keeps its origin guild stack's
// marks, its in_response_to and its thread (guild-dependencies.md, "Which
// messages are requests").
func TestMessageRoundTripsGuildStackReplyExpected(t *testing.T) {
	raw := `{"id":42,"format":"x.Request","payload":{},` +
		`"in_response_to":7,"thread":[3,7],` +
		`"origin_guild_stack":[` +
		`{"guild_id":"guild-a","saga_id":"saga-a","reply_expected":true},` +
		`{"guild_id":"guild-b","saga_id":"saga-b"}]}`
	var msg Message
	require.NoError(t, json.Unmarshal([]byte(raw), &msg))
	require.Len(t, msg.OriginGuildStack, 2)
	assert.True(t, msg.OriginGuildStack[0].ReplyExpected)
	assert.False(t, msg.OriginGuildStack[1].ReplyExpected)

	encoded, err := json.Marshal(msg)
	require.NoError(t, err)
	var again Message
	require.NoError(t, json.Unmarshal(encoded, &again))
	assert.Equal(t, msg.OriginGuildStack, again.OriginGuildStack)
	require.NotNil(t, again.InResponseTo)
	assert.Equal(t, uint64(7), *again.InResponseTo)
	assert.Equal(t, []uint64{3, 7}, again.Thread)

	var generic map[string]any
	require.NoError(t, json.Unmarshal(encoded, &generic))
	stack := generic["origin_guild_stack"].([]any)
	assert.Equal(t, true, stack[0].(map[string]any)["reply_expected"])
	_, written := stack[1].(map[string]any)["reply_expected"]
	assert.False(t, written, "an unmarked entry doesn't carry reply_expected, so an older core never sees it")
}
