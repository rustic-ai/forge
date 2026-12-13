package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// recordLater is a leader that reads the node's record only after a few asks, as a server just
// started reads the built-in node's first record.
type recordLater struct {
	mu    sync.Mutex
	asks  int
	ready int
}

func (r *recordLater) AgentRunState(string, string) scheduler.AgentRunState {
	return scheduler.AgentDown
}
func (r *recordLater) Stamp(string) (protocol.CommandStamp, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asks++
	if r.asks < r.ready {
		return protocol.CommandStamp{}, false
	}
	return protocol.CommandStamp{Token: 3, NodeIncarnation: "i1", NodeEpoch: 0}, true
}

// A prepare command waits for the node's first record, as a dispatch does, instead of failing the
// preparation of a server that has only just started.
func TestPrepareStamp_WaitsForTheNodesFirstRecord(t *testing.T) {
	stamp, err := waitForStamp(context.Background(), &recordLater{ready: 3}, "desktop-node", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "i1", stamp.NodeIncarnation)
}

// A node whose record never comes fails the preparation once the wait is over.
func TestPrepareStamp_GivesUpOnANodeWithNoRecord(t *testing.T) {
	_, err := waitForStamp(context.Background(), &recordLater{ready: 1 << 30}, "n9", 50*time.Millisecond)
	assert.ErrorContains(t, err, "no record of node n9")
}
