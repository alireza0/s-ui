package database

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
)

// A backup from another server can name a listen address this host does not
// have, or a port something holds here. The app could not start on it, and
// every start after that failed too, until the database was repaired from a
// shell. RevertImport puts the previous database back for the restart.
func TestRevertImportBringsThePreviousDatabaseBack(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ImportSettled)
	backup := backupWithClient(t, "from-the-backup", `{}`)
	if err := db.Create(&model.Setting{Key: "marker", Value: "live"}).Error; err != nil {
		t.Fatal(err)
	}

	if RevertImport() {
		t.Fatal("reverted with no import to revert")
	}
	if _, err := importDB(uploadFile{bytes.NewReader(backup)}); err != nil {
		t.Fatalf("import: %v", err)
	}
	var clients int64
	db.Model(&model.Client{}).Count(&clients)
	if clients != 1 {
		t.Fatalf("the import is not live: %d clients", clients)
	}

	if !RevertImport() {
		t.Fatal("the import was not reverted")
	}
	var marker model.Setting
	if err := db.Where("key = ?", "marker").First(&marker).Error; err != nil {
		t.Fatalf("the previous database is not back: %v", err)
	}
	db.Model(&model.Client{}).Count(&clients)
	if clients != 0 {
		t.Errorf("still on the import: %d clients", clients)
	}
	if kept, _ := filepath.Glob(config.GetDBPath() + ".failed-import-*"); len(kept) != 1 {
		t.Errorf("the failed import is not kept: %v", kept)
	}
	if RevertImport() {
		t.Error("the same import was reverted twice")
	}
}
