package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// MessageRemover takes one stored message out of a topic's store, so a reader
// of the topic's history never sees it again. Forge uses it to take a request
// it answered for a down service out of that service's inbox
// (guild-dependencies.md, "Taken out of the inbox").
type MessageRemover interface {
	RemoveMessage(ctx context.Context, namespace, topic string, msgID uint64) error
}

var (
	_ MessageRemover = (*RedisBackend)(nil)
	_ MessageRemover = (*NATSBackend)(nil)
)

// natsRemoveLookBack is how far before a message's id timestamp the NATS
// lookup starts: the stream stores the server's receive time, which may lag
// or, across clocks, lead the timestamp in the id.
const natsRemoveLookBack = time.Minute

// storedID reads only a stored message's id: the stored JSON may come from
// rustic-ai and carry fields Forge's Message refuses.
func storedID(data []byte) (uint64, bool) {
	var head struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return 0, false
	}
	return head.ID, true
}

// RemoveMessage removes a message from a topic's sorted set and its lookup
// key. The set's member is the JSON as its writer stored it, so the member is
// found by the message's score (its timestamp) and id, never rebuilt. A
// message that isn't there is no error.
func (r *RedisBackend) RemoveMessage(ctx context.Context, namespace, topic string, msgID uint64) error {
	nsTopic := namespace + ":" + topic
	gemstone, err := protocol.ParseGemstoneID(msgID)
	if err != nil {
		return fmt.Errorf("failed to parse message ID %d: %w", msgID, err)
	}
	// Writers score by the id's timestamp in milliseconds; a float score is
	// read with a millisecond either side.
	members, err := r.rdb.ZRangeArgs(ctx, redis.ZRangeArgs{
		Key:     nsTopic,
		Start:   strconv.FormatInt(gemstone.Timestamp-1, 10),
		Stop:    strconv.FormatInt(gemstone.Timestamp+1, 10),
		ByScore: true,
	}).Result()
	if err != nil {
		return fmt.Errorf("failed to read topic %s around message %d: %w", nsTopic, msgID, err)
	}
	pipe := r.rdb.Pipeline()
	for _, member := range members {
		if id, ok := storedID([]byte(member)); ok && id == msgID {
			pipe.ZRem(ctx, nsTopic, member)
		}
	}
	pipe.Del(ctx, fmt.Sprintf("msg:%s:%d", namespace, msgID))
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to remove message %d from topic %s: %w", msgID, nsTopic, err)
	}
	return nil
}

// RemoveMessage deletes a message from a topic's JetStream stream by its
// sequence, found by reading the stream from shortly before the id's
// timestamp, and from the namespace's id lookup bucket. A message that isn't
// there is no error.
func (b *NATSBackend) RemoveMessage(_ context.Context, namespace, topic string, msgID uint64) error {
	nsTopic := namespace + ":" + topic
	gemstone, err := protocol.ParseGemstoneID(msgID)
	if err != nil {
		return fmt.Errorf("failed to parse message ID %d: %w", msgID, err)
	}
	if err := b.ensureStream(nsTopic); err != nil {
		return err
	}

	sub, err := b.js.PullSubscribe(
		jsSubject(nsTopic),
		"", // ephemeral consumer
		nats.StartTime(time.UnixMilli(gemstone.Timestamp).Add(-natsRemoveLookBack)),
		nats.BindStream(streamName(nsTopic)),
		nats.InactiveThreshold(5*time.Second),
	)
	if err != nil {
		return fmt.Errorf("failed to create pull subscription for %q: %w", nsTopic, err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	const batchSize = 256
	var sequences []uint64
	for {
		natsMsgs, fetchErr := sub.Fetch(batchSize, nats.MaxWait(200*time.Millisecond))
		if fetchErr == nats.ErrTimeout {
			break
		}
		if fetchErr != nil {
			return fmt.Errorf("failed to fetch messages from stream %q: %w", streamName(nsTopic), fetchErr)
		}
		for _, m := range natsMsgs {
			if id, ok := storedID(m.Data); ok && id == msgID {
				if meta, metaErr := m.Metadata(); metaErr == nil {
					sequences = append(sequences, meta.Sequence.Stream)
				}
			}
			_ = m.Ack()
		}
		if len(natsMsgs) < batchSize {
			break
		}
	}

	for _, seq := range sequences {
		if err := b.js.DeleteMsg(streamName(nsTopic), seq); err != nil && err != nats.ErrMsgNotFound {
			return fmt.Errorf("failed to delete message %d (sequence %d) from stream %q: %w", msgID, seq, streamName(nsTopic), err)
		}
	}

	kv, err := b.ensureKV(namespace)
	if err != nil {
		return err
	}
	if err := kv.Delete(strconv.FormatUint(msgID, 10)); err != nil && err != nats.ErrKeyNotFound {
		return fmt.Errorf("failed to delete message %d from KV: %w", msgID, err)
	}
	return nil
}
