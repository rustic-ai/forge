package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"

	"github.com/rustic-ai/forge/forge-go/lockedenv"
)

// EnvironmentRecordStore keeps, per agent, the locked environment the node
// that launched it built, so the API server can describe agents on every
// node (the guild SBOM). The Redis and NATS status stores implement it.
type EnvironmentRecordStore interface {
	WriteEnvironment(ctx context.Context, guildID, agentID string, record *lockedenv.Record) error
	// GetEnvironment returns (nil, nil) when there is no record.
	GetEnvironment(ctx context.Context, guildID, agentID string) (*lockedenv.Record, error)
}

// EnvironmentRecordTTL is how long a record outlives the agent's last
// launch. Records are rewritten on every launch.
const EnvironmentRecordTTL = 30 * 24 * time.Hour

const agentEnvironmentKVBucket = "agent-environments"

var (
	_ EnvironmentRecordStore = (*RedisAgentStatusStore)(nil)
	_ EnvironmentRecordStore = (*NATSAgentStatusStore)(nil)
)

func environmentKey(guildID, agentID string) string {
	return fmt.Sprintf("forge:agent:environment:%s:%s", guildID, agentID)
}

// WriteEnvironment stores an agent's environment record.
func (s *RedisAgentStatusStore) WriteEnvironment(ctx context.Context, guildID, agentID string, record *lockedenv.Record) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, environmentKey(guildID, agentID), data, EnvironmentRecordTTL).Err()
}

// GetEnvironment reads an agent's environment record.
func (s *RedisAgentStatusStore) GetEnvironment(ctx context.Context, guildID, agentID string) (*lockedenv.Record, error) {
	raw, err := s.rdb.Get(ctx, environmentKey(guildID, agentID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record lockedenv.Record
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("supervisor: invalid environment record: %w", err)
	}
	return &record, nil
}

// natsEnvironments holds the NATS bucket of environment records, created on
// first use: it needs a longer TTL than the status bucket.
type natsEnvironments struct {
	mu sync.Mutex
	kv nats.KeyValue
}

func (s *NATSAgentStatusStore) environmentBucket() (nats.KeyValue, error) {
	s.environments.mu.Lock()
	defer s.environments.mu.Unlock()
	if s.environments.kv != nil {
		return s.environments.kv, nil
	}
	kv, err := s.js.CreateKeyValue(&nats.KeyValueConfig{Bucket: agentEnvironmentKVBucket, TTL: EnvironmentRecordTTL})
	if err != nil {
		kv, err = s.js.KeyValue(agentEnvironmentKVBucket)
		if err != nil {
			return nil, fmt.Errorf("supervisor: failed to ensure KV bucket %q: %w", agentEnvironmentKVBucket, err)
		}
	}
	s.environments.kv = kv
	return kv, nil
}

// WriteEnvironment stores an agent's environment record.
func (s *NATSAgentStatusStore) WriteEnvironment(_ context.Context, guildID, agentID string, record *lockedenv.Record) error {
	kv, err := s.environmentBucket()
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = kv.Put(statusKVKey(guildID, agentID), data)
	return err
}

// GetEnvironment reads an agent's environment record.
func (s *NATSAgentStatusStore) GetEnvironment(_ context.Context, guildID, agentID string) (*lockedenv.Record, error) {
	kv, err := s.environmentBucket()
	if err != nil {
		return nil, err
	}
	entry, err := kv.Get(statusKVKey(guildID, agentID))
	if errors.Is(err, nats.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record lockedenv.Record
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, fmt.Errorf("supervisor: invalid environment record: %w", err)
	}
	return &record, nil
}
