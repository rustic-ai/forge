package store

import (
	"encoding/json"
	"errors"

	"gorm.io/gorm"
)

// SetGuildLaunchError puts a guild in error with the failure of one launch of its guild manager,
// as a compare-and-swap on the failure's launch id: when the guild already records the failure of
// a newer launch, it is left alone and applied is false. Launch ids are ULIDs, so a newer launch
// sorts after an older one. A guild being stopped, or stopped, keeps its status.
func (s *gormStore) SetGuildLaunchError(guildID, launchID string, lastError NullableJSON) (applied bool, err error) {
	err = s.db.Transaction(func(tx *gorm.DB) error {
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
		if LaunchIsNewer(lastErrorLaunchID(guild.LastError), launchID) {
			return nil
		}
		if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).
			Updates(map[string]interface{}{"status": GuildStatusError, "last_error": lastError}).Error; err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

// LaunchIsNewer reports whether launch id a belongs to a launch started after launch id b. Only
// two ULIDs (26 characters) compare; any other pair is not ordered and reports false.
func LaunchIsNewer(a, b string) bool {
	if len(a) != 26 || len(b) != 26 {
		return false
	}
	return a > b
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
