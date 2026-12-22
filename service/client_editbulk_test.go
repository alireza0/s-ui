package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// The client list (GetAll) is loaded without the delay-start and auto-reset
// columns, and Edit Bulk saves rows of that list. The bulk edit used to zero
// those columns: a delay-start client never got an expiry, and an auto-reset
// client never had its usage reset again.
func TestEditBulkKeepsDelayStartAndPeriodicReset(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	const nextReset = int64(2_000_000)
	delayed := createClient(t, db, &model.Client{
		Name:       "from-first-use",
		Enable:     true,
		DelayStart: true,
		ResetDays:  30,
	})
	periodic := createClient(t, db, &model.Client{
		Name:      "monthly",
		Enable:    true,
		Volume:    1000,
		AutoReset: true,
		ResetDays: 30,
		NextReset: nextReset,
	})

	// What the dialog does: take the list rows, raise the volume, post them.
	rows, err := s.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	for i := range *rows {
		(*rows)[i].Volume += 500
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(db, "editbulk", data, "localhost"); err != nil {
		t.Fatalf("editbulk: %v", err)
	}

	got := reload(t, db, delayed.Id)
	if got.Volume != 500 {
		t.Errorf("the bulk edit was not saved: volume = %d, want 500", got.Volume)
	}
	if !got.DelayStart || got.ResetDays != 30 {
		t.Errorf("delayed start was erased: delay_start=%v reset_days=%d, want true/30", got.DelayStart, got.ResetDays)
	}

	got = reload(t, db, periodic.Id)
	if got.Volume != 1500 {
		t.Errorf("the bulk edit was not saved: volume = %d, want 1500", got.Volume)
	}
	if !got.AutoReset || got.ResetDays != 30 || got.NextReset != nextReset {
		t.Errorf("periodic reset was erased: auto_reset=%v reset_days=%d next_reset=%d, want true/30/%d",
			got.AutoReset, got.ResetDays, got.NextReset, nextReset)
	}

	// First use: the periodic job must still begin the 30 days from here.
	if err := db.Model(model.Client{}).Where("id = ?", delayed.Id).Update("up", 1).Error; err != nil {
		t.Fatal(err)
	}
	const now = int64(1_000_000)
	if _, _, err := s.ResetClients(db, now); err != nil {
		t.Fatalf("ResetClients: %v", err)
	}
	if got, want := reload(t, db, delayed.Id).Expiry, now+30*86400; got != want {
		t.Errorf("expiry after first use = %d, want %d", got, want)
	}
}

// The page's list lags behind the database: the stats job adds traffic without
// telling it, and a job run that sets an expiry may not reach it. A row loaded
// before those wrote expiry 0 back, which a used-up delayed start never sets
// again, and zero counters, which the save took for a usage reset.
func TestEditBulkFromAStaleListKeepsExpiryAndUsage(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	client := createClient(t, db, &model.Client{
		Name:   "busy",
		Enable: true,
		Volume: 1000,
	})
	rows, err := s.GetAll()
	if err != nil {
		t.Fatal(err)
	}

	// Since the list was loaded: traffic counted, an expiry set by the job.
	const expiry = int64(3_000_000)
	if err := db.Model(model.Client{}).Where("id = ?", client.Id).Updates(map[string]interface{}{"up": 300, "down": 400, "expiry": expiry}).Error; err != nil {
		t.Fatal(err)
	}

	for i := range *rows {
		(*rows)[i].Volume += 500
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(db, "editbulk", data, "localhost"); err != nil {
		t.Fatalf("editbulk: %v", err)
	}

	got := reload(t, db, client.Id)
	if got.Volume != 1500 {
		t.Errorf("the bulk edit was not saved: volume = %d, want 1500", got.Volume)
	}
	if got.Expiry != expiry {
		t.Errorf("expiry = %d, want %d", got.Expiry, expiry)
	}
	if got.Up != 300 || got.Down != 400 {
		t.Errorf("usage = %d/%d, want 300/400: a stale row was taken for a reset", got.Up, got.Down)
	}
}
