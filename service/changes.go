package service

import (
	"strconv"
	"sync"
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

// updates.last stands for the last change to what api/load hands out, and
// previous for the one before it. Both are times in milliseconds, except that two
// changes never get the same one. They have to stay with the clock: the next
// process of the panel starts from it, with the pages of this one still open.
// A page keeps the last its data is from
// and sends it back as lu, to be told whether there is anything newer.
var updates struct {
	sync.Mutex
	last, previous int64
}

// MarkUpdated makes every open page load its data again. It is called once the
// change is stored: a page that loads in between would take the old data for
// the new.
func MarkUpdated() {
	at := time.Now().UnixMilli()
	updates.Lock()
	defer updates.Unlock()
	if updates.last == 0 {
		// The first change of this process, see CheckChanges: no page has
		// loaded from it yet.
		updates.previous = at
	} else {
		updates.previous = updates.last
	}
	updates.last = max(at, updates.last+1)
}

// covers tells whether lu is not older than mark. An API client may send the time
// by its own clock, in seconds.
func covers(lu int64, mark int64) bool {
	const firstMilli = 1e12 // in 2001, or in seconds the year 33658
	if lu < firstMilli {
		mark /= 1000
	}
	return mark <= lu
}

// CheckChanges tells whether something changed since lu, and what the page has
// to send as its next lu. That is taken ahead of the data the page is given, so
// a change that comes in between is found by the next poll.
func (s *ConfigService) CheckChanges(lu string) (updated bool, current int64, err error) {
	var intLu int64
	if lu != "" {
		if intLu, err = strconv.ParseInt(lu, 10, 64); err != nil {
			return false, 0, err
		}
	}
	updates.Lock()
	defer updates.Unlock()
	if updates.last == 0 {
		// The first poll since this process started. Its page was loaded from
		// an earlier process, whose data may since have been replaced -- by a
		// restore, say, whose changes log says nothing newer than the page
		// (#1374) -- so every page reloads once.
		updates.last = time.Now().UnixMilli()
		updates.previous = updates.last
		return true, updates.last, nil
	}
	return lu == "" || !covers(intLu, updates.last), updates.last, nil
}

// SeenAfterSave is what a page sends as its next lu once its own save went
// through: the save itself, if that is all that changed since lu. If not, the
// page has yet to hear of a change somebody else made, and it is false: the
// page keeps the lu it has, and its next poll brings everything.
func (s *ConfigService) SeenAfterSave(lu string) (int64, bool) {
	intLu, err := strconv.ParseInt(lu, 10, 64)
	updates.Lock()
	defer updates.Unlock()
	return updates.last, err == nil && covers(intLu, updates.previous)
}

// recordChanges writes entries to the changes log unless the operator turned it
// off. Callers still call MarkUpdated themselves: open pages reload from it, not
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
