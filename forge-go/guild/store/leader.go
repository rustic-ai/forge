package store

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// ErrNotLeader is returned by a write fenced by a leader token that no longer holds the lease.
var ErrNotLeader = errors.New("store: not the leader: the lease token is no longer current")

// LeaderRow is the one row of the leader table.
type LeaderRow struct {
	Token      int64
	Holder     string
	APIAddress string
	// Expired is judged on the database's clock (always false on SQLite, which never compares).
	Expired bool
}

// LeaderStore keeps the one leader lease (agent-state-authority.md, "Several servers,
// leader-only"). Expiry is judged by the database, so server clocks don't matter; the token,
// raised by every acquisition, fences every write a leader makes.
type LeaderStore interface {
	// AcquireLeader takes the lease if it has expired (on SQLite, always) and returns the new token.
	AcquireLeader(holder, apiAddress string, ttl time.Duration) (token int64, acquired bool, err error)
	// RenewLeader extends the lease held under token; false means another replica acquired it.
	RenewLeader(token int64, ttl time.Duration) (bool, error)
	// ReleaseLeader ends the lease held under token; a deposed leader's release changes nothing.
	ReleaseLeader(token int64) error
	// GetLeader reads the lease.
	GetLeader() (LeaderRow, error)
	// NextAgentGenerationFenced mints a generation in a transaction fenced by token.
	NextAgentGenerationFenced(token int64, guildID, agentID string) (int64, error)
	// RaiseAgentGenerationFenced raises the agent's counter to at least generation, as adopting a
	// launch does, so no later mint repeats it.
	RaiseAgentGenerationFenced(token int64, guildID, agentID string, generation int64) error
}

