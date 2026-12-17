package nodestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/rustic-ai/forge/forge-go/supervisor"
)

const (
	// NATSBucket holds one key per node.
	NATSBucket = "forge-nodes"
	// natsBucketTTL bounds any entry; each record carries its own, shorter, per-message TTL.
	natsBucketTTL = 300 * time.Second
	// renewAttempts bounds how often a renewal adopts a write of its own whose answer it lost.
	renewAttempts = 5
)

// NATSLeaseStore keeps node records in the forge-nodes bucket, each with a JetStream per-message
// TTL (NATS server 2.11 or later). A renewal is a compare-and-set on the node's own last write.
type NATSLeaseStore struct {
	js jetstream.JetStream
	kv jetstream.KeyValue

	mu   sync.Mutex
	revs map[string]uint64 // node id -> revision of this handle's last write
}

// NewNATSLeaseStore creates or updates the bucket, refusing a NATS server that has no per-message TTLs.
func NewNATSLeaseStore(nc *nats.Conn) (*NATSLeaseStore, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("nodestate: jetstream: %w", err)
	}
	kv, err := supervisor.EnsureTTLBucket(js, nc.ConnectedServerVersion(), NATSBucket, natsBucketTTL)
	if err != nil {
		return nil, err
	}
	return &NATSLeaseStore{js: js, kv: kv, revs: map[string]uint64{}}, nil
}

func natsKey(nodeID string) string { return supervisor.KVSanitize(nodeID) }

func (s *NATSLeaseStore) publish(ctx context.Context, rec *NodeRecord, ttl time.Duration, opts ...jetstream.PublishOpt) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	opts = append(opts, jetstream.WithMsgTTL(supervisor.WholeSeconds(ttl)))
	ack, err := s.js.Publish(ctx, "$KV."+NATSBucket+"."+natsKey(rec.NodeID), b, opts...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.revs[rec.NodeID] = ack.Sequence
	s.mu.Unlock()
	return nil
}

func (s *NATSLeaseStore) Claim(ctx context.Context, rec *NodeRecord, ttl time.Duration) error {
	return s.publish(ctx, rec, ttl)
}

func (s *NATSLeaseStore) Renew(ctx context.Context, rec *NodeRecord, ttl time.Duration) error {
	s.mu.Lock()
	rev, known := s.revs[rec.NodeID]
	s.mu.Unlock()
	for attempt := 0; attempt < renewAttempts; attempt++ {
		if known {
			err := s.publish(ctx, rec, ttl, jetstream.WithExpectLastSequencePerSubject(rev))
			if err == nil || !isWrongSequence(err) {
				return err
			}
		}
		// The key moved since this handle's last write: it expired, another incarnation took it,
		// or a write of this incarnation whose answer was lost landed.
		stored, storedRev, err := s.read(ctx, rec.NodeID)
		if err != nil {
			return err
		}
		if stored == nil || stored.Incarnation != rec.Incarnation {
			return ErrLeaseLost
		}
		if stored.Seq >= rec.Seq {
			s.mu.Lock()
			s.revs[rec.NodeID] = storedRev
			s.mu.Unlock()
			return nil
		}
		rev, known = storedRev, true
	}
	return fmt.Errorf("nodestate: renewal of node %s kept racing its own writes", rec.NodeID)
}

func (s *NATSLeaseStore) read(ctx context.Context, nodeID string) (*NodeRecord, uint64, error) {
	entry, err := s.kv.Get(ctx, natsKey(nodeID))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if len(entry.Value()) == 0 {
		return nil, 0, nil
	}
	var rec NodeRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return nil, 0, fmt.Errorf("nodestate: decode record of node %s: %w", nodeID, err)
	}
	if rec.NodeID != nodeID {
		return nil, 0, nil // another id that sanitizes to the same key
	}
	return &rec, entry.Revision(), nil
}

func (s *NATSLeaseStore) Get(ctx context.Context, nodeID string) (*NodeRecord, error) {
	rec, _, err := s.read(ctx, nodeID)
	return rec, err
}

// List reads every record; readers poll, since a TTL expiry is visible to a watch only as a marker.
func (s *NATSLeaseStore) List(ctx context.Context) ([]NodeRecord, error) {
	lister, err := s.kv.ListKeys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, err
	}
	var out []NodeRecord
	for key := range lister.Keys() {
		entry, err := s.kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(entry.Value()) == 0 {
			continue
		}
		var rec NodeRecord
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			return nil, fmt.Errorf("nodestate: decode record under key %s: %w", key, err)
		}
		out = append(out, rec)
	}
	return out, nil
}

func isWrongSequence(err error) bool {
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
	}
	return false
}
