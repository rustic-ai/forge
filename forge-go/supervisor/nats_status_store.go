package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const agentStatusKVBucket = "agent-status"

// NATSAgentStatusStore implements AgentStatusStore using a NATS JetStream KV bucket.
// A single bucket "agent-status" with TTL 300s (max needed) is used for all guilds/agents.
// Per-entry lease expiry is stored in the value because legacy NATS KV only exposes
// a bucket-wide TTL. Entries written by Forge 0.8.1 and earlier have no expiry in
// the value; they stay live until the bucket TTL removes them.
type NATSAgentStatusStore struct {
	js  nats.JetStreamContext
	kv  nats.KeyValue
	now func() time.Time
	// environments holds locked environment records (environment_records.go).
	environments natsEnvironments
}

var _ AgentStatusStore = (*NATSAgentStatusStore)(nil)

// NewNATSAgentStatusStore creates a NATSAgentStatusStore, ensuring the KV bucket exists.
func NewNATSAgentStatusStore(nc *nats.Conn) (*NATSAgentStatusStore, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("supervisor: failed to get JetStream context: %w", err)
	}
	const maxTTL = 300 * time.Second
	kv, err := js.CreateKeyValue(&nats.KeyValueConfig{
		Bucket: agentStatusKVBucket,
		TTL:    maxTTL,
	})
	if err != nil {
		// Bucket may already exist — try to bind.
		kv, err = js.KeyValue(agentStatusKVBucket)
		if err != nil {
			return nil, fmt.Errorf("supervisor: failed to ensure KV bucket %q: %w", agentStatusKVBucket, err)
		}
	}
	return &NATSAgentStatusStore{js: js, kv: kv, now: time.Now}, nil
}

// statusKVKey builds the KV key for guildID+agentID, sanitizing each component.
func statusKVKey(guildID, agentID string) string {
	return kvSanitize(guildID) + "." + kvSanitize(agentID)
}

// kvSanitize replaces any character not valid in a NATS KV key component with underscore.
// NATS KV keys allow only alphanumeric, '-', '_', '.'.
func kvSanitize(name string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, name)
}

// WriteStatus serialises status to JSON and stores it in the KV bucket.
func (s *NATSAgentStatusStore) WriteStatus(ctx context.Context, guildID, agentID string, status *AgentStatusJSON, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("supervisor: agent status TTL must be positive")
	}
	stored := *status
	expiresAt := s.now().Add(ttl)
	stored.ExpiresAt = &expiresAt
	b, err := json.Marshal(&stored)
	if err != nil {
		return fmt.Errorf("supervisor: failed to marshal status: %w", err)
	}
	_, err = s.kv.Put(statusKVKey(guildID, agentID), b)
	return err
}

// RefreshStatus renews the existing value without overwriting a concurrent state transition.
func (s *NATSAgentStatusStore) RefreshStatus(ctx context.Context, guildID, agentID string, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("supervisor: agent status TTL must be positive")
	}
	key := statusKVKey(guildID, agentID)
	entry, err := s.kv.Get(key)
	if err == nats.ErrKeyNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	var status AgentStatusJSON
	if err := json.Unmarshal(entry.Value(), &status); err != nil {
		return fmt.Errorf("supervisor: failed to unmarshal status: %w", err)
	}
	if status.ExpiresAt != nil && !s.now().Before(*status.ExpiresAt) {
		err := s.kv.Delete(key, nats.LastRevision(entry.Revision()))
		if errors.Is(err, nats.ErrKeyRevisionMismatch) {
			return nil
		}
		return err
	}
	expiresAt := s.now().Add(ttl)
	status.ExpiresAt = &expiresAt
	b, err := json.Marshal(&status)
	if err != nil {
		return fmt.Errorf("supervisor: failed to marshal status: %w", err)
	}
	_, err = s.kv.Update(key, b, entry.Revision())
	if errors.Is(err, nats.ErrKeyRevisionMismatch) {
		return nil
	}
	return err
}

// GetStatus returns the parsed AgentStatusJSON for an agent, or (nil, nil) if not found.
func (s *NATSAgentStatusStore) GetStatus(ctx context.Context, guildID, agentID string) (*AgentStatusJSON, error) {
	key := statusKVKey(guildID, agentID)
	entry, err := s.kv.Get(key)
	if err == nats.ErrKeyNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var status AgentStatusJSON
	if err := json.Unmarshal(entry.Value(), &status); err != nil {
		return nil, fmt.Errorf("supervisor: failed to unmarshal status: %w", err)
	}
	if status.ExpiresAt != nil && !s.now().Before(*status.ExpiresAt) {
		err := s.kv.Delete(key, nats.LastRevision(entry.Revision()))
		if errors.Is(err, nats.ErrKeyRevisionMismatch) {
			return s.GetStatus(ctx, guildID, agentID)
		}
		if err != nil && !errors.Is(err, nats.ErrKeyNotFound) {
			return nil, err
		}
		return nil, nil
	}
	return &status, nil
}

// Clear removes every status entry and returns how many it removed.
//
// It is for a store that only this process uses: entries left there by a
// previous run describe processes that ended with that run, and would
// otherwise read as live until their lease expires.
func (s *NATSAgentStatusStore) Clear(ctx context.Context) (int, error) {
	keys, err := s.kv.Keys(nats.Context(ctx))
	if errors.Is(err, nats.ErrNoKeysFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("supervisor: failed to list agent statuses: %w", err)
	}
	removed := 0
	for _, key := range keys {
		err := s.kv.Delete(key)
		if errors.Is(err, nats.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return removed, fmt.Errorf("supervisor: failed to remove agent status %q: %w", key, err)
		}
		removed++
	}
	return removed, nil
}

// DeleteStatus removes the status entry for an agent.
func (s *NATSAgentStatusStore) DeleteStatus(ctx context.Context, guildID, agentID string) error {
	err := s.kv.Delete(statusKVKey(guildID, agentID))
	if err == nats.ErrKeyNotFound {
		return nil
	}
	return err
}
