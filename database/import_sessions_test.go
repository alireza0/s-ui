package database

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func sessionTokens(t *testing.T) []string {
	t.Helper()
	var tokens []string
	if err := db.Model(&model.Session{}).Order("token").Pluck("token", &tokens).Error; err != nil {
		t.Fatal(err)
	}
	return tokens
}

// Who is signed in belongs to the running panel, and a restore must not change
// it. The page that asked for the restore has to stay signed in to follow the
// restart (#1374). And a session that comes with the upload must not become
// valid through it: a backup carries none, a copy of the database file does.
func TestImportKeepsTheLiveSessions(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Session{Token: "live", Username: "admin", Expiry: 1 << 40}).Error; err != nil {
		t.Fatal(err)
	}

	uploads := map[string]func(t *testing.T, path string){
		"a backup": func(t *testing.T, path string) {},
		"a backup from before there were sessions": func(t *testing.T, path string) {
			editUpload(t, path, func(upload *gorm.DB) error {
				return upload.Migrator().DropTable(&model.Session{})
			})
		},
		"a copy of a database that has sessions": func(t *testing.T, path string) {
			editUpload(t, path, func(upload *gorm.DB) error {
				return upload.Create(&model.Session{Token: "ended-long-ago", Username: "admin", Expiry: 1 << 40}).Error
			})
		},
	}
	for name, prepare := range uploads {
		t.Run(name, func(t *testing.T) {
			backup, err := GetDb("")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "upload.db")
			if err := os.WriteFile(path, backup, 0o600); err != nil {
				t.Fatal(err)
			}
			prepare(t, path)
			upload, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := importDB(uploadFile{bytes.NewReader(upload)}); err != nil {
				t.Fatalf("import: %v", err)
			}
			if got := sessionTokens(t); len(got) != 1 || got[0] != "live" {
				t.Errorf("sessions after the import = %v, want only the live one", got)
			}
		})
	}
}

func editUpload(t *testing.T, path string, edit func(upload *gorm.DB) error) {
	t.Helper()
	upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if sqlDB, e := upload.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()
	if err := edit(upload); err != nil {
		t.Fatal(err)
	}
}
