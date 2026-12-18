package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func tokenTestDB(t *testing.T) {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := database.GetDB().DB(); err == nil {
			sqlDB.Close()
		}
	})
}

// The session keeps the old username when its user is renamed, so AddToken
// can be called with a name no user has. It has to fail, and store nothing,
// rather than save a token with user_id 0.
func TestAddTokenUnknownUser(t *testing.T) {
	tokenTestDB(t)
	s := &UserService{}

	// A fresh database has admin/admin; after the rename nobody is called admin.
	if err := s.ChangePass("admin", "admin", "boss", "Str0ngPassw0rd"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddToken("admin", 0, "orphan"); err == nil {
		t.Fatal("AddToken succeeded for a user that does not exist")
	}
	var count int64
	if err := database.GetDB().Model(model.Tokens{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%d token rows stored for a user that does not exist", count)
	}

	if _, err := s.AddToken("boss", 0, "owned"); err != nil {
		t.Fatalf("AddToken for the renamed user: %v", err)
	}
}

// LoadTokens used to panic on a token row without a user, both when the panel
// started and on each reload. Earlier versions could store such rows and a
// restored backup can contain them. The row is left out and the rest load.
func TestLoadTokensSkipsOrphan(t *testing.T) {
	tokenTestDB(t)
	s := &UserService{}

	valid, err := s.AddToken("admin", 0, "valid")
	if err != nil {
		t.Fatal(err)
	}
	orphan := &model.Tokens{Token: "orphan-token", UserId: 0}
	if err := database.GetDB().Omit("User").Create(orphan).Error; err != nil {
		t.Fatal(err)
	}

	raw, err := s.LoadTokens()
	if err != nil {
		t.Fatal(err)
	}
	var loaded []struct {
		Token    string `json:"token"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Token != valid || loaded[0].Username != "admin" {
		t.Fatalf("loaded tokens = %+v, want only the admin token", loaded)
	}
}
