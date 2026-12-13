package agentlog

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The node's scrubber and Studio's (rustic-ui src/chat-failure-report.ts) pass the same vectors;
// the expected outputs were produced by Studio's scrubSecrets, and rustic-ui tests a copy of this
// file against it.
func TestScrub_MatchesStudiosVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/scrub_vectors.json")
	require.NoError(t, err)
	var vectors []struct {
		Input    string `json:"input"`
		Expected string `json:"expected"`
	}
	require.NoError(t, json.Unmarshal(data, &vectors))
	require.NotEmpty(t, vectors)
	for _, v := range vectors {
		assert.Equal(t, v.Expected, Scrub(v.Input), "input %q", v.Input)
	}
}

func key(launch string) Key { return Key{GuildID: "g", AgentID: "a", LaunchID: launch} }

func TestBook_KeepsTheNewestLinesOfALaunch(t *testing.T) {
	b := NewBook()
	for i := 0; i < Capacity+20; i++ {
		b.Append(key("L1"), SourceStdout, fmt.Sprintf("line %d", i))
	}
	r, found := b.Lines(key("L1"), 0)
	require.True(t, found)
	require.Len(t, r.Lines, Capacity)
	assert.Equal(t, "line 20", r.Lines[0].Text)
	assert.Equal(t, 20, r.Dropped)

	r, _ = b.Lines(key("L1"), 5)
	require.Len(t, r.Lines, 5)
	assert.Equal(t, fmt.Sprintf("line %d", Capacity+19), r.Lines[4].Text, "newest last")
	assert.Equal(t, Capacity+15, r.Dropped)
}

func TestBook_RemovesInjectedSecretsAndSecretLikeStrings(t *testing.T) {
	b := NewBook()
	b.SetSecrets(key("L1"), SecretValues([]string{"MY_VALUE=plain-but-injected-value", "FORGE_LAUNCH_MANIFEST=manifest.json", "SHORT=1"}))
	b.Append(key("L1"), SourceStderr, "using plain-but-injected-value and manifest.json with 1")
	b.Append(key("L1"), SourceStderr, "OPENAI_API_KEY=sk-proj-abcdef1234567890")
	r, _ := b.Lines(key("L1"), 0)
	assert.Equal(t, "using <secret> and manifest.json with 1", r.Lines[0].Text, "a setting is not removed")
	assert.Equal(t, "OPENAI_API_KEY=<secret>", r.Lines[1].Text)
}

func TestBook_WithoutALaunchIDAnswersForTheAgentsLatestLaunch(t *testing.T) {
	b := NewBook()
	now := time.Now()
	b.now = func() time.Time { return now }
	b.Append(key("L1"), SourceStdout, "old")
	now = now.Add(time.Second)
	b.Append(key("L2"), SourceStdout, "new")
	r, found := b.Lines(Key{GuildID: "g", AgentID: "a"}, 0)
	require.True(t, found)
	assert.Equal(t, "L2", r.LaunchID)
	_, found = b.Lines(Key{GuildID: "g", AgentID: "other"}, 0)
	assert.False(t, found, "another agent's lines are not returned")
	_, found = b.Lines(Key{GuildID: "other", AgentID: "a", LaunchID: "L1"}, 0)
	assert.False(t, found, "another guild's lines are not returned")
}

func TestBook_KeepsAnEndedLaunchForItsRetention(t *testing.T) {
	b := NewBook()
	now := time.Now()
	b.now = func() time.Time { return now }
	b.Append(key("L1"), SourceStdout, "x")
	b.End(key("L1"))
	now = now.Add(Retention - time.Minute)
	r, found := b.Lines(key("L1"), 0)
	require.True(t, found)
	assert.True(t, r.Ended)
	now = now.Add(2 * time.Minute)
	_, found = b.Lines(key("L1"), 0)
	assert.False(t, found, "past retention")
}

func TestBook_AppendTextSplitsLines(t *testing.T) {
	b := NewBook()
	b.AppendText(key("L1"), SourceForge, "first\r\nsecond\n")
	r, _ := b.Lines(key("L1"), 0)
	require.Len(t, r.Lines, 2)
	assert.Equal(t, "second", r.Lines[1].Text)
}

// A launch's own ids are named, not scrubbed: a line keeps saying which chat and agent it is about.
func TestBook_NamesTheLaunchsOwnIDs(t *testing.T) {
	b := NewBook()
	guildID := "4f2c9a7e1b3d4c8e9f0a1b2c3d4e5f6a"
	k := Key{GuildID: guildID, AgentID: guildID + "#manager_agent", LaunchID: "L1"}
	b.SetSecrets(k, []string{guildID, "token-" + guildID + "-value"})
	b.Append(k, SourceForge, "starting "+guildID+"#manager_agent in "+guildID)
	b.Append(k, SourceForge, "agent abcdefghijklmnop1234567890ab of "+guildID+"x stays scrubbed")
	b.Append(k, SourceForge, "leaked token-"+guildID+"-value")
	r, _ := b.Lines(k, 0)
	require.Len(t, r.Lines, 3)
	assert.Equal(t, "starting <agent-id> in <chat-id>", r.Lines[0].Text)
	assert.Equal(t, "agent <secret> of <secret> stays scrubbed", r.Lines[1].Text, "only the launch's own ids, standing alone")
	assert.Equal(t, "leaked <secret>", r.Lines[2].Text, "a secret containing an id is still removed")

	short := Key{GuildID: "g", AgentID: "echo", LaunchID: "L2"}
	b.Append(short, SourceForge, "g says echo")
	r, _ = b.Lines(short, 0)
	assert.Equal(t, "g says echo", r.Lines[0].Text, "short ids are left alone")
}

// A node's own environment keeps its settings and paths; only variables named as secrets are removed.
func TestSecretEnvValues_TakesSecretNamesOnly(t *testing.T) {
	got := SecretEnvValues([]string{
		"UV_INDEX_PASSWORD=hunter2hunter2", "PYPI_TOKEN=pypi-abcdefgh", "FORGE_HOME=/var/lib/forge-home",
		"SHORT_TOKEN=abc", "API_KEY=0123456789",
	})
	assert.Equal(t, []string{"hunter2hunter2", "pypi-abcdefgh", "0123456789"}, got)
}
