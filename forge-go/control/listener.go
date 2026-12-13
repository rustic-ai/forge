package control

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

const (
	// ControlQueueRequestKey is the queue key for incoming control requests.
	ControlQueueRequestKey = "forge:control:requests"
)

// ControlMessageWrapper represents the raw JSON packet pushed to the queue.
type ControlMessageWrapper struct {
	Command string          `json:"command"`
	Payload json.RawMessage `json:"payload"`
	// Stamp is set on commands the leader sends a node; nil from an older leader.
	Stamp *protocol.CommandStamp `json:"stamp,omitempty"`
}

// ControlQueueListener listens for and dispatches incoming control requests.
type ControlQueueListener struct {
	transport        ControlTransport
	requestQueueKey  string
	stopCh           chan struct{}
	OnSpawn          func(ctx context.Context, req *protocol.SpawnRequest)
	OnStop           func(ctx context.Context, req *protocol.StopRequest)
	OnPrepareRuntime func(ctx context.Context, req *protocol.PrepareRuntimeRequest)
	OnLog            func(ctx context.Context, req *protocol.LogRequest)

	agents agentQueues[func()]
}

type acceptedKey struct{}

type stampKey struct{}

// withStamp carries a command's stamp to its handler.
func withStamp(ctx context.Context, stamp *protocol.CommandStamp) context.Context {
	if stamp == nil {
		return ctx
	}
	return context.WithValue(ctx, stampKey{}, stamp)
}

// stampOf is the stamp the command being handled carries; nil from an older leader.
func stampOf(ctx context.Context) *protocol.CommandStamp {
	stamp, _ := ctx.Value(stampKey{}).(*protocol.CommandStamp)
	return stamp
}

// agentQueues keeps each agent's pending commands in queue order, for one worker per agent.
type agentQueues[T any] struct {
	mu     sync.Mutex
	queues map[string][]T
}

// push appends item to key's queue and reports whether the queue was idle: the caller then starts
// its worker.
func (q *agentQueues[T]) push(key string, item T) (idle bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queues == nil {
		q.queues = map[string][]T{}
	}
	pending, busy := q.queues[key]
	q.queues[key] = append(pending, item)
	return !busy
}

// front is key's first pending item.
func (q *agentQueues[T]) front(key string) T {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queues[key][0]
}

// pop removes key's first item and reports whether more wait; an empty queue goes, so the next
// push starts a worker.
func (q *agentQueues[T]) pop(key string) (more bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	rest := q.queues[key][1:]
	if len(rest) == 0 {
		delete(q.queues, key)
		return false
	}
	q.queues[key] = rest
	return true
}

// drain hands key's items, in order, to f under the queues' lock, then drops the queue: no item
// for key is pushed while f runs.
func (q *agentQueues[T]) drain(key string, f func([]T)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f(q.queues[key])
	delete(q.queues, key)
}

// Accepted tells the listener a spawn's launch is listed, so the next command for its agent may
// run: a stop taken after a spawn finds the spawn's preparation and cancels it
// (agent-state-authority.md, "commands for one agent accepted in order"). It is safe to call more
// than once, and without a listener.
func Accepted(ctx context.Context) {
	if accept, ok := ctx.Value(acceptedKey{}).(func()); ok {
		accept()
	}
}

// inOrder runs one agent's commands in queue order on that agent's worker; other agents' commands
// don't wait. A spawn holds its agent's next command only until its launch is accepted (listed),
// not for its whole preparation.
func (l *ControlQueueListener) inOrder(guildID, agentID string, run func()) {
	key := agentKey(guildID, agentID)
	if l.agents.push(key, run) {
		go l.work(key)
	}
}

func (l *ControlQueueListener) work(key string) {
	for {
		l.agents.front(key)()
		if !l.agents.pop(key) {
			return
		}
	}
}

// spawnInOrder runs a spawn and returns once its launch is accepted or the handler returned.
func spawnInOrder(ctx context.Context, handle func(context.Context)) {
	accepted := make(chan struct{})
	var once sync.Once
	accept := func() { once.Do(func() { close(accepted) }) }
	go func() {
		defer accept()
		handle(context.WithValue(ctx, acceptedKey{}, accept))
	}()
	<-accepted
}

// NewControlQueueListener creates a listener on the default control queue.
func NewControlQueueListener(transport ControlTransport) *ControlQueueListener {
	return NewControlQueueListenerWithQueue(transport, ControlQueueRequestKey)
}

