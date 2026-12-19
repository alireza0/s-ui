package database

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
)

// backupWithClient takes a backup, at version 1.6.2, that holds one client
// with the given config, then removes that client from the live database so
// that the two can be told apart.
func backupWithClient(t *testing.T, name, clientConfig string) []byte {
	t.Helper()
	if err := db.Create(&model.Setting{Key: "version", Value: "1.6.2"}).Error; err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Name: name, Enable: true, Config: json.RawMessage(clientConfig),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	backup, err := GetDb("")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(client).Error; err != nil {
		t.Fatal(err)
	}
	return backup
}

// By the time the migrations run, the import has closed the live pool and
// renamed the upload into place. The previous database came back only when
// the migration returned an error. When it panicked instead, gin recovered the
// panic and the panel went on with a closed pool, refusing every login with
// "sql: database is closed", and the next restart opened the upload.
func TestImportPutsTheDatabaseBackWhenTheMigrationPanics(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	backup := backupWithClient(t, "from-the-backup", `{}`)

	migrateDb = func() error { panic("a migration step panicked") }
	t.Cleanup(func() { migrateDb = migration.MigrateDb })

	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic must still reach the caller")
			}
		}()
		_, _ = importDB(uploadFile{bytes.NewReader(backup)})
	}()

	var clients int64
	if err := db.Model(&model.Client{}).Count(&clients).Error; err != nil {
		t.Fatalf("the database is unusable after the failed import: %v", err)
	}
	if clients != 0 {
		t.Errorf("the panel is running on the upload: %d client(s)", clients)
	}
	if left, _ := filepath.Glob(config.GetDBPath() + ".backup-*"); len(left) != 0 {
		t.Errorf("the previous database was not moved back: %v", left)
	}
	if _, err := os.Stat(config.GetDBPath()); err != nil {
		t.Error(err)
	}
}

// The input that brought the above to light: a client saved with
// "config": null has the four bytes `null` in its column, which parse to a nil
// map that the 1.6.3 step then wrote into. A backup holding such a client is
// restored, and migrated, like any other.
func TestImportOfBackupWithNullClientConfig(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	backup := backupWithClient(t, "someone", `null`)

	if _, err := importDB(uploadFile{bytes.NewReader(backup)}); err != nil {
		t.Fatalf("import: %v", err)
	}

	var restored model.Client
	if err := db.Where("name = ?", "someone").First(&restored).Error; err != nil {
		t.Fatalf("the client from the backup is missing: %v", err)
	}
	var restoredConfig map[string]json.RawMessage
	if err := json.Unmarshal(restored.Config, &restoredConfig); err != nil {
		t.Fatal(err)
	}
	if _, ok := restoredConfig["snell"]; !ok {
		t.Errorf("the migration did not reach the client: %s", restored.Config)
	}
}
