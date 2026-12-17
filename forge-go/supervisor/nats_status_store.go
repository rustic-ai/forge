package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const agentStatusKVBucket = "agent-status"

// agentStatusBucketTTL bounds how long any entry stays in the bucket; each status carries its own,
// shorter, per-message TTL.
const agentStatusBucketTTL = 300 * time.Second

// agentStatusMarkerTTL is how long the bucket keeps the marker a status's expiry leaves.
const agentStatusMarkerTTL = time.Minute

// NATSAgentStatusStore implements AgentStatusStore using a NATS JetStream KV bucket.
//
// Expiry is the store's own: every write carries a JetStream per-message TTL (NATS server 2.11
// or later, bucket with AllowMsgTTL), so a status is present exactly while it is live, whatever
// the clocks of its writer and its readers say.
type NATSAgentStatusStore struct {
	js     nats.JetStreamContext
	jsAPI  jetstream.JetStream
	status jetstream.KeyValue
	// environments holds locked environment records (environment_records.go).
	environments natsEnvironments
}

var _ AgentStatusStore = (*NATSAgentStatusStore)(nil)

// NewNATSAgentStatusStore creates a NATSAgentStatusStore, creating the KV bucket or updating it
// to allow per-message TTLs. It refuses a NATS server that can't.
func NewNATSAgentStatusStore(nc *nats.Conn) (*NATSAgentStatusStore, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("supervisor: failed to get JetStream context: %w", err)
	}
	jsAPI, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("supervisor: failed to get JetStream context: %w", err)
	}
	status, err := EnsureTTLBucket(jsAPI, nc.ConnectedServerVersion(), agentStatusKVBucket, agentStatusBucketTTL)
	if err != nil {
		return nil, err
	}
	return &NATSAgentStatusStore{js: js, jsAPI: jsAPI, status: status}, nil
}

// EnsureTTLBucket creates a KV bucket whose entries may carry per-message TTLs, or updates an
// existing bucket to allow them.
//
// Every Forge bucket whose entries carry their own TTL goes through it: nodes and servers create or
// update their buckets idempotently at start, so neither depends on the other having prepared them.
func EnsureTTLBucket(js jetstream.JetStream, serverVersion, bucket string, maxAge time.Duration) (jetstream.KeyValue, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:         bucket,
		TTL:            maxAge,
		LimitMarkerTTL: agentStatusMarkerTTL,
	})
	if err != nil {
		if errors.Is(err, jetstream.ErrLimitMarkerTTLNotSupported) {
			return nil, fmt.Errorf("supervisor: KV bucket %q needs per-message TTLs, which need NATS server 2.11 or later (server %s): %w",
				bucket, serverVersion, err)
		}
		return nil, fmt.Errorf("supervisor: failed to create or update KV bucket %q with per-message TTLs (NATS server %s; 2.11 or later is required): %w",
			bucket, serverVersion, err)
	}
	return kv, nil
}

// statusKVKey builds the KV key for guildID+agentID, sanitizing each component.
func statusKVKey(guildID, agentID string) string {
	return kvSanitize(guildID) + "." + kvSanitize(agentID)
}

// KVSanitize is kvSanitize, for the other stores that key NATS KV entries by a name.
func KVSanitize(name string) string { return kvSanitize(name) }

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

// PutStatusGuarded writes the status when StatusWriteAllowed lets it replace the stored one, as
// a compare-and-swap on the revision it judged.
func (s *NATSAgentStatusStore) PutStatusGuarded(ctx context.Context, guildID, agentID string, status *AgentStatusJSON, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, fmt.Errorf("supervisor: agent status TTL must be positive")
	}
	b, err := json.Marshal(status)
	if err != nil {
		return false, fmt.Errorf("supervisor: failed to marshal status: %w", err)
	}
	key := statusKVKey(guildID, agentID)
	for {
		stored, rev, err := s.read(ctx, key)
		if err != nil {
			return false, err
		}
		if !StatusWriteAllowed(stored, status) {
			return false, nil
		}
		err = s.writeAt(ctx, key, b, rev, ttl)
		if isRevisionMismatch(err) {
			continue
		}
		return err == nil, err
	}
}

