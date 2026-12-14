package agentlog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

// The node's scrubber and Studio's secret rules (rustic-ui src/chat-failure-report.ts,
// scrubSecretValues) pass the same vectors, and rustic-ui tests a copy of this file against them.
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

// The vectors exist twice, here and in rustic-ui (cypress/fixtures/scrubVectors.json). Both tests
// pin this hash, so a change to one copy fails until the other matches it.
const scrubVectorsSHA256 = "3fb2069b5f4a5c5a51c5927d6d8c8790d955b069255e8ee78d0bdaf124faf151"

func TestScrub_VectorsMatchStudiosCopy(t *testing.T) {
	data, err := os.ReadFile("testdata/scrub_vectors.json")
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	assert.Equal(t, scrubVectorsSHA256, hex.EncodeToString(sum[:]),
		"update rustic-ui cypress/fixtures/scrubVectors.json to match, and the hash in both tests")
}

func key(launch string) Key { return Key{GuildID: "g", AgentID: "a", LaunchID: launch} }

func texts(lines []Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

// The buffer keeps the newest unwritten lines and counts the ones it had to drop.
func TestBook_BuffersTheNewestUnwrittenLines(t *testing.T) {
	b := NewBook()
	b.SetOrganization(key("L1"), "org")
	for i := 0; i < Capacity+20; i++ {
		b.Append(key("L1"), SourceStdout, fmt.Sprintf("line %d", i))
	}
	batches := b.Take()
	require.Len(t, batches, 1)
	assert.Equal(t, "org", batches[0].OrgID)
	require.Len(t, batches[0].Lines, Capacity)
	assert.Equal(t, "line 20", batches[0].Lines[0].Text)
	assert.Equal(t, 20, batches[0].Lost)
	assert.Empty(t, b.Take(), "taken lines aren't taken again")
}

// Lines are held until the launch's organization is known, and an ended launch's buffer goes with
// its last batch.
func TestBook_TakeWaitsForTheOrganizationAndEndsWithTheLaunch(t *testing.T) {
	b := NewBook()
	b.Append(key("L1"), SourceStdout, "early")
	assert.Empty(t, b.Take(), "no organization yet")
	b.SetOrganization(key("L1"), "org")
	b.Append(key("L1"), SourceStdout, "later")
	b.End(key("L1"))
	select {
	case <-b.Ended():
	default:
		t.Fatal("ending a launch signals the shipper")
	}
	batches := b.Take()
	require.Len(t, batches, 1)
	assert.Equal(t, []string{"early", "later"}, texts(batches[0].Lines))
	assert.True(t, batches[0].Ended)
	assert.Nil(t, b.Peek(key("L1")), "the buffer went with the last batch")
}

// A batch that couldn't be written comes back ahead of the lines kept since.
func TestBook_ReturnKeepsTheOrder(t *testing.T) {
	b := NewBook()
	b.SetOrganization(key("L1"), "org")
	b.Append(key("L1"), SourceStdout, "one")
	batch := b.Take()[0]
	b.Append(key("L1"), SourceStdout, "two")
	b.Return(batch)
	assert.Equal(t, []string{"one", "two"}, texts(b.Peek(key("L1"))))
}

func TestBook_RemovesInjectedSecretsAndSecretLikeStrings(t *testing.T) {
	b := NewBook()
	b.SetSecrets(key("L1"), SecretValues([]string{"MY_VALUE=plain-but-injected-value", "FORGE_LAUNCH_MANIFEST=manifest.json", "SHORT=1"}))
	b.Append(key("L1"), SourceStderr, "using plain-but-injected-value and manifest.json with 1")
	b.Append(key("L1"), SourceStderr, "OPENAI_API_KEY=sk-proj-abcdef1234567890")
	lines := b.Peek(key("L1"))
	assert.Equal(t, "using <secret> and manifest.json with 1", lines[0].Text, "a setting is not removed")
	assert.Equal(t, "OPENAI_API_KEY=<secret>", lines[1].Text)
}

func TestBook_DropsAnEndedLaunchNobodyWritesAfterItsRetention(t *testing.T) {
	b := NewBook()
	now := time.Now()
	b.now = func() time.Time { return now }
	b.Append(key("L1"), SourceStdout, "x")
	b.End(key("L1"))
	now = now.Add(Retention + time.Minute)
	b.Append(key("L2"), SourceStdout, "y")
	assert.Nil(t, b.Peek(key("L1")), "past retention")
}

func TestBook_AppendTextSplitsLines(t *testing.T) {
	b := NewBook()
	b.AppendText(key("L1"), SourceForge, "first\r\nsecond\n")
	lines := b.Peek(key("L1"))
	require.Len(t, lines, 2)
	assert.Equal(t, "second", lines[1].Text)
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
	lines := b.Peek(k)
	require.Len(t, lines, 3)
	assert.Equal(t, "starting <agent-id> in <chat-id>", lines[0].Text)
	assert.Equal(t, "agent <secret> of <secret> stays scrubbed", lines[1].Text, "only the launch's own ids, standing alone")
	assert.Equal(t, "leaked <secret>", lines[2].Text, "a secret containing an id is still removed")

	short := Key{GuildID: "g", AgentID: "echo", LaunchID: "L2"}
	b.Append(short, SourceForge, "g says echo")
	assert.Equal(t, "g says echo", b.Peek(short)[0].Text, "short ids are left alone")
}

// '/' bounds an id: a chat id in a URL's path is named, and a secret value holding it there is
// still removed, since the value is named the same way.
func TestBook_NamesAnIDBetweenSlashes(t *testing.T) {
	b := NewBook()
	guildID := "dbbda34d-5a1e-4c2b-9f3d-7e6a1b2c3d4e"
	k := Key{GuildID: guildID, AgentID: guildID + "#manager_agent", LaunchID: "L1"}
	b.SetSecrets(k, []string{"tok/" + guildID + "/Zx9"})
	b.Append(k, SourceStdout, "POST http://127.0.0.1:9090/manager/guilds/"+guildID+"/lifecycle/heartbeat")
	b.Append(k, SourceStdout, "sent tok/"+guildID+"/Zx9 upstream")
	lines := b.Peek(k)
	require.Len(t, lines, 2)
	assert.Equal(t, "POST http://127.0.0.1:9090/manager/guilds/<chat-id>/lifecycle/heartbeat", lines[0].Text)
	assert.Equal(t, "sent <secret> upstream", lines[1].Text, "a secret containing the id is still removed")
}

// The node names its Forge home and an environment's folder, so a traceback keeps its path.
func TestBook_NamesTheForgeHomeAndEnvironmentFolders(t *testing.T) {
	home := "/Users/ana/Library/Application Support/Rustic Studio/forge"
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	b := NewBook()
	k := key("L1")
	b.SetSecrets(k, []string{home + "/envs/platform-0123456789abcdef0123456789abcdef"})
	b.Append(k, SourceStderr, `File "`+home+`/envs/9c1e4b7a2d3f4e5a6b7c8d9e0f1a2b3c/lib/python3.13/site-packages/rustic_ai/core/guild/agent.py", line 412`)
	b.Append(k, SourceStderr, "using "+home+"/envs/platform-0123456789abcdef0123456789abcdef/bin/python")
	b.Append(k, SourceStderr, "not "+home+"-old/envs/x")
	lines := b.Peek(k)
	require.Len(t, lines, 3)
	assert.Equal(t, `File "<forge-home>/envs/<env>/lib/python3.13/site-packages/rustic_ai/core/guild/agent.py", line 412`, lines[0].Text)
	assert.Equal(t, "using <forge-home>/envs/<env>/bin/python", lines[1].Text, "a path in the Forge home is no secret")
	assert.Equal(t, "not "+home+"-old/envs/x", lines[2].Text, "only the Forge home itself")
	assert.Equal(t, "uv failed in <forge-home>/envs/<env>", ScrubOnNode("uv failed in "+home+"/envs/9c1e4b7a2d3f4e5a6b7c8d9e0f1a2b3c"))
}

// A node's own environment keeps its settings and paths; only variables named as secrets are removed.
func TestSecretEnvValues_TakesSecretNamesOnly(t *testing.T) {
	got := SecretEnvValues([]string{
		"UV_INDEX_PASSWORD=hunter2hunter2", "PYPI_TOKEN=pypi-abcdefgh", "FORGE_HOME=/var/lib/forge-home",
		"SHORT_TOKEN=abc", "API_KEY=0123456789",
	})
	assert.Equal(t, []string{"hunter2hunter2", "pypi-abcdefgh", "0123456789"}, got)
}
