package control

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// The server's intake (agent-state-authority.md, "Several servers, leader-only"): only the leader
// consumes, one agent's commands apply in queue order, and a request leaves the queue only after
// the write it causes has committed.

func spawnCommand(t *testing.T, guildID, agentID, requestID string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"command": "spawn", "payload": protocol.SpawnRequest{
		RequestID: requestID, GuildID: guildID, AgentSpec: protocol.AgentSpec{ID: agentID},
	}})
	require.NoError(t, err)
	return b
}

func stopCommand(t *testing.T, guildID, agentID, requestID string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"command": "stop", "payload": protocol.StopRequest{
		RequestID: requestID, GuildID: guildID, AgentID: agentID,
	}})
	require.NoError(t, err)
	return b
}

type intakeTransport interface {
	ControlTransport
	IntakeTransport
}

func intakeTransports(t *testing.T) map[string]intakeTransport {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	natsT, err := NewNATSControlTransport(newTestNATSConn(t))
	require.NoError(t, err)
	t.Cleanup(natsT.Close)
	return map[string]intakeTransport{"redis": NewRedisControlTransport(rdb), "nats": natsT}
}

func runIntake(t *testing.T, l *IntakeListener) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestIntake_OnlyTheLeaderConsumes(t *testing.T) {
	for name, tr := range intakeTransports(t) {
		t.Run(name, func(t *testing.T) {
			var leader atomic.Bool
			got := make(chan string, 4)
			l := NewIntakeListener(tr, ControlQueueRequestKey, "replica-1")
			l.Active = leader.Load
			l.OnSpawn = func(_ context.Context, req *protocol.SpawnRequest) error {
				got <- req.RequestID
				return nil
			}
			runIntake(t, l)
			require.NoError(t, tr.Push(context.Background(), ControlQueueRequestKey, spawnCommand(t, "g", "a", "s1")))
			select {
			case id := <-got:
				t.Fatalf("a follower consumed %s", id)
			case <-time.After(700 * time.Millisecond):
			}
			leader.Store(true)
			select {
			case id := <-got:
				assert.Equal(t, "s1", id)
			case <-time.After(5 * time.Second):
				t.Fatal("the leader did not consume")
			}
		})
	}
}

// A request whose write is refused stays in the queue and is applied again.
func TestIntake_ARefusedWriteIsRedelivered(t *testing.T) {
	for name, tr := range intakeTransports(t) {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			done := make(chan struct{})
			l := NewIntakeListener(tr, ControlQueueRequestKey, "replica-1")
			l.redeliverDelay = 10 * time.Millisecond
			l.OnSpawn = func(_ context.Context, req *protocol.SpawnRequest) error {
				if calls.Add(1) == 1 {
					return errors.New("not the leader")
				}
				close(done)
				return nil
			}
			runIntake(t, l)
			require.NoError(t, tr.Push(context.Background(), ControlQueueRequestKey, spawnCommand(t, "g", "a", "s1")))
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the refused request was not redelivered")
			}
			time.Sleep(300 * time.Millisecond)
			assert.Equal(t, int32(2), calls.Load(), "applied again once, then acked")
		})
	}
}

// Retry's stop and spawn for one agent apply in queue order; other agents don't wait.
func TestIntake_OneAgentsCommandsApplyInQueueOrder(t *testing.T) {
	for name, tr := range intakeTransports(t) {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var order []string
			release := make(chan struct{})
			otherDone := make(chan struct{})
			l := NewIntakeListener(tr, ControlQueueRequestKey, "replica-1")
			l.OnStop = func(_ context.Context, req *protocol.StopRequest) error {
				<-release // the stop's write is slow
				mu.Lock()
				order = append(order, "stop:"+req.AgentID)
				mu.Unlock()
				return nil
			}
			l.OnSpawn = func(_ context.Context, req *protocol.SpawnRequest) error {
				mu.Lock()
				order = append(order, "spawn:"+req.AgentSpec.ID)
				mu.Unlock()
				if req.AgentSpec.ID == "other" {
					close(otherDone)
				}
				return nil
			}
			runIntake(t, l)
			ctx := context.Background()
			require.NoError(t, tr.Push(ctx, ControlQueueRequestKey, stopCommand(t, "g", "a", "st1")))
			require.NoError(t, tr.Push(ctx, ControlQueueRequestKey, spawnCommand(t, "g", "a", "s1")))
			require.NoError(t, tr.Push(ctx, ControlQueueRequestKey, spawnCommand(t, "g", "other", "s2")))
			select {
			case <-otherDone:
			case <-time.After(5 * time.Second):
				t.Fatal("another agent waited on a slow one")
			}
			close(release)
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(order) == 3
			}, 5*time.Second, 10*time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"spawn:other", "stop:a", "spawn:a"}, order)
		})
	}
}

