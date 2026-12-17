package agentlog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"

	"github.com/rustic-ai/forge/forge-go/logstore"
)

func memStore(t *testing.T) *logstore.Store {
	t.Helper()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { _ = bucket.Close() })
	return logstore.New(bucket, "mem://logs")
}

func readAll(t *testing.T, st *logstore.Store, k Key) []logstore.Line {
	t.Helper()
	lines, _, _, _, err := st.ReadLaunch(context.Background(), "org", k.GuildID, k.AgentID, k.LaunchID, 0)
	require.NoError(t, err)
	return lines
}

// A launch's new lines are written as a segment per flush, and its last lines at its end; a secret
// the node injected, or one the agent printed, never reaches the store.
func TestShipper_WritesSegmentsScrubbed(t *testing.T) {
	st := memStore(t)
	b := NewBook()
	s := &Shipper{Book: b, Store: st, NodeID: "node-1"}
	k := key("L1")
	b.SetOrganization(k, "org")
	b.SetSecrets(k, SecretValues([]string{"INJECTED=forge-injected-secret-value"}))
	b.Append(k, SourceStdout, "using forge-injected-secret-value")
	b.Append(k, SourceStderr, "OPENAI_API_KEY=sk-proj-abcdef1234567890")
	s.Flush(context.Background())
	s.Flush(context.Background()) // nothing new: no segment
	b.Append(k, SourceStdout, "last words")
	b.End(k)
	s.Flush(context.Background())

	prefix, _ := logstore.LaunchPrefix("org", "g", "a", "L1")
	segments, err := st.Segments(context.Background(), prefix)
	require.NoError(t, err)
	assert.Len(t, segments, 2)
	lines := readAll(t, st, k)
	require.Len(t, lines, 3)
	assert.Equal(t, "using <secret>", lines[0].Text)
	assert.Equal(t, "OPENAI_API_KEY=<secret>", lines[1].Text)
	assert.Equal(t, "last words", lines[2].Text)
	assert.Equal(t, "node-1", lines[2].NodeID)
	for _, obj := range segments {
		data, found, err := st.ReadText(context.Background(), obj.Key)
		require.NoError(t, err)
		require.True(t, found)
		joined := strings.Join(data, "\n")
		assert.NotContains(t, joined, "forge-injected-secret-value")
		assert.NotContains(t, joined, "sk-proj-abcdef1234567890")
	}
}

// Past its cap a launch keeps its newest segments, those an earlier attempt on another node wrote
// included in the count.
func TestShipper_KeepsTheNewestSegmentsPastTheCap(t *testing.T) {
	st := memStore(t)
	k := key("L1")
	other := &Shipper{Book: NewBook(), Store: st, NodeID: "node-0"}
	other.Book.SetOrganization(k, "org")
	other.Book.Append(k, SourceStdout, "first attempt "+strings.Repeat("x", 100))
	other.Flush(context.Background())

	b := NewBook()
	s := &Shipper{Book: b, Store: st, NodeID: "node-1", MaxBytes: 600}
	b.SetOrganization(k, "org")
	for i := 0; i < 8; i++ {
		b.Append(k, SourceStdout, fmt.Sprintf("line %d %s", i, strings.Repeat("y", 100)))
		s.Flush(context.Background())
	}
	prefix, _ := logstore.LaunchPrefix("org", "g", "a", "L1")
	segments, err := st.Segments(context.Background(), prefix)
	require.NoError(t, err)
	var total int64
	for _, obj := range segments {
		total += obj.Size
	}
	assert.LessOrEqual(t, total, int64(600))
	lines := readAll(t, st, k)
	require.NotEmpty(t, lines)
	assert.Contains(t, lines[len(lines)-1].Text, "line 7", "the newest is kept")
	assert.NotContains(t, lines[0].Text, "first attempt", "the oldest went first")
}

// Lines the buffer couldn't keep are said so in the store.
func TestShipper_SaysWhenLinesWereLost(t *testing.T) {
	st := memStore(t)
	b := NewBook()
	k := key("L1")
	b.SetOrganization(k, "org")
	for i := 0; i < Capacity+3; i++ {
		b.Append(k, SourceStdout, fmt.Sprintf("line %d", i))
	}
	(&Shipper{Book: b, Store: st, NodeID: "n"}).Flush(context.Background())
	lines := readAll(t, st, k)
	require.Len(t, lines, Capacity+1)
	assert.Equal(t, "3 lines were not kept: the agent wrote them faster than they could be stored", lines[0].Text)
}

// Run writes at once when a launch ends, and what is left when it stops.
func TestShipper_RunWritesAtALaunchsEnd(t *testing.T) {
	st := memStore(t)
	b := NewBook()
	k := key("L1")
	b.SetOrganization(k, "org")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Shipper{Book: b, Store: st, NodeID: "n", Every: time.Hour}).Run(ctx)
	}()
	b.Append(k, SourceForge, "launch failed")
	b.End(k)
	require.Eventually(t, func() bool { return len(readAll(t, st, k)) == 1 }, 5*time.Second, 10*time.Millisecond)
	k2 := key("L2")
	b.SetOrganization(k2, "org")
	b.Append(k2, SourceStdout, "still running")
	cancel()
	<-done
	assert.Len(t, readAll(t, st, k2), 1, "written when the node stops")
}
