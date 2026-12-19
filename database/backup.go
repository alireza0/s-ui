package database

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func GetDb(exclude string) ([]byte, error) {
	excluded := make(map[string]bool)
	for _, name := range strings.Split(exclude, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			excluded[name] = true
		}
	}

	// CreateTemp, not a hand-built timestamp: two downloads in the same period
	// used to render the same name and delete the file from under each other.
	dir, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, config.GetName()+"-backup-*.db")
	if err != nil {
		return nil, err
	}
	dbPath := tmp.Name()
	// SQLite opens the path itself; this handle only reserves the name.
	tmp.Close()
	defer os.Remove(dbPath)

	backupDb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	backupClosed := false
	closeBackup := func() {
		if backupClosed {
			return
		}
		backupClosed = true
		if sqlDB, e := backupDb.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}
	defer closeBackup()

	// Same list InitDB migrates, so no table can be live but unbacked-up.
	if err = backupDb.AutoMigrate(schemaModels()...); err != nil {
		return nil, err
	}

	for _, t := range schema() {
		if excluded[t.name] || t.copyRows == nil {
			continue
		}
		if err := t.copyRows(db, backupDb); err != nil {
			return nil, common.NewErrorf("backing up %s: %v", t.name, err)
		}
	}

	// Fold the WAL in, or the bytes read below miss whatever is still in it.
	if err = backupDb.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error; err != nil {
		return nil, err
	}
	closeBackup()

	return os.ReadFile(dbPath)
}

// ImportDB replaces the live database with the upload and restarts the app.
// It returns the TLS settings it had to clear because this server cannot load
// the certificate they point at (see clearUnusableTLS).
func ImportDB(file multipart.File) ([]string, error) {
	cleared, err := importDB(file)
	if err != nil {
		return nil, err
	}

	// Restart app
	if err = SendSighup(); err != nil {
		return cleared, common.NewErrorf("Error restarting app: %v", err)
	}

	return cleared, nil
}

// importMu serializes imports. They all share the live database file, the
// .temp copy of the upload and, inside one second, the name the replaced
// database is saved under, so two running together move and remove files the
// other one is still working on.
var importMu sync.Mutex

// migrateDb is a variable so that a test can swap the migration for its own.
var migrateDb = migration.MigrateDb

