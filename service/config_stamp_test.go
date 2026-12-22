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
// settings it lacks -- over the stored one (#1374).
func TestConfigSaveFromAStalePageIsRefused(t *testing.T) {
	s := lifecycleService(t)
	db := database.GetDB()
	stored := `{"route":{"final":"proxy","default_domain_resolver":"local"}}`
	if err := db.Create(&model.Setting{Key: "config", Value: stored}).Error; err != nil {
		t.Fatal(err)
	}
	stale := ConfigStamp(`{"route":{}}`)

	_, err := s.Save("config", "set", []byte(`{"route":{}}`), "", "admin", "localhost", stale)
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
	noUpdatesYet(t)
	page := time.Now().UnixMilli()

	s := ConfigService{}
	updated, current, err := s.CheckChanges(strconv.FormatInt(page, 10))
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("the first poll after a start did not reload")
	}
	if updated, _, _ := s.CheckChanges(strconv.FormatInt(current, 10)); updated {
		t.Fatal("a page loaded after the start reloads again")
	}
}

// noUpdatesYet puts the marks of the changes back to those of a new process.
func noUpdatesYet(t *testing.T) {
	t.Helper()
	last, previous := updates.last, updates.previous
	t.Cleanup(func() { updates.last, updates.previous = last, previous })
	updates.last, updates.previous = 0, 0
}

// A page that saves must not take a change of somebody else, which it has not
// loaded, for seen: its next poll would leave it out.
func TestSeenAfterSave(t *testing.T) {
	noUpdatesYet(t)
	s := ConfigService{}
	_, page, err := s.CheckChanges("")
	if err != nil {
		t.Fatal(err)
	}
	lu := func(at int64) string { return strconv.FormatInt(at, 10) }

	MarkUpdated() // its own save, in the same moment
	seen, ok := s.SeenAfterSave(lu(page))
	if !ok {
		t.Fatal("the page's own save makes it load everything again")
	}
	if updated, _, _ := s.CheckChanges(lu(seen)); updated {
		t.Fatal("nothing changed since the page's own save")
	}

	MarkUpdated() // somebody else's, then its own
	MarkUpdated()
	if _, ok = s.SeenAfterSave(lu(seen)); ok {
		t.Fatal("a change the page never loaded counts as seen")
	}
	if updated, _, _ := s.CheckChanges(lu(seen)); !updated {
		t.Fatal("the next poll leaves the change out")
	}
	if _, ok = s.SeenAfterSave(""); ok {
		t.Fatal("a caller that tells nothing cannot have seen everything")
	}
}

// A page of the process before this one still reloads once, also when it saves
// before it polls.
func TestFirstSaveAfterStartReloads(t *testing.T) {
	noUpdatesYet(t)
	page := time.Now().UnixMilli() - 60_000
	MarkUpdated()
	if _, ok := (&ConfigService{}).SeenAfterSave(strconv.FormatInt(page, 10)); ok {
		t.Fatal("the page takes the data of the earlier process for current")
	}
}

// Many changes at once do not take the marks ahead of the clock. The next
// process starts from it, and the pages of this one would hear of nothing until
// it has caught up.
func TestMarksStayWithTheClock(t *testing.T) {
	noUpdatesYet(t)
	s := ConfigService{}
	for range 600 {
		MarkUpdated()
	}
	page := strconv.FormatInt(updates.last, 10)
	time.Sleep(time.Second)
	updates.last, updates.previous = 0, 0 // the panel starts again
	if _, _, err := s.CheckChanges(""); err != nil {
		t.Fatal(err)
	}
	if updated, _, _ := s.CheckChanges(page); !updated {
		t.Error("a page of the process before does not load again")
	}
}

// An API client may send its own clock, in seconds, as it could before.
func TestChangesSinceATimeInSeconds(t *testing.T) {
	noUpdatesYet(t)
	s := ConfigService{}
	MarkUpdated()
	now := time.Now().Unix()
	for _, tc := range []struct {
		lu   int64
		want bool
	}{{now - 60, true}, {now + 1, false}} {
		if updated, _, _ := s.CheckChanges(strconv.FormatInt(tc.lu, 10)); updated != tc.want {
			t.Errorf("%d: updated=%v", tc.lu-now, updated)
		}
	}
}