// NewControlQueueListenerWithQueue creates a listener on the specified queue key.
func NewControlQueueListenerWithQueue(transport ControlTransport, queueKey string) *ControlQueueListener {
	if queueKey == "" {
		queueKey = ControlQueueRequestKey
	}
	return &ControlQueueListener{
		transport:       transport,
		requestQueueKey: queueKey,
		stopCh:          make(chan struct{}),
	}
}

// Start begins the polling loop; blocks until Stop() or ctx cancellation.
func (l *ControlQueueListener) Start(ctx context.Context) {
	for {
		select {
		case <-l.stopCh:
			return
		case <-ctx.Done():
			return
		default:
			if depth, err := l.transport.QueueDepth(ctx, l.requestQueueKey); err == nil {
				telemetry.SetQueueDepth(l.requestQueueKey, float64(depth))
			}

			data, err := l.transport.Pop(ctx, l.requestQueueKey, time.Second)
			if err != nil {
				slog.Error("ControlQueueListener error reading queue", "err", err)
				continue
			}
			if data == nil {
				// timeout — loop and check stopCh/ctx again
				continue
			}

			var wrapper ControlMessageWrapper
			if err := json.Unmarshal(data, &wrapper); err != nil {
				slog.Error("ControlQueueListener failed to parse wrapper", "err", err)
				continue
			}

			switch wrapper.Command {
			case "prepare_runtime":
				if l.OnPrepareRuntime != nil {
					var req protocol.PrepareRuntimeRequest
					if err := json.Unmarshal(wrapper.Payload, &req); err == nil {
						telemetry.AddQueueConsume(l.requestQueueKey, "prepare_runtime")
						go l.OnPrepareRuntime(withStamp(ctx, wrapper.Stamp), &req)
					} else {
						telemetry.AddQueueProcessingError(l.requestQueueKey, "prepare_runtime", "json_unmarshal")
						slog.Error("ControlQueueListener failed to parse PrepareRuntimeRequest payload", "err", err)
					}
				}
			case "spawn":
				if l.OnSpawn != nil {
					var req protocol.SpawnRequest
					if err := json.Unmarshal(wrapper.Payload, &req); err == nil {
						propagator := otel.GetTextMapPropagator()
						spanCtx := propagator.Extract(ctx, propagation.MapCarrier(req.TraceContext))
						spanCtx, span := otel.Tracer("forge.control").Start(spanCtx, "queue.consume")
						span.End()
						spanCtx = withStamp(spanCtx, wrapper.Stamp)

						telemetry.AddQueueConsume(l.requestQueueKey, "spawn")
						l.inOrder(req.GuildID, req.AgentSpec.ID, func() {
							spawnInOrder(spanCtx, func(ctx context.Context) { l.OnSpawn(ctx, &req) })
						})
					} else {
						telemetry.AddQueueProcessingError(l.requestQueueKey, "spawn", "json_unmarshal")
						slog.Error("ControlQueueListener failed to parse SpawnRequest payload", "err", err)
					}
				}
			case "log":
				if l.OnLog != nil {
					var req protocol.LogRequest
					if err := json.Unmarshal(wrapper.Payload, &req); err != nil {
						slog.Error("ControlQueueListener failed to parse LogRequest payload", "err", err)
					} else if time.Now().Before(req.ExpiresAt) {
						// Read-only: answered at once, off the agents' command order.
						go l.OnLog(ctx, &req)
					}
				}
			case "stop":
				if l.OnStop != nil {
					var req protocol.StopRequest
					if err := json.Unmarshal(wrapper.Payload, &req); err == nil {
						telemetry.AddQueueConsume(l.requestQueueKey, "stop")
						stopCtx := withStamp(ctx, wrapper.Stamp)
						l.inOrder(req.GuildID, req.AgentID, func() { l.OnStop(stopCtx, &req) })
					} else {
						telemetry.AddQueueProcessingError(l.requestQueueKey, "stop", "json_unmarshal")
						slog.Error("ControlQueueListener failed to parse StopRequest payload", "err", err)
					}
				}
			default:
				slog.Warn("ControlQueueListener unknown command received", "command", wrapper.Command)
			}
		}
	}
}

// Stop signals the listener loop to exit.
func (l *ControlQueueListener) Stop() {
	close(l.stopCh)
}