func importDB(file multipart.File) ([]string, error) {
	importMu.Lock()
	defer importMu.Unlock()

	// Check if the file is a SQLite database
	isValidDb, err := IsSQLiteDB(file)
	if err != nil {
		return nil, common.NewErrorf("Error checking db file format: %v", err)
	}
	if !isValidDb {
		return nil, common.NewError("Invalid db file format")
	}

	// Reset the file reader to the beginning
	if _, err = file.Seek(0, 0); err != nil {
		return nil, common.NewErrorf("Error resetting file reader: %v", err)
	}

	dbPath := config.GetDBPath()
	tempPath := fmt.Sprintf("%s.temp", dbPath)
	if err = os.RemoveAll(tempPath); err != nil {
		return nil, common.NewErrorf("Error removing existing temporary db file: %v", err)
	}

	// Everything up to the rename works on the upload alone, and the live pool
	// stays open: closing it here means a failed import breaks every later
	// query with "sql: database is closed" until someone restarts the service.
	tempFile, err := os.Create(tempPath)
	if err != nil {
		return nil, common.NewErrorf("Error creating temporary db file: %v", err)
	}
	_, err = io.Copy(tempFile, file)
	tempFile.Close()
	if err != nil {
		os.Remove(tempPath)
		return nil, common.NewErrorf("Error saving db: %v", err)
	}
	defer os.Remove(tempPath)

	// The header check above passes for any SQLite file at all, including a
	// browser profile. Importing one of those replaces the live database and
	// then crashes the migration, into a systemd restart loop.
	if err = validateImport(tempPath); err != nil {
		return nil, err
	}

	cleared, err := clearUnusableTLS(tempPath)
	if err != nil {
		return nil, err
	}

	if err = keepSessions(tempPath); err != nil {
		return nil, err
	}

	// Renaming out from under a -wal/-shm pair leaves those sidecars beside the
	// imported file, and SQLite recovers the wrong database's pages into it.
	if sqlDB, e := db.DB(); e == nil {
		_ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error
		_ = sqlDB.Close()
	}
	removeSidecars(dbPath)

	// Keep the pre-import database, timestamped, so a bad import is recoverable.
	fallbackPath := freeFallbackPath(dbPath)
	if err = os.Rename(dbPath, fallbackPath); err != nil {
		reopen(dbPath)
		return nil, common.NewErrorf("Error backing up current db file: %v", err)
	}

	if err = os.Rename(tempPath, dbPath); err != nil {
		if errRename := os.Rename(fallbackPath, dbPath); errRename != nil {
			return nil, common.NewErrorf("Error moving db file and restoring fallback: %v", errRename)
		}
		reopen(dbPath)
		return nil, common.NewErrorf("Error moving db file: %v", err)
	}

	// The swap is done: the live pool is closed and s-ui.db is the upload. Any
	// way out of here that does not keep the upload must bring the previous
	// database back, and a panic is one of those ways: gin recovers it, so the
	// panel would stay up answering "sql: database is closed" until a restart,
	// and would then open the upload. Hence a defer and not a call per branch.
	adopted := false
	defer func() {
		if !adopted {
			// A pool InitDB opened on the upload must not stay on it while
			// the previous database is moved back. Closing twice is harmless.
			if sqlDB, e := db.DB(); e == nil {
				_ = sqlDB.Close()
			}
			restoreFallback(dbPath, fallbackPath)
		}
	}()

	if err = migrateDb(); err != nil {
		return nil, common.NewErrorf("Error migrating db: %v", err)
	}
	if err = InitDB(dbPath); err != nil {
		return nil, common.NewErrorf("Error initialising imported db: %v", err)
	}
	if _, err = stripImportedHostOptions(db); err != nil {
		return nil, common.NewErrorf("Error checking imported db: %v", err)
	}
	adopted = true

	importedMu.Lock()
	importedFrom = fallbackPath
	importedMu.Unlock()
	logger.Info("database imported; previous database kept at ", fallbackPath)
	return cleared, nil
}

// importedFrom is where the database an import replaced was kept, until the
// app has come up on the import.
var (
	importedMu   sync.Mutex
	importedFrom string
)

// RevertImport puts back the database the last import replaced, for an app
// that could not start on the import, and reports whether there was one. A
// backup from another server may name a listen address this host does not
// have, or a port something else holds here; started on it, the panel exited,
// and every start after that failed the same way until someone repaired the
// database from a shell. The import that failed is kept beside it.
func RevertImport() bool {
	importedMu.Lock()
	fallbackPath := importedFrom
	importedFrom = ""
	importedMu.Unlock()
	if fallbackPath == "" {
		return false
	}
	importMu.Lock()
	defer importMu.Unlock()

	dbPath := config.GetDBPath()
	if sqlDB, e := db.DB(); e == nil {
		_ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error
		_ = sqlDB.Close()
	}
	removeSidecars(dbPath)
	failedPath := freeTimestampedPath(dbPath, "failed-import")
	if err := os.Rename(dbPath, failedPath); err != nil {
		logger.Error("unable to set the imported database aside: ", err)
		reopen(dbPath)
		return false
	}
	restoreFallback(dbPath, fallbackPath)
	logger.Warning("the app did not start on the imported database; the previous one is back, the import is kept at ", failedPath)
	return true
}

// ImportSettled forgets the database the last import replaced, once the app
// has started on the import.
func ImportSettled() {
	importedMu.Lock()
	importedFrom = ""
	importedMu.Unlock()
}

