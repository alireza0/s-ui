package database

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// gorm drops or alters a column by rebuilding the table from the CREATE TABLE
// text kept in the file, and in an upload that text is whatever its author
// wrote. The fields are joined up again minus the newline that closed the line
// comment, which lets the block comment open and its contents execute: first a
// COMMIT, then an ATTACH creating a file anywhere the panel's user can write.
// Each route into the rebuild has a case, and neither may be reached at all.
func TestImportRefusesSchemaThatRebuildsIntoStatements(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		// settings inserts the version row or leaves it out, choosing the route.
		settings string
		// tls opens the table and stops at the line comment.
		tls string
	}{
		{
			// Without a version the legacy migrations run; 1.2 drops tls.inbounds.
			name:     "DropColumn in the 1.2 migration",
			settings: "INSERT INTO settings (key, value) VALUES ('uploaded', 'yes')",
			tls:      "CREATE TABLE tls (id integer PRIMARY KEY, name text --\n, `inbounds` text",
		},
		{
			// At the current version nothing migrates, but tls.name is of the
			// wrong type and AutoMigrate alters it.
			name:     "AlterColumn in AutoMigrate",
			settings: "INSERT INTO settings (key, value) VALUES ('uploaded', 'yes'), ('version', '" + config.GetVersion() + "')",
			tls:      "CREATE TABLE tls (id integer PRIMARY KEY AUTOINCREMENT --\n, `name` integer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			planted := filepath.Join(dir, "planted")
			uploadPath := filepath.Join(dir, "upload.db")
			upload, err := gorm.Open(sqlite.Open(uploadPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range []string{
				"CREATE TABLE settings (id integer PRIMARY KEY, key text, value text)",
				tc.settings,
				"CREATE TABLE clients (id integer PRIMARY KEY, name text)",
				"CREATE TABLE inbounds (id integer PRIMARY KEY, tag text)",
				"CREATE TABLE changes (id integer PRIMARY KEY, actor text, obj blob)",
				tc.tls + ", /* (\n" +
					");\n" +
					"COMMIT;\n" +
					"ATTACH DATABASE '" + planted + "' AS host;\n" +
					"CREATE TABLE host.t (line text);\n" +
					"CREATE TABLE scratch (y integer, -- ) */\n" +
					"x integer)",
			} {
				if err := upload.Exec(stmt).Error; err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			if sqlDB, err := upload.DB(); err == nil {
				sqlDB.Close()
			}
			contents, err := os.ReadFile(uploadPath)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := importDB(uploadFile{bytes.NewReader(contents)}); err == nil {
				t.Error("the import was accepted")
			}
			if _, err := os.Stat(planted); !os.IsNotExist(err) {
				t.Errorf("the import created a file outside the database folder (stat: %v)", err)
			}
			if got := settingValues(t, "uploaded"); len(got) != 0 {
				t.Errorf("the refused upload replaced the live database: %v", got)
			}
		})
	}
}
