package migration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// tls.inbounds and changes.index are removed by the 1.2 step, possibly from a
// database somebody uploaded. The tls schema here hides statements in its
// comments: when gorm's DropColumn put the stored CREATE TABLE back together
// the newline closing the line comment was lost, the block comment came open
// and what it held was executed. Both columns have to disappear, the rows
// have to survive, and nothing of the stored text may be run.
func TestLegacyColumnsAreDroppedWithoutRunningTheStoredSchema(t *testing.T) {
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	planted := filepath.Join(t.TempDir(), "planted")

	db := reopenDB(t)
	defer closeDB(t, db)
	for _, stmt := range []string{
		"CREATE TABLE tls (id integer PRIMARY KEY, name text --\n" +
			", `inbounds` text, /* (\n" +
			");\n" +
			"COMMIT;\n" +
			"ATTACH DATABASE '" + planted + "' AS host;\n" +
			"CREATE TABLE host.t (line text);\n" +
			"CREATE TABLE scratch (y integer, -- ) */\n" +
			"server blob, client blob)",
		`INSERT INTO tls (name, inbounds, server, client) VALUES ('site', '["in"]', CAST('{}' AS BLOB), CAST('{"insecure":true,"alpn":["h2"]}' AS BLOB))`,
		"CREATE TABLE `changes` (`id` integer PRIMARY KEY AUTOINCREMENT,`actor` text,`obj` blob,`index` integer)",
		"INSERT INTO changes (actor, `index`) VALUES ('admin', 1)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// Inside a transaction, the way MigrateDb calls these.
	tx := db.Begin()
	if err := migrateTls(tx); err != nil {
		t.Fatalf("migrateTls: %v", err)
	}
	if err := migrateChanges(tx); err != nil {
		t.Fatalf("migrateChanges: %v", err)
	}
	// Losing the version row sends a database that is already past 1.2
	// through this step once more, with no column left to remove.
	if err := migrateChanges(tx); err != nil {
		t.Fatalf("migrateChanges without the column: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(planted); !os.IsNotExist(err) {
		t.Errorf("the schema's comment was run as SQL (stat: %v)", err)
	}
	if db.Migrator().HasColumn(&model.Tls{}, "inbounds") {
		t.Error("tls.inbounds is still there")
	}
	if db.Migrator().HasColumn(&model.Changes{}, "index") {
		t.Error("changes.index is still there")
	}
	var tls model.Tls
	if err := db.First(&tls).Error; err != nil {
		t.Fatal(err)
	}
	if tls.Name != "site" || string(tls.Client) != "{\n  \"insecure\": true\n}" {
		t.Errorf("tls row after the migration: name %q, client %s", tls.Name, tls.Client)
	}
	var changes int64
	if err := db.Model(&model.Changes{}).Where("actor = ?", "admin").Count(&changes).Error; err != nil {
		t.Fatal(err)
	}
	if changes != 1 {
		t.Errorf("changes rows after the migration: %d, want 1", changes)
	}
}