// A new leader moves every replica's unfinished requests back to the queue's head, in order.
func TestIntake_RecoverReturnsAnotherReplicasRequests(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()
	tr := NewRedisControlTransport(rdb)
	ctx := context.Background()
	for _, id := range []string{"s1", "s2", "s3"} {
		require.NoError(t, tr.Push(ctx, ControlQueueRequestKey, spawnCommand(t, "g", "a", id)))
	}
	// A deposed replica took s1 and s2 and died before its writes committed.
	for i := 0; i < 2; i++ {
		d, err := tr.Take(ctx, ControlQueueRequestKey, "replica-dead", time.Second)
		require.NoError(t, err)
		require.NotNil(t, d)
	}
	require.NoError(t, tr.Recover(ctx, ControlQueueRequestKey))
	var ids []string
	for i := 0; i < 3; i++ {
		d, err := tr.Take(ctx, ControlQueueRequestKey, "replica-2", time.Second)
		require.NoError(t, err)
		require.NotNil(t, d)
		var w struct {
			Payload protocol.SpawnRequest `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(d.Data, &w))
		ids = append(ids, w.Payload.RequestID)
		require.NoError(t, d.Ack(ctx))
	}
	assert.Equal(t, []string{"s1", "s2", "s3"}, ids)
	n, err := rdb.Exists(ctx, "forge:control:processing:replica-dead", "forge:control:processing:replica-2").Result()
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is left in a processing list")
}

// scriptedIntake hands out the requests it is given, records redeliveries in order, and puts a
// redelivered request back at the head.
type scriptedIntake struct {
	mu    sync.Mutex
	queue [][]byte
}

func (s *scriptedIntake) push(data []byte) {
	s.mu.Lock()
	s.queue = append(s.queue, data)
	s.mu.Unlock()
}

func (s *scriptedIntake) Take(ctx context.Context, _, _ string, timeout time.Duration) (*Delivery, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		s.mu.Lock()
		if len(s.queue) > 0 {
			data := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return &Delivery{
				Data: data,
				Ack:  func(context.Context) error { return nil },
				Redeliver: func(context.Context) error {
					s.mu.Lock()
					s.queue = append([][]byte{data}, s.queue...)
					s.mu.Unlock()
					return nil
				},
			}, nil
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	return nil, nil
}

func (s *scriptedIntake) Recover(context.Context, string) error { return nil }

// A request taken while the agent's refused requests wait to be sent back goes back behind them,
// so the agent's order holds across a redelivery: a stop is never applied before its spawn (B17).
func TestIntake_ARequestTakenDuringARedeliveryKeepsItsPlace(t *testing.T) {
	tr := &scriptedIntake{}
	var mu sync.Mutex
	var order []string
	refused := make(chan struct{})
	var refusedOnce sync.Once
	l := NewIntakeListener(tr, ControlQueueRequestKey, "replica-1")
	l.redeliverDelay = 300 * time.Millisecond
	l.OnSpawn = func(_ context.Context, req *protocol.SpawnRequest) error {
		first := false
		refusedOnce.Do(func() { first = true; close(refused) })
		if first {
			return errors.New("write refused")
		}
		mu.Lock()
		order = append(order, "spawn")
		mu.Unlock()
		return nil
	}
	l.OnStop = func(_ context.Context, req *protocol.StopRequest) error {
		mu.Lock()
		order = append(order, "stop")
		mu.Unlock()
		return nil
	}
	tr.push(spawnCommand(t, "g", "a", "s1"))
	runIntake(t, l)
	<-refused
	tr.push(stopCommand(t, "g", "a", "st1")) // taken during the redelivery delay

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 2
	}, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"spawn", "stop"}, order)
}
