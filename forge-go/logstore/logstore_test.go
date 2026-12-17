package logstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"
)

func memStore(t *testing.T) *Store {
	t.Helper()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { _ = bucket.Close() })
	return New(bucket, "mem://logs")
}

func writeLines(t *testing.T, st *Store, org, guild, agent, launch string, at time.Time, texts ...string) {
	t.Helper()
	prefix, err := LaunchPrefix(org, guild, agent, launch)
	require.NoError(t, err)
	var lines []Line
	for i, text := range texts {
		lines = append(lines, Line{At: at.Add(time.Duration(i) * time.Millisecond), Source: "agent_stdout", Text: text})
	}
	_, err = st.WriteSegment(context.Background(), prefix+SegmentName(at.UnixNano()), lines)
	require.NoError(t, err)
}

func TestReadLaunch_NewestLinesLast(t *testing.T) {
	st := memStore(t)
	t0 := time.Now().UTC()
	writeLines(t, st, "o", "g", "a", "L1", t0, "one", "two")
	writeLines(t, st, "o", "g", "a", "L1", t0.Add(time.Second), "three", "four")
	writeLines(t, st, "o", "g", "a", "L1", t0.Add(2*time.Second), "five")

	lines, dropped, more, found, err := st.ReadLaunch(context.Background(), "o", "g", "a", "L1", 2)
	require.NoError(t, err)
	assert.True(t, found)
	require.Len(t, lines, 2)
	assert.Equal(t, "four", lines[0].Text)
	assert.Equal(t, "five", lines[1].Text)
	assert.Equal(t, 1, dropped)
	assert.True(t, more, "the oldest segment wasn't read")

	lines, _, _, _, err = st.ReadLaunch(context.Background(), "o", "g", "a", "L1", 0)
	require.NoError(t, err)
	assert.Len(t, lines, 5)

	_, _, _, found, err = st.ReadLaunch(context.Background(), "o", "g", "a", "L2", 10)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestLatestLaunch_IsTheNewestWithSegments(t *testing.T) {
	st := memStore(t)
	t0 := time.Now().UTC()
	writeLines(t, st, "o", "g", "a", "01AAA", t0, "old")
	writeLines(t, st, "o", "g", "a", "01BBB", t0, "new")
	writeLines(t, st, "o", "g", "other", "01CCC", t0, "another agent")
	latest, err := st.LatestLaunch(context.Background(), "o", "g", "a")
	require.NoError(t, err)
	assert.Equal(t, "01BBB", latest)
	latest, err = st.LatestLaunch(context.Background(), "o", "g", "nobody")
	require.NoError(t, err)
	assert.Equal(t, "", latest)
}

// The sweep removes a launch's segments and a preparation's files 7 days after they were last
// written, and keeps a launch a node still runs.
func TestSweep_RemovesWhatIsPastRetention(t *testing.T) {
	st := memStore(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	writeLines(t, st, "o", "g", "a", "ended", t0, "x")
	writeLines(t, st, "o", "g", "a", "running", t0, "y")
	key, err := PreparationKey("prep_1", "node-1", "python_runtime")
	require.NoError(t, err)
	require.NoError(t, st.WriteText(ctx, key, []string{"Prepared"}))

	removed, err := st.Sweep(ctx, t0.Add(Retention-time.Hour), Retention, nil)
	require.NoError(t, err)
	assert.Zero(t, removed, "within retention")

	removed, err = st.Sweep(ctx, t0.Add(Retention+time.Hour), Retention, func(ref LaunchRef) bool {
		return ref.LaunchID == "running" && ref.GuildID == "g" && ref.AgentID == "a" && ref.OrgID == "o"
	})
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	_, _, _, found, _ := st.ReadLaunch(ctx, "o", "g", "a", "ended", 10)
	assert.False(t, found)
	_, _, _, found, _ = st.ReadLaunch(ctx, "o", "g", "a", "running", 10)
	assert.True(t, found, "a node still runs it")
	_, found, _ = st.ReadText(ctx, key)
	assert.False(t, found)
}

func TestKeys_RefuseNamesThatEscapeTheirFolder(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		_, err := LaunchPrefix("o", "g", bad, "L")
		assert.ErrorIs(t, err, ErrInvalidName, "%q", bad)
	}
	prefix, err := LaunchPrefix("o", "g", "g#manager_agent", "L")
	require.NoError(t, err)
	assert.Equal(t, "agents/o/g/g#manager_agent/L/", prefix)
	assert.Equal(t, "00000000000000000042.log", SegmentName(42))
	seq, ok := SegmentSeq(prefix + SegmentName(42))
	assert.True(t, ok)
	assert.Equal(t, int64(42), seq)
}

// A folder named by a path or a file:// URL is opened through the filesystem package, and two
// handles on it share what is written.
func TestOpen_AFolder(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	writer, err := Open(ctx, dir)
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()
	reader, err := Open(ctx, "file://"+filepath.ToSlash(dir))
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	assert.Equal(t, writer.Location(), reader.Location())
	assert.Equal(t, "file://"+filepath.ToSlash(dir), reader.Location())

	writeLines(t, writer, "o", "g", "a", "L1", time.Now(), "hello")
	lines, _, _, found, err := reader.ReadLaunch(ctx, "o", "g", "a", "L1", 10)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "hello", lines[0].Text)
	latest, err := reader.LatestLaunch(ctx, "o", "g", "a")
	require.NoError(t, err)
	assert.Equal(t, "L1", latest)
}

func TestConfiguredLocation(t *testing.T) {
	t.Setenv(EnvLocation, "s3://bucket/forge-logs?region=eu-west-1")
	assert.Equal(t, "s3://bucket/forge-logs?region=eu-west-1", ConfiguredLocation())
	t.Setenv(EnvLocation, "")
	assert.Equal(t, "logs", filepath.Base(ConfiguredLocation()), "logs/ under the Forge home")
}
