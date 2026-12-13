package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisControlTransport implements ControlPlane using Redis lists.
type RedisControlTransport struct {
	rdb *redis.Client
}

// NewRedisControlTransport creates a new Redis-backed control transport.
func NewRedisControlTransport(rdb *redis.Client) *RedisControlTransport {
	return &RedisControlTransport{rdb: rdb}
}

func (t *RedisControlTransport) Push(ctx context.Context, queueKey string, payload []byte) error {
	return t.rdb.LPush(ctx, queueKey, payload).Err()
}

func (t *RedisControlTransport) Pop(ctx context.Context, queueKey string, timeout time.Duration) ([]byte, error) {
	res, err := t.rdb.BRPop(ctx, timeout, queueKey).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	if len(res) < 2 {
		return nil, nil
	}
	return []byte(res[1]), nil
}

// processingKey is the list where owner keeps the requests it took and has not finished.
func processingKey(owner string) string { return "forge:control:processing:" + owner }

// Take moves one request into the owner's processing list (BLMOVE), so it is not lost if the
// owner dies before its write commits. Requests are pushed on the left and taken from the right.
func (t *RedisControlTransport) Take(ctx context.Context, queueKey, owner string, timeout time.Duration) (*Delivery, error) {
	processing := processingKey(owner)
	data, err := t.rdb.BLMove(ctx, queueKey, processing, "RIGHT", "LEFT", timeout).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	return &Delivery{
		Data: data,
		Ack: func(ctx context.Context) error {
			return t.rdb.LRem(ctx, processing, 1, data).Err()
		},
		Redeliver: func(ctx context.Context) error {
			pipe := t.rdb.TxPipeline()
			pipe.LRem(ctx, processing, 1, data)
			pipe.RPush(ctx, queueKey, data)
			_, err := pipe.Exec(ctx)
			return err
		},
	}, nil
}

// Recover moves every processing list back to the head of the queue, oldest request nearest the
// head, so they are taken again in queue order.
func (t *RedisControlTransport) Recover(ctx context.Context, queueKey string) error {
	iter := t.rdb.Scan(ctx, 0, processingKey("*"), 100).Iterator()
	var keys []string
	for key := range iter.Vals(ctx) {
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		for {
			err := t.rdb.LMove(ctx, key, queueKey, "LEFT", "RIGHT").Err()
			if errors.Is(err, redis.Nil) {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *RedisControlTransport) QueueDepth(ctx context.Context, queueKey string) (int64, error) {
	return t.rdb.LLen(ctx, queueKey).Result()
}

func (t *RedisControlTransport) PushResponse(ctx context.Context, requestID string, payload []byte, ttl time.Duration) error {
	key := fmt.Sprintf("forge:control:response:%s", requestID)
	pipe := t.rdb.Pipeline()
	pipe.LPush(ctx, key, payload)
	pipe.Expire(ctx, key, ttl)
	_, err := pipe.Exec(ctx)
	return err
}

func (t *RedisControlTransport) WaitResponse(ctx context.Context, requestID string, timeout time.Duration) ([]byte, error) {
	key := fmt.Sprintf("forge:control:response:%s", requestID)
	res, err := t.rdb.BRPop(ctx, timeout, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	if len(res) < 2 {
		return nil, nil
	}
	return []byte(res[1]), nil
}
