package control

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// Delivery is one request taken from a queue. It stays owned by the taker until Ack (its write
// committed) or Redeliver (its write was refused); a taker that dies leaves it to be recovered.
type Delivery struct {
	Data      []byte
	Ack       func(ctx context.Context) error
	Redeliver func(ctx context.Context) error
}

// IntakeTransport takes requests without removing them for good until they are acknowledged.
type IntakeTransport interface {
	// Take moves one request from the queue to the owner's keeping, blocking up to timeout.
	// It returns nil on timeout.
	Take(ctx context.Context, queueKey, owner string, timeout time.Duration) (*Delivery, error)
	// Recover puts every request any owner kept, a dead leader's included, back at the queue's
	// head in queue order. A new leader runs it before it consumes.
	Recover(ctx context.Context, queueKey string) error
}

// IntakeListener is the server's intake (agent-state-authority.md, "Several servers,
// leader-only"): it consumes only while Active, applies one agent's commands in queue order, and
// acknowledges a request only after its handler returns nil, that is after the write it causes
// has committed. A handler error puts the request, and the agent's requests behind it, back at the
// queue's head.
type IntakeListener struct {
	transport IntakeTransport
	queueKey  string
	owner     string

	Active           func() bool
	OnSpawn          func(ctx context.Context, req *protocol.SpawnRequest) error
	OnStop           func(ctx context.Context, req *protocol.StopRequest) error
	OnPrepareRuntime func(ctx context.Context, req *protocol.PrepareRuntimeRequest) error

	redeliverDelay time.Duration
	idleWait       time.Duration

	queues agentQueues[*intakeItem] // per agent, in queue order
	wg     sync.WaitGroup
}

type intakeItem struct {
	delivery *Delivery
	command  string
	apply    func(ctx context.Context) error
}

func NewIntakeListener(transport IntakeTransport, queueKey, owner string) *IntakeListener {
	return &IntakeListener{
		transport:      transport,
		queueKey:       queueKey,
		owner:          owner,
		redeliverDelay: time.Second,
		idleWait:       200 * time.Millisecond,
	}
}

// Run consumes until ctx ends, then waits for the decisions in flight to finish.
func (l *IntakeListener) Run(ctx context.Context) {
	defer l.wg.Wait()
	for ctx.Err() == nil {
		if l.Active != nil && !l.Active() {
			select {
			case <-ctx.Done():
			case <-time.After(l.idleWait):
			}
			continue
		}
		d, err := l.transport.Take(ctx, l.queueKey, l.owner, time.Second)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("intake: taking a request failed", "queue", l.queueKey, "error", err)
				time.Sleep(l.idleWait)
			}
			continue
		}
		if d == nil {
			continue
		}
		l.route(ctx, d)
	}
}

func (l *IntakeListener) route(ctx context.Context, d *Delivery) {
	var wrapper ControlMessageWrapper
	if err := json.Unmarshal(d.Data, &wrapper); err != nil {
		slog.Error("intake: dropping an unreadable request", "error", err)
		_ = d.Ack(ctx)
		return
	}
	item := &intakeItem{delivery: d, command: wrapper.Command}
	var key string
	switch wrapper.Command {
	case "spawn":
		var req protocol.SpawnRequest
		if err := json.Unmarshal(wrapper.Payload, &req); err != nil || l.OnSpawn == nil {
			l.drop(ctx, d, wrapper.Command, err)
			return
		}
		key = agentKey(req.GuildID, req.AgentSpec.ID)
		item.apply = func(ctx context.Context) error { return l.OnSpawn(ctx, &req) }
	case "stop":
		var req protocol.StopRequest
		if err := json.Unmarshal(wrapper.Payload, &req); err != nil || l.OnStop == nil {
			l.drop(ctx, d, wrapper.Command, err)
			return
		}
		key = agentKey(req.GuildID, req.AgentID)
		item.apply = func(ctx context.Context) error { return l.OnStop(ctx, &req) }
	case "prepare_runtime":
		var req protocol.PrepareRuntimeRequest
		if err := json.Unmarshal(wrapper.Payload, &req); err != nil || l.OnPrepareRuntime == nil {
			l.drop(ctx, d, wrapper.Command, err)
			return
		}
		key = "prepare:" + req.RequestID
		item.apply = func(ctx context.Context) error { return l.OnPrepareRuntime(ctx, &req) }
	default:
		l.drop(ctx, d, wrapper.Command, nil)
		return
	}
	telemetry.AddQueueConsume(l.queueKey, wrapper.Command)

	if l.queues.push(key, item) {
		l.wg.Add(1)
		go l.work(ctx, key)
	}
}

func (l *IntakeListener) drop(ctx context.Context, d *Delivery, command string, err error) {
	if err != nil {
		telemetry.AddQueueProcessingError(l.queueKey, command, "json_unmarshal")
	}
	slog.Warn("intake: dropping a request it can't apply", "command", command, "error", err)
	_ = d.Ack(ctx)
}

// work applies one agent's requests in order until none is left.
func (l *IntakeListener) work(ctx context.Context, key string) {
	defer l.wg.Done()
	for {
		item := l.queues.front(key)
		err := item.apply(ctx)
		if err == nil {
			if ackErr := item.delivery.Ack(context.WithoutCancel(ctx)); ackErr != nil {
				slog.Warn("intake: acknowledging a request failed", "command", item.command, "error", ackErr)
			}
			if !l.queues.pop(key) {
				return
			}
			continue
		}

		// The write was refused: this request and the agent's later ones go back to the head of
		// the queue, the earliest first, so their order holds when they are applied again. The
		// agent's queue stays in place during the delay, so a request taken meanwhile waits
		// behind them and goes back with them.
		slog.Warn("intake: request refused, redelivering it in its place", "command", item.command, "error", err)
		telemetry.AddIntakeRedelivery()
		select {
		case <-ctx.Done():
		case <-time.After(l.redeliverDelay):
		}
		l.queues.drain(key, func(pending []*intakeItem) {
			for i := len(pending) - 1; i >= 0; i-- {
				if rErr := pending[i].delivery.Redeliver(context.WithoutCancel(ctx)); rErr != nil {
					slog.Warn("intake: redelivering a request failed; recovery returns it", "error", rErr)
				}
			}
		})
		return
	}
}
