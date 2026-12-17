package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisAgentStatusStore implements AgentStatusStore using Redis SET/GET/EXPIRE/DEL.
type RedisAgentStatusStore struct {
	rdb *redis.Client
}

// NewRedisAgentStatusStore creates a new Redis-backed agent status store.
func NewRedisAgentStatusStore(rdb *redis.Client) *RedisAgentStatusStore {
	return &RedisAgentStatusStore{rdb: rdb}
}

func (s *RedisAgentStatusStore) GetStatus(ctx context.Context, guildID, agentID string) (*AgentStatusJSON, error) {
	key := statusKey(guildID, agentID)
	raw, err := s.rdb.Get(ctx, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	var status AgentStatusJSON
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		return nil, fmt.Errorf("failed to unmarshal agent status: %w", err)
	}
	return &status, nil
}

// putStatusGuarded is StatusWriteAllowed run inside Redis, so the check and the write are one
// atomic step. KEYS[1] the status key; ARGV[1] the status JSON, ARGV[2] its generation, ARGV[3]
// its state, ARGV[4] the TTL in milliseconds. Returns 1 when it wrote.
var putStatusGuarded = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if raw then
  local ok, stored = pcall(cjson.decode, raw)
  if ok and type(stored) == 'table' then
    local storedGen = tonumber(stored['generation']) or 0
    local nextGen = tonumber(ARGV[2])
    if nextGen ~= storedGen then
      if nextGen < storedGen then return 0 end
    elseif stored['state'] == 'failed' and ARGV[3] ~= 'failed' then
      return 0
    end
  end
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[4])
return 1
`)

// deleteStatusGuarded removes the status only when it belongs to that launch and generation.
// KEYS[1] the status key; ARGV[1] the launch id, ARGV[2] the generation. Returns 1 when it removed.
var deleteStatusGuarded = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw then return 0 end
local ok, stored = pcall(cjson.decode, raw)
if not ok or type(stored) ~= 'table' then return 0 end
local storedLaunch = stored['launch_id']
if type(storedLaunch) ~= 'string' then storedLaunch = '' end
if storedLaunch ~= ARGV[1] or (tonumber(stored['generation']) or 0) ~= tonumber(ARGV[2]) then
  return 0
end
redis.call('DEL', KEYS[1])
return 1
`)

func (s *RedisAgentStatusStore) PutStatusGuarded(ctx context.Context, guildID, agentID string, status *AgentStatusJSON, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, fmt.Errorf("supervisor: agent status TTL must be positive")
	}
	b, err := json.Marshal(status)
	if err != nil {
		return false, fmt.Errorf("failed to marshal agent status: %w", err)
	}
	written, err := putStatusGuarded.Run(ctx, s.rdb, []string{statusKey(guildID, agentID)},
		string(b), status.Generation, status.State, ttl.Milliseconds()).Int()
	return written == 1, err
}

func (s *RedisAgentStatusStore) DeleteStatusGuarded(ctx context.Context, guildID, agentID, launchID string, generation int64) (bool, error) {
	removed, err := deleteStatusGuarded.Run(ctx, s.rdb, []string{statusKey(guildID, agentID)}, launchID, generation).Int()
	return removed == 1, err
}

func statusKey(guildID, agentID string) string {
	return fmt.Sprintf("forge:agent:status:%s:%s", guildID, agentID)
}
