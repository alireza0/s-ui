package service

import (
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// failCommits lets every statement of a transaction that records a change
// succeed and only its commit fail, which is what a full disk looks like. A
// deferred foreign key does that: it is not checked before the commit.
func failCommits(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// The pragma holds for one connection only, so there must be just one
	sqlDB.SetMaxOpenConns(1)
	for _, stmt := range []string{
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE commit_parent (id INTEGER PRIMARY KEY)",
		"CREATE TABLE commit_child (parent_id INTEGER REFERENCES commit_parent(id) DEFERRABLE INITIALLY DEFERRED)",
		"CREATE TRIGGER fail_commit AFTER INSERT ON changes BEGIN INSERT INTO commit_child VALUES (1); END",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// Save used to commit in a deferred function that had no way to return the
// error, only to log it: a change the database never took was reported to the
// operator as saved.
func TestSaveReportsAFailedCommit(t *testing.T) {
	s := lifecycleService(t)
	failCommits(t)

	objs, err := s.Save("outbounds", "new", []byte(`{"type":"direct","tag":"direct-2"}`), "", "admin", "localhost", "")
	if err == nil {
		t.Fatalf("a save whose commit failed was answered with success: %v", objs)
	}
	if objs != nil {
		t.Errorf("a save whose commit failed named objects to reload: %v", objs)
	}

	var count int64
	if err := database.GetDB().Model(model.Outbound{}).Where("tag = ?", "direct-2").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Error("the outbound is stored after a failed commit")
	}
}

// The core receives a change ahead of the commit. If the commit then fails,
// the core must return to what the database holds, because the operator is
// told that nothing was saved.
func TestFailedCommitRevertsTheCore(t *testing.T) {
	s := lifecycleService(t)
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = corePtr.Stop() })
	failCommits(t)

	if _, err := s.Save("outbounds", "new", []byte(`{"type":"direct","tag":"direct-2"}`), "", "admin", "localhost", ""); err == nil {
		t.Fatal("a save whose commit failed was answered with success")
	}
	box := corePtr.GetInstance()
	if box == nil {
		t.Fatal("the core is not running after a failed commit")
	}
	if _, found := box.Outbound().Outbound("direct-2"); found {
		t.Error("the core still has an outbound that was not saved")
	}
}

// The expiry job dropped the result of its commit in the same way.
func TestDepleteClientsReportsAFailedCommit(t *testing.T) {
	s := lifecycleService(t)
	db := database.GetDB()
	expired := model.Client{Enable: true, Name: "expired", Expiry: 1, Inbounds: []byte("[1]")}
	if err := db.Create(&expired).Error; err != nil {
		t.Fatal(err)
	}
	failCommits(t)

	ids, err := s.ClientService.DepleteClients()
	if err == nil {
		t.Fatalf("a run whose commit failed was answered with success: %v", ids)
	}

	var enabled bool
	if err := db.Model(model.Client{}).Where("name = ?", "expired").Pluck("enable", &enabled).Error; err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Error("the client is disabled after a failed commit")
	}
}