// keepSessions replaces whatever sessions the database at path holds with the
// ones the running panel has, so that they are still there once that file has
// become the live database.
//
// Who is signed in is a matter of this panel, not of the file being restored.
// The page that started the restore must come through it signed in: otherwise
// its next poll sends it to the login form before it has told the operator
// where the panel comes back (#1374). Nor may a restore revive a session that
// was ended after the uploaded file was made.
func keepSessions(path string) error {
	var sessions []model.Session
	if err := db.Find(&sessions).Error; err != nil {
		return common.NewErrorf("Error reading sessions: %v", err)
	}

	candidate, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return common.NewErrorf("Error checking db: %v", err)
	}
	defer func() {
		if sqlDB, e := candidate.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()

	// Backups made before there was a sessions table come without one.
	if err = candidate.AutoMigrate(&model.Session{}); err == nil {
		err = candidate.Where("1 = 1").Delete(&model.Session{}).Error
	}
	if err == nil && len(sessions) > 0 {
		err = candidate.Create(&sessions).Error
	}
	if err != nil {
		return common.NewErrorf("Error keeping sessions: %v", err)
	}
	return nil
}

// freeFallbackPath picks the name the replaced database is saved under: the
// timestamped one, or that name with -1, -2, ... appended while something
// already sits there. The timestamp alone repeats for every import within a
// second, and again when the clock steps back, and os.Rename overwrites its
// target without complaint: a second import then replaced the saved
// pre-import database, of which no other copy existed, with the first upload.
// The caller must hold importMu.
func freeFallbackPath(dbPath string) string {
	return freeTimestampedPath(dbPath, "backup")
}

// freeTimestampedPath is dbPath.<kind>-<time>, with -1, -2, ... appended
// while something already sits there.
func freeTimestampedPath(dbPath string, kind string) string {
	base := fmt.Sprintf("%s.%s-%s", dbPath, kind, time.Now().Format("20060102-150405"))
	path := base
	for n := 1; ; n++ {
		// Stop on any error, not only "not found": the rename that comes
		// next reports whatever is wrong with the name.
		if _, err := os.Lstat(path); err != nil {
			return path
		}
		path = fmt.Sprintf("%s-%d", base, n)
	}
}

// validateImport rejects a SQLite file that is not an s-ui database, before it
// can replace the live one.
func validateImport(path string) error {
	candidate, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return common.NewErrorf("Error checking db: %v", err)
	}
	defer func() {
		if sqlDB, e := candidate.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()

	// settings carries the schema version and session secret; without clients
	// and inbounds it is not a panel backup whatever else it holds.
	for _, required := range []string{"settings", "clients", "inbounds"} {
		if !candidate.Migrator().HasTable(required) {
			return common.NewErrorf("Not an s-ui database: table %q is missing", required)
		}
	}

	// The upload also brings its own schema text, and that text gets executed
	// a second time: when gorm's SQLite migrator drops or alters a column it
	// takes the table's CREATE TABLE out of sqlite_master, cuts it at the
	// commas and runs the pieces joined up again. Its splitter is blind to SQL
	// comments, and go-sqlite3 executes every statement found in one string,
	// so something harmless as stored can return as separate statements, an
	// ATTACH DATABASE that writes outside the db folder included. The legacy
	// migrations and AutoMigrate are about to do exactly that with this file.
	// With no semicolon in it the rebuilt text can only be a single CREATE
	// TABLE, however the splitter reads it, and gorm never writes one itself.
	var definitions []string
	if err := candidate.Raw("SELECT sql FROM sqlite_master WHERE type IN ('table', 'index') AND sql IS NOT NULL").Scan(&definitions).Error; err != nil {
		return common.NewErrorf("Error checking db schema: %v", err)
	}
	for _, definition := range definitions {
		if strings.Contains(definition, ";") {
			return common.NewError("Not an s-ui database: the schema holds more than one statement")
		}
	}

	// The file parses and carries the expected tables, but its pages may still
	// be corrupt: quick_check is the cheap integrity scan (a full
	// integrity_check re-validates every index entry, which an upload is not
	// worth while the panel waits on the answer).
	var integrityResult string
	if err := candidate.Raw("PRAGMA quick_check").Scan(&integrityResult).Error; err != nil {
		return common.NewErrorf("Error checking db integrity: %v", err)
	}
	if integrityResult != "ok" {
		return common.NewErrorf("Database integrity check failed: %s", integrityResult)
	}
	return nil
}

