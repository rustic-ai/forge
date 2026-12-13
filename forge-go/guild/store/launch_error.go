package store

import (
	"encoding/json"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SetGuildLaunchError puts a guild, and its manager's row, in error with the failure of one launch
// of its guild manager, but only for the launch the manager's live placement holds, or its latest
// one when none is live: a failure of any other launch leaves both alone and applied is false.
// Launch ids are names, not order (agent-state-authority.md, "Endpoints that decide a placement go
// to the leader"). A guild being stopped, or stopped, keeps its status. The manager's row may be
// missing (it is then skipped); a deleted one stays deleted.
//
// Only the leader writes it: the write runs under its token, and a stale token is refused with
// ErrNotLeader (agent-state-authority.md, "The token fences every write and command").
func (s *gormStore) SetGuildLaunchError(token int64, guildID, managerID, launchID string, lastError NullableJSON) (applied bool, err error) {
	err = s.fenced(token, func(tx *gorm.DB) error {
		var guild GuildModel
		if err := tx.Where("id = ?", guildID).First(&guild).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if guild.Status == GuildStatusStopping || guild.Status == GuildStatusStopped {
			return nil
		}
		held, found, err := placedLaunch(tx, guildID, managerID)
		if err != nil {
			return err
		}
		if found && held != launchID {
			return nil
		}
		if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).
			Updates(map[string]interface{}{"status": GuildStatusError, "last_error": lastError}).Error; err != nil {
			return err
		}
		if err := tx.Model(&AgentModel{}).
			Where("guild_id = ? AND id = ? AND status <> ?", guildID, managerID, AgentStatusDeleted).
			Updates(map[string]interface{}{"status": AgentStatusError, "last_error": lastError}).Error; err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

// ClearGuildLaunchError clears the guild's launch error when it was recorded for launchID, as a
// launch failed from silence and found running does. An error of another launch stays.
// Like SetGuildLaunchError, it runs under the leader's token.
func (s *gormStore) ClearGuildLaunchError(token int64, guildID, managerID, launchID string) (cleared bool, err error) {
	err = s.fenced(token, func(tx *gorm.DB) error {
		var guild GuildModel
		if err := tx.Where("id = ?", guildID).First(&guild).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if launchID == "" || lastErrorLaunchID(guild.LastError) != launchID {
			return nil
		}
		changes := map[string]interface{}{"last_error": NullableJSON(nil)}
		if guild.Status == GuildStatusError {
			changes["status"] = GuildStatusRunning
		}
		if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).Updates(changes).Error; err != nil {
			return err
		}
		if err := tx.Model(&AgentModel{}).Where("guild_id = ? AND id = ? AND status = ?", guildID, managerID, AgentStatusError).
			Updates(map[string]interface{}{"status": AgentStatusRunning, "last_error": NullableJSON(nil)}).Error; err != nil {
			return err
		}
		cleared = true
		return nil
	})
	return cleared, err
}

// placedLaunch is the launch the agent's live placement holds, or, with none live, its latest
// placement's by generation. Tombstones and reservations hold no launch of the agent's.
func placedLaunch(tx *gorm.DB, guildID, agentID string) (string, bool, error) {
	var rows []PlacementRow
	err := tx.Where("guild_id = ? AND agent_id = ? AND state NOT IN ?", guildID, agentID, []string{PlacementStopping, PlacementReserved}).
		Order(clause.OrderBy{Expression: clause.Expr{SQL: "CASE WHEN state IN (" + livePlacementStates + ") THEN 0 ELSE 1 END, generation DESC"}}).
		Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return "", false, err
	}
	return rows[0].LaunchID, true, nil
}

// clearGuildErrorForNewManagerLaunch forgets the guild's launch error as a new launch of its
// manager is accepted: the guild and the manager's row in error go back to pending launch.
func clearGuildErrorForNewManagerLaunch(tx *gorm.DB, guildID, managerID string) error {
	changes := map[string]interface{}{"last_error": NullableJSON(nil)}
	var guild GuildModel
	if err := tx.Where("id = ?", guildID).First(&guild).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if guild.LastError.IsNull() && guild.Status != GuildStatusError {
		return nil
	}
	if guild.Status == GuildStatusError {
		changes["status"] = GuildStatusPendingLaunch
	}
	if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).Updates(changes).Error; err != nil {
		return err
	}
	return tx.Model(&AgentModel{}).Where("guild_id = ? AND id = ? AND status = ?", guildID, managerID, AgentStatusError).
		Updates(map[string]interface{}{"status": AgentStatusPendingLaunch, "last_error": NullableJSON(nil)}).Error
}

func lastErrorLaunchID(lastError NullableJSON) string {
	if lastError.IsNull() {
		return ""
	}
	var failure struct {
		LaunchID string `json:"launch_id"`
	}
	if err := json.Unmarshal(lastError, &failure); err != nil {
		return ""
	}
	return failure.LaunchID
}

// ListStoppingGuildIDs lists the guilds whose row says stopping, in id order.
func (s *gormStore) ListStoppingGuildIDs() ([]string, error) {
	var ids []string
	err := s.db.Model(&GuildModel{}).Where("status = ?", GuildStatusStopping).Order("id").Pluck("id", &ids).Error
	return ids, err
}

// MarkGuildStopped records a stopping guild stopped once nothing of it remains (agent-state-
// authority.md, "The leader records a stopping guild stopped once nothing of it remains"). It runs
// under the leader's token, and changes only a row that still says stopping.
func (s *gormStore) MarkGuildStopped(token int64, guildID string) (applied bool, err error) {
	err = s.fenced(token, func(tx *gorm.DB) error {
		result := tx.Model(&GuildModel{}).Where("id = ? AND status = ?", guildID, GuildStatusStopping).
			Update("status", GuildStatusStopped)
		applied = result.RowsAffected > 0
		return result.Error
	})
	return applied, err
}
