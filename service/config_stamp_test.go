package service

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// A page left open across a restore, or in another tab, holds an older config.
// Its save must be refused instead of writing that config -- and the routing
// rules it lacks -- over the stored one (#1374).
func TestConfigSaveFromAStalePageIsRefused(t *testing.T) {
	s := lifecycleService(t)
	db := database.GetDB()
	stored := `{"route":{"rules":[{"action":"sniff"},{"outbound":"proxy","domain":["example.com"]}]}}`
	if err := db.Create(&model.Setting{Key: "config", Value: stored}).Error; err != nil {
		t.Fatal(err)
	}
	stale := ConfigStamp(`{"route":{"rules":[]}}`)

	_, err := s.Save("config", "set", []byte(`{"route":{"rules":[]}}`), "", "admin", "localhost", stale)
	if !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("save from a stale page: got %v, want ErrConfigChanged", err)
	}
	var row model.Setting
	if err := db.Where("key = ?", "config").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Value != stored {
		t.Fatalf("the refused save still wrote the config: %s", row.Value)
	}

	settings := SettingService{}
	if err := settings.checkConfigBase(db, ConfigStamp(stored)); err != nil {
		t.Errorf("a page loaded with the stored config is refused: %v", err)
	}
	if err := settings.checkConfigBase(db, ""); err != nil {
		t.Errorf("a caller that sends no stamp is refused: %v", err)
	}
}

// With no config row yet, the page was loaded with the default config.
func TestConfigBaseOfTheDefaultConfig(t *testing.T) {
	lifecycleService(t)
	settings := SettingService{}
	if err := settings.checkConfigBase(database.GetDB(), ConfigStamp(defaultValueMap["config"])); err != nil {
		t.Errorf("default config: %v", err)
	}
}

// The first poll after the process starts reloads the page: it was loaded from
// an earlier process whose data may have been replaced by a restore, whose
// changes log says nothing newer than the page.
func TestFirstPollAfterStartReloads(t *testing.T) {
	prev := LastUpdate
	t.Cleanup(func() { LastUpdate = prev })
	LastUpdate = 0
	page := time.Now().Unix()

	s := ConfigService{}
	updated, err := s.CheckChanges(strconv.FormatInt(page, 10))
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("the first poll after a start did not reload")
	}
	if updated, _ := s.CheckChanges(strconv.FormatInt(LastUpdate, 10)); updated {
		t.Fatal("a page loaded after the start reloads again")
	}
}