// tlsPairs are the certificate/key settings the web and sub servers load when
// they start.
var tlsPairs = [][2]string{
	{"webCertFile", "webKeyFile"},
	{"subCertFile", "subKeyFile"},
}

// clearUnusableTLS empties every certificate/key pair in the database at path
// that this server cannot load, and returns the keys it emptied. A backup
// carries the paths of the server it was taken on; restored elsewhere, they
// stopped the panel at the restart that follows the import, with nothing left
// to reach it through and fix them (#1374). A half-set pair is cleared too: the
// servers refuse to start on one of those just the same.
func clearUnusableTLS(path string) ([]string, error) {
	candidate, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return nil, common.NewErrorf("Error checking db: %v", err)
	}
	defer func() {
		if sqlDB, e := candidate.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()

	var cleared []string
	for _, pair := range tlsPairs {
		var values [2]string
		for i, key := range pair {
			var row model.Setting
			if err := candidate.Where("key = ?", key).Limit(1).Find(&row).Error; err != nil {
				return nil, common.NewErrorf("Error reading %s: %v", key, err)
			}
			values[i] = row.Value
		}
		if values[0] == "" && values[1] == "" {
			continue
		}
		if values[0] != "" && values[1] != "" {
			// Not the loader in crypto/tls: the upload chose these paths, and
			// that one reads whatever they name until it ends.
			_, loadErr := util.LoadX509KeyPair(values[0], values[1])
			if loadErr == nil {
				continue
			}
			logger.Warning("import: clearing ", pair[0], " and ", pair[1], ": ", loadErr)
		} else {
			logger.Warning("import: clearing ", pair[0], " and ", pair[1], ": only one of the pair is set")
		}
		if err := candidate.Model(&model.Setting{}).Where("key IN ?", pair[:]).Update("value", "").Error; err != nil {
			return nil, common.NewErrorf("Error clearing %s and %s: %v", pair[0], pair[1], err)
		}
		cleared = append(cleared, pair[0], pair[1])
	}
	return cleared, nil
}

// removeSidecars drops the -wal and -shm files belonging to path; they describe
// the database being replaced, not the one taking its place.
func removeSidecars(path string) {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			logger.Warning("unable to remove ", path+suffix, ": ", err)
		}
	}
}

// reopen restores the connection pool after an import gave up.
func reopen(path string) {
	if err := InitDB(path); err != nil {
		logger.Error("unable to reopen the database after a failed import: ", err)
	}
}

func restoreFallback(dbPath, fallbackPath string) {
	removeSidecars(dbPath)
	if err := os.Rename(fallbackPath, dbPath); err != nil {
		logger.Error("unable to restore the database after a failed import: ", err)
		return
	}
	reopen(dbPath)
}

func IsSQLiteDB(file io.Reader) (bool, error) {
	signature := []byte("SQLite format 3\x00")
	buf := make([]byte, len(signature))
	// ReadFull: a single Read may return short and compare a partial buffer.
	if _, err := io.ReadFull(file, buf); err != nil {
		return false, err
	}
	return bytes.Equal(buf, signature), nil
}

func SendSighup() error {
	// Get the current process
	process, err := os.FindProcess(os.Getpid())
	if err != nil {
		return err
	}

	// Send SIGHUP to the current process
	go func() {
		time.Sleep(3 * time.Second)
		if runtime.GOOS == "windows" {
			err = process.Kill()
		} else {
			err = process.Signal(syscall.SIGHUP)
		}
		if err != nil {
			logger.Error("send signal SIGHUP failed:", err)
		}
	}()
	return nil
}
