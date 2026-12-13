package supervisor

import (
	"context"
	"sync"
	"time"
)

// memStatusStore is an in-memory AgentStatusStore for tests. It has no clock: entries never
// expire.
type memStatusStore struct {
	mu       sync.Mutex
	statuses map[string]AgentStatusJSON
}

func newMemStatusStore() *memStatusStore {
	return &memStatusStore{statuses: map[string]AgentStatusJSON{}}
}

func (m *memStatusStore) WriteStatus(_ context.Context, guildID, agentID string, status *AgentStatusJSON, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[guildID+"/"+agentID] = *status
	return nil
}

func (m *memStatusStore) GetStatus(_ context.Context, guildID, agentID string) (*AgentStatusJSON, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if status, ok := m.statuses[guildID+"/"+agentID]; ok {
		return &status, nil
	}
	return nil, nil
}

func (m *memStatusStore) DeleteStatus(_ context.Context, guildID, agentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.statuses, guildID+"/"+agentID)
	return nil
}

func (m *memStatusStore) PutStatusGuarded(_ context.Context, guildID, agentID string, status *AgentStatusJSON, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := guildID + "/" + agentID
	var stored *AgentStatusJSON
	if existing, ok := m.statuses[key]; ok {
		stored = &existing
	}
	if !StatusWriteAllowed(stored, status) {
		return false, nil
	}
	m.statuses[key] = *status
	return true, nil
}

func (m *memStatusStore) DeleteStatusGuarded(_ context.Context, guildID, agentID, launchID string, generation int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := guildID + "/" + agentID
	existing, ok := m.statuses[key]
	if !ok || !StatusOfLaunch(&existing, launchID, generation) {
		return false, nil
	}
	delete(m.statuses, key)
	return true, nil
}
