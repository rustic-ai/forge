package nodestate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const redisNodeKeyPrefix = "forge:node:"

// renewNodeLease writes ARGV[1] with a PX of ARGV[4] only over a record of the same incarnation
// (ARGV[2]) with a lower seq (ARGV[3]). It answers 1 when it wrote, 2 when a later write of the
// same incarnation is stored, and 0 when the key is gone or another incarnation holds it.
var renewNodeLease = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if not current then return 0 end
local stored = cjson.decode(current)
if stored.incarnation ~= ARGV[2] then return 0 end
if tonumber(stored.seq) >= tonumber(ARGV[3]) then return 2 end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[4])
return 1
`)

// RedisLeaseStore keeps node records under forge:node:{node_id}, expired by SET … PX.
type RedisLeaseStore struct {
	rdb redis.UniversalClient
}

func NewRedisLeaseStore(rdb redis.UniversalClient) *RedisLeaseStore {
	return &RedisLeaseStore{rdb: rdb}
}

func (s *RedisLeaseStore) Claim(ctx context.Context, rec *NodeRecord, ttl time.Duration) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, redisNodeKeyPrefix+rec.NodeID, b, ttl).Err()
}

func (s *RedisLeaseStore) Renew(ctx context.Context, rec *NodeRecord, ttl time.Duration) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	res, err := renewNodeLease.Run(ctx, s.rdb, []string{redisNodeKeyPrefix + rec.NodeID},
		string(b), rec.Incarnation, rec.Seq, ttl.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if res == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (s *RedisLeaseStore) Get(ctx context.Context, nodeID string) (*NodeRecord, error) {
	b, err := s.rdb.Get(ctx, redisNodeKeyPrefix+nodeID).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec NodeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("nodestate: decode record of node %s: %w", nodeID, err)
	}
	return &rec, nil
}

// List reads every record with SCAN: Redis has no key watch without keyspace notifications, so
// readers poll.
func (s *RedisLeaseStore) List(ctx context.Context) ([]NodeRecord, error) {
	var keys []string
	iter := s.rdb.Scan(ctx, 0, redisNodeKeyPrefix+"*", 100).Iterator()
	for key := range iter.Vals(ctx) {
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	out := make([]NodeRecord, 0, len(keys))
	for _, key := range keys {
		rec, err := s.Get(ctx, strings.TrimPrefix(key, redisNodeKeyPrefix))
		if err != nil {
			return nil, err
		}
		if rec != nil {
			out = append(out, *rec)
		}
	}
	return out, nil
}
