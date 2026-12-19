package service

import (
	"strconv"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// Rows per DELETE when old entries are pruned, so the daily cleanup does not
// hold the write lock past the busy timeout on a log the deplete job has grown
// by thousands of rows.
const delOldChangesChunk = 5000

// changesLogEnabled reads the changesLog setting through tx, so a settings save
// that turns the log off is itself left out, and one that turns it on is kept.
// An unreadable value keeps the log, as before the setting existed.
func changesLogEnabled(tx *gorm.DB) bool {
	var setting model.Setting
	value := defaultValueMap["changesLog"]
	if err := tx.Model(model.Setting{}).Where("key = ?", "changesLog").Limit(1).Find(&setting).Error; err == nil && setting.Key != "" {
		value = setting.Value
	}
	enabled, err := strconv.ParseBool(value)
	return err != nil || enabled
}

// recordChanges writes entries to the changes log unless the operator turned it
// off. Callers still move LastUpdate themselves: open pages reload from it, not
// from this table.
func recordChanges(tx *gorm.DB, changes ...model.Changes) error {
	if len(changes) == 0 || !changesLogEnabled(tx) {
		return nil
	}
	return tx.Model(model.Changes{}).CreateInBatches(&changes, changesInsertBatch).Error
}

// DelChanges empties the changes log. Nothing reads it back but the log view.
// A DELETE with no WHERE lets SQLite drop the rows without visiting each one.
func (s *ConfigService) DelChanges() error {
	return database.GetDB().Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&model.Changes{}).Error
}

// DelOldChanges drops entries older than the changesAge setting, in bounded
// chunks. It reads the setting on every run, so a saved age applies without a
// panel restart; 0 keeps every entry.
func (s *ConfigService) DelOldChanges() (int, error) {
	days, err := s.SettingService.getInt("changesAge")
	if err != nil || days <= 0 {
		return days, err
	}
	oldTime := time.Now().AddDate(0, 0, -days).Unix()
	db := database.GetDB()
	for {
		res := db.Where("id IN (?)",
			db.Model(model.Changes{}).Select("id").Where("date_time < ?", oldTime).Limit(delOldChangesChunk),
		).Delete(model.Changes{})
		if res.Error != nil {
			return days, res.Error
		}
		if res.RowsAffected < delOldChangesChunk {
			return days, nil
		}
	}
}