// GetStatus returns the stored status for an agent, or (nil, nil) when there is none. A stored
// status is live: the store removes it when its TTL passes.
func (s *NATSAgentStatusStore) GetStatus(ctx context.Context, guildID, agentID string) (*AgentStatusJSON, error) {
	stored, _, err := s.read(ctx, statusKVKey(guildID, agentID))
	return stored, err
}

// Clear removes every status entry and returns how many it removed.
//
// It is for a store that only this process uses: entries left there by a
// previous run describe processes that ended with that run, and would
// otherwise read as live until their lease expires.
func (s *NATSAgentStatusStore) Clear(ctx context.Context) (int, error) {
	lister, err := s.status.ListKeys(ctx)
	if err != nil {
		return 0, fmt.Errorf("supervisor: failed to list agent statuses: %w", err)
	}
	var keys []string
	for key := range lister.Keys() {
		keys = append(keys, key)
	}
	removed := 0
	for _, key := range keys {
		err := s.status.Delete(ctx, key)
		if isAbsent(err) {
			continue
		}
		if err != nil {
			return removed, fmt.Errorf("supervisor: failed to remove agent status %q: %w", key, err)
		}
		removed++
	}
	return removed, nil
}

// DeleteStatusGuarded removes the status only when it belongs to that launch and generation, as
// a compare-and-swap on the revision it judged.
func (s *NATSAgentStatusStore) DeleteStatusGuarded(ctx context.Context, guildID, agentID, launchID string, generation int64) (bool, error) {
	key := statusKVKey(guildID, agentID)
	for {
		stored, rev, err := s.read(ctx, key)
		if err != nil {
			return false, err
		}
		if !StatusOfLaunch(stored, launchID, generation) {
			return false, nil
		}
		err = s.status.Delete(ctx, key, jetstream.LastRevision(rev))
		if isRevisionMismatch(err) {
			continue
		}
		if isAbsent(err) {
			return false, nil
		}
		return err == nil, err
	}
}

// read returns the stored status and the revision to compare-and-swap on; a missing, deleted or
// expired key is (nil, its last revision or 0).
func (s *NATSAgentStatusStore) read(ctx context.Context, key string) (*AgentStatusJSON, uint64, error) {
	entry, err := s.status.Get(ctx, key)
	if isAbsent(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var status AgentStatusJSON
	if err := json.Unmarshal(entry.Value(), &status); err != nil {
		return nil, 0, fmt.Errorf("supervisor: failed to unmarshal status: %w", err)
	}
	return &status, entry.Revision(), nil
}

// writeAt writes value with the store's own expiry: a first write (rev 0) creates the key, any
// other write requires the key to be at rev still. KV Update takes no TTL, so an update is a
// publish to the key's subject with the expected last sequence and the TTL.
func (s *NATSAgentStatusStore) writeAt(ctx context.Context, key string, value []byte, rev uint64, ttl time.Duration) error {
	ttl = WholeSeconds(ttl)
	if rev == 0 {
		_, err := s.status.Create(ctx, key, value, jetstream.KeyTTL(ttl))
		return err
	}
	_, err := s.jsAPI.Publish(ctx, "$KV."+agentStatusKVBucket+"."+key, value,
		jetstream.WithExpectLastSequencePerSubject(rev), jetstream.WithMsgTTL(ttl))
	return err
}

func isAbsent(err error) bool {
	return errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted)
}

// isRevisionMismatch reports a compare-and-swap that lost: the key moved since it was read.
func isRevisionMismatch(err error) bool {
	if errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
		return true
	}
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
		apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant)
}

// WholeSeconds rounds a TTL up to whole seconds, the unit of JetStream's per-message TTLs.
func WholeSeconds(ttl time.Duration) time.Duration {
	return ((ttl + time.Second - 1) / time.Second) * time.Second
}