// ensureLeaderTable creates the leader table and seeds its one row. Every replica runs it at start,
// at once on Postgres (under the migration's advisory lock), so every statement is safe to run
// concurrently. On Postgres the expiry is a TIMESTAMPTZ: a TIMESTAMP is read in each session's
// time zone, so two replicas whose sessions differ would judge one lease differently. A column
// created as TIMESTAMP by an earlier release is converted in place, reading its values in the
// session's zone as they were written.
func ensureLeaderTable(db *gorm.DB) error {
	expiry := "TIMESTAMP"
	if db.Name() == DriverPostgres {
		expiry = "TIMESTAMPTZ"
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS leader (
		id SMALLINT PRIMARY KEY CHECK (id = 1),
		token BIGINT NOT NULL,
		holder TEXT NOT NULL,
		api_address TEXT NOT NULL,
		expires_at ` + expiry + ` NOT NULL)`).Error; err != nil {
		return fmt.Errorf("create leader table: %w", err)
	}
	if db.Name() == DriverPostgres {
		if err := db.Exec(`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'leader' AND column_name = 'expires_at'
				AND data_type = 'timestamp without time zone'
			) THEN
				ALTER TABLE leader ALTER COLUMN expires_at TYPE TIMESTAMPTZ;
			END IF;
		END $$;`).Error; err != nil {
			return fmt.Errorf("convert the leader expiry to timestamptz: %w", err)
		}
	}
	if err := db.Exec(`INSERT INTO leader (id, token, holder, api_address, expires_at)
		VALUES (1, 0, '', '', '1970-01-01 00:00:00') ON CONFLICT (id) DO NOTHING`).Error; err != nil {
		return fmt.Errorf("seed leader row: %w", err)
	}
	return nil
}

func (s *gormStore) isPostgres() bool { return s.driver == DriverPostgres }

// dbIn is SQL for the database's now plus d.
func (s *gormStore) dbIn(d time.Duration) string {
	if s.isPostgres() {
		return fmt.Sprintf("now() + interval '%d milliseconds'", d.Milliseconds())
	}
	return fmt.Sprintf("datetime('now', '+%d seconds')", int64(d/time.Second))
}

func (s *gormStore) AcquireLeader(holder, apiAddress string, ttl time.Duration) (int64, bool, error) {
	if !s.isPostgres() {
		// One process owns SQLite: acquisition is unconditional.
		var tokens []int64
		err := s.db.Raw(`UPDATE leader SET token = token + 1, holder = ?, api_address = ?, expires_at = `+s.dbIn(ttl)+
			` WHERE id = 1 RETURNING token`, holder, apiAddress).Scan(&tokens).Error
		if err != nil || len(tokens) == 0 {
			return 0, false, err
		}
		return tokens[0], true, nil
	}
	// The time the lease stood expired, on the database's clock; none for the seeded row.
	var rows []struct {
		Token      int64
		Leaderless float64
	}
	err := s.db.Raw(`WITH old AS (SELECT token, expires_at FROM leader WHERE id = 1)
		UPDATE leader SET token = leader.token + 1, holder = ?, api_address = ?, expires_at = `+s.dbIn(ttl)+`
		WHERE id = 1 AND expires_at < now()
		RETURNING leader.token AS token,
			(SELECT CASE WHEN old.token = 0 THEN 0 ELSE GREATEST(0, EXTRACT(EPOCH FROM now() - old.expires_at)) END FROM old)::float8 AS leaderless`,
		holder, apiAddress).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return 0, false, err
	}
	telemetry.AddLeaderlessSeconds(rows[0].Leaderless)
	return rows[0].Token, true, nil
}

func (s *gormStore) RenewLeader(token int64, ttl time.Duration) (bool, error) {
	res := s.db.Exec(`UPDATE leader SET expires_at = `+s.dbIn(ttl)+` WHERE token = ?`, token)
	return res.RowsAffected == 1, res.Error
}

func (s *gormStore) ReleaseLeader(token int64) error {
	now := "datetime('now', '-1 seconds')"
	if s.isPostgres() {
		now = "now()"
	}
	return s.db.Exec(`UPDATE leader SET expires_at = `+now+` WHERE token = ?`, token).Error
}

func (s *gormStore) GetLeader() (LeaderRow, error) {
	expired := "0"
	if s.isPostgres() {
		expired = "expires_at < now()"
	}
	var row LeaderRow
	err := s.db.Raw(`SELECT token, holder, api_address AS api_address, `+expired+` AS expired FROM leader WHERE id = 1`).
		Row().Scan(&row.Token, &row.Holder, &row.APIAddress, &row.Expired)
	return row, err
}

// fenced runs fn in a transaction that first checks the token. On Postgres the check takes a share
// lock on the leader row, so an acquisition waits until this transaction commits and the new
// leader's load sees its writes; a check inside the write statement alone is no fence under READ
// COMMITTED. On SQLite the single connection serializes writers, and the check is the first
// statement of the same transaction.
func (s *gormStore) fenced(token int64, fn func(tx *gorm.DB) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		query := `SELECT token FROM leader WHERE token = ?`
		if s.isPostgres() {
			query += ` FOR SHARE`
		}
		var tokens []int64
		if err := tx.Raw(query, token).Scan(&tokens).Error; err != nil {
			return err
		}
		if len(tokens) == 0 {
			telemetry.AddLeaderTokenRefusal()
			return ErrNotLeader
		}
		return fn(tx)
	})
}

func (s *gormStore) NextAgentGenerationFenced(token int64, guildID, agentID string) (int64, error) {
	var generation int64
	err := s.fenced(token, func(tx *gorm.DB) error {
		var err error
		generation, err = nextAgentGeneration(tx, guildID, agentID)
		return err
	})
	return generation, err
}

func (s *gormStore) RaiseAgentGenerationFenced(token int64, guildID, agentID string, generation int64) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO agent_generations (guild_id, agent_id, generation) VALUES (?, ?, ?)
			ON CONFLICT (guild_id, agent_id) DO UPDATE SET generation = CASE
				WHEN agent_generations.generation < excluded.generation THEN excluded.generation
				ELSE agent_generations.generation END`, guildID, agentID, generation).Error
	})
}

// ResetLeaderForTest expires the lease and zeroes its token, so tests against a shared Postgres
// start from no leader. It is for tests only.
func ResetLeaderForTest(s Store) error {
	g, ok := s.(*gormStore)
	if !ok {
		return errors.New("store: not a gorm store")
	}
	return g.db.Exec(`UPDATE leader SET token = 0, holder = '', api_address = '', expires_at = '1970-01-01 00:00:00' WHERE id = 1`).Error
}

// SetLeaderExpiryTypeForTest recreates the leader table with its expiry of the given SQL type, as
// an earlier release created it. It is for tests only.
func SetLeaderExpiryTypeForTest(s Store, sqlType string) error {
	g, ok := s.(*gormStore)
	if !ok {
		return errors.New("store: not a gorm store")
	}
	return g.db.Exec(`ALTER TABLE leader ALTER COLUMN expires_at TYPE ` + sqlType).Error
}

// LeaderExpiryTypeForTest reads the leader expiry's column type on Postgres. It is for tests only.
func LeaderExpiryTypeForTest(s Store) (string, error) {
	g, ok := s.(*gormStore)
	if !ok {
		return "", errors.New("store: not a gorm store")
	}
	var kind string
	err := g.db.Raw(`SELECT data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'leader' AND column_name = 'expires_at'`).Row().Scan(&kind)
	return kind, err
}
