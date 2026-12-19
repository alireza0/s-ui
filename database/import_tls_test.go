package database

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
)

// writeCertPair writes a self-signed certificate and its key into dir and
// returns their paths.
func writeCertPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "s-ui"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func settingValues(t *testing.T, keys ...string) map[string]string {
	t.Helper()
	var rows []model.Setting
	if err := db.Where("key IN ?", keys).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values
}

type uploadFile struct{ *bytes.Reader }

func (uploadFile) Close() error { return nil }

// A backup restored on another server carries that server's certificate
// paths. Kept as they are, the restart after the import stopped the panel for
// good (#1374). Pairs this server can load stay; missing files, half-set pairs
// and paths that do not name a file are cleared and reported, so the panel
// comes back on HTTP.
func TestImportClearsCertificatesThisServerCannotLoad(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := writeCertPair(t, t.TempDir())

	cases := []struct {
		name        string
		web, sub    [2]string
		wantCleared []string
	}{
		{
			name:        "paths from another server",
			web:         [2]string{"/nonexistent/fullchain.pem", "/nonexistent/privkey.pem"},
			sub:         [2]string{certPath, keyPath},
			wantCleared: []string{"webCertFile", "webKeyFile"},
		},
		{
			name:        "half-set pair",
			web:         [2]string{certPath, keyPath},
			sub:         [2]string{certPath, ""},
			wantCleared: []string{"subCertFile", "subKeyFile"},
		},
		{
			name:        "key that does not match the certificate",
			web:         [2]string{certPath, certPath},
			sub:         [2]string{"", ""},
			wantCleared: []string{"webCertFile", "webKeyFile"},
		},
		{
			// A device has no end to read to: loading this pair ran the
			// process out of memory before anything could be cleared.
			name:        "a device instead of a file",
			web:         [2]string{"/dev/zero", "/dev/zero"},
			sub:         [2]string{certPath, keyPath},
			wantCleared: []string{"webCertFile", "webKeyFile"},
		},
		{
			name: "loadable or unset",
			web:  [2]string{certPath, keyPath},
			sub:  [2]string{"", ""},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Exec("DELETE FROM settings").Error; err != nil {
				t.Fatal(err)
			}
			rows := []model.Setting{
				{Key: "version", Value: config.GetVersion()},
				{Key: "webCertFile", Value: tc.web[0]},
				{Key: "webKeyFile", Value: tc.web[1]},
				{Key: "subCertFile", Value: tc.sub[0]},
				{Key: "subKeyFile", Value: tc.sub[1]},
			}
			if err := db.Create(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Inbound{Type: "vless", Tag: "in-" + tc.name}).Error; err != nil {
				t.Fatal(err)
			}
			backup, err := GetDb("")
			if err != nil {
				t.Fatal(err)
			}

			cleared, err := importDB(uploadFile{bytes.NewReader(backup)})
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if len(cleared) != len(tc.wantCleared) {
				t.Fatalf("cleared %v, want %v", cleared, tc.wantCleared)
			}
			for i := range cleared {
				if cleared[i] != tc.wantCleared[i] {
					t.Fatalf("cleared %v, want %v", cleared, tc.wantCleared)
				}
			}

			got := settingValues(t, "webCertFile", "webKeyFile", "subCertFile", "subKeyFile")
			want := map[string]string{
				"webCertFile": tc.web[0], "webKeyFile": tc.web[1],
				"subCertFile": tc.sub[0], "subKeyFile": tc.sub[1],
			}
			for _, key := range tc.wantCleared {
				want[key] = ""
			}
			for key, value := range want {
				if got[key] != value {
					t.Errorf("%s after import = %q, want %q", key, got[key], value)
				}
			}

			var inbounds int64
			if err := db.Model(&model.Inbound{}).Where("tag = ?", "in-"+tc.name).Count(&inbounds).Error; err != nil {
				t.Fatal(err)
			}
			if inbounds != 1 {
				t.Errorf("the rest of the backup must still be imported, found %d inbound(s)", inbounds)
			}
		})
	}
}

// #1374 reported the custom subscription headers and the routing rules missing
// after a restore. Both live in the settings table (subCustomHeaders, and the
// route section of config), so a backup taken the way the panel takes one and
// restored through the import must bring them back byte for byte.
func TestRestoreKeepsHeadersAndRules(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"version":          config.GetVersion(),
		"subCustomHeaders": "# comment\nProfile-Title: my panel\nX-Extra: 1",
		"config": `{"log":{"level":"info"},"route":{"rules":[{"action":"sniff"},` +
			`{"rule_set":["geosite-ads"],"action":"reject"}],"rule_set":[{"tag":"geosite-ads","type":"remote",` +
			`"format":"binary","url":"https://example.com/ads.srs"}],"final":"direct"}}`,
	}
	for key, value := range want {
		if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.Inbound{Type: "vless", Tag: "in"}).Error; err != nil {
		t.Fatal(err)
	}

	// The panel's backup button excludes these two by default.
	backup, err := GetDb("stats,changes")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("DELETE FROM settings WHERE key <> 'version'").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := importDB(uploadFile{bytes.NewReader(backup)}); err != nil {
		t.Fatalf("import: %v", err)
	}

	got := settingValues(t, "subCustomHeaders", "config")
	for _, key := range []string{"subCustomHeaders", "config"} {
		if got[key] != want[key] {
			t.Errorf("%s after restore = %q, want %q", key, got[key], want[key])
		}
	}
}

// keptDatabases lists the previous databases that imports saved beside the
// live one, and counts those that contain an inbound with the given tag.
func keptDatabases(t *testing.T, tag string) ([]string, int) {
	t.Helper()
	kept, err := filepath.Glob(config.GetDBPath() + ".backup-*")
	if err != nil {
		t.Fatal(err)
	}
	holding := 0
	for _, path := range kept {
		// Query a copy: opening the saved file where it lies would put -wal
		// and -shm files next to it, and the glob above matches those too.
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := openBackup(t, contents).Table("inbounds").Where("tag = ?", tag).Count(&count).Error; err != nil {
			t.Fatalf("%s is not a usable database: %v", path, err)
		}
		if count > 0 {
			holding++
		}
	}
	return kept, holding
}

// importFixture opens a fresh database, backs it up, and only then creates an
// inbound with the given tag. The backup lacks that inbound, so after any
// number of imports the file that has it is the database the first of them
// replaced.
func importFixture(t *testing.T, tag string) []byte {
	t.Helper()
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	backup, err := GetDb("")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Type: "vless", Tag: tag}).Error; err != nil {
		t.Fatal(err)
	}
	return backup
}

// The name the replaced database is saved under carries the time only to the
// second. Imports that followed each other inside one second all got the same
// name, and each rename overwrote what the one before had saved: the database
// the panel ran on before the first import was left in no file at all.
func TestImportsInOneSecondKeepThePreImportDatabase(t *testing.T) {
	backup := importFixture(t, "added-after-the-backup")

	const imports = 3
	for i := 0; i < imports; i++ {
		if _, err := importDB(uploadFile{bytes.NewReader(backup)}); err != nil {
			t.Fatalf("import %d: %v", i+1, err)
		}
	}

	kept, holding := keptDatabases(t, "added-after-the-backup")
	if len(kept) != imports {
		t.Errorf("%d imports kept %d previous database(s): %v", imports, len(kept), kept)
	}
	if holding != 1 {
		t.Errorf("the database from before the imports is in %d of the kept files, want 1: %v", holding, kept)
	}
}

// Every import uses the same live database and the same s-ui.db.temp for the
// upload. Overlapping ones used to rename and delete those files under each
// other: an import failed because its s-ui.db.temp was gone, and the database
// from before the imports was not saved anywhere.
func TestImportsAtOnceKeepThePreImportDatabase(t *testing.T) {
	backup := importFixture(t, "added-after-the-backup")

	const imports = 4
	errs := make([]error, imports)
	var wg sync.WaitGroup
	for i := 0; i < imports; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = importDB(uploadFile{bytes.NewReader(backup)})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("import %d: %v", i+1, err)
		}
	}

	kept, holding := keptDatabases(t, "added-after-the-backup")
	if len(kept) != imports {
		t.Errorf("%d imports kept %d previous database(s): %v", imports, len(kept), kept)
	}
	if holding != 1 {
		t.Errorf("the database from before the imports is in %d of the kept files, want 1: %v", holding, kept)
	}
	// The backup must be what ended up live, and the pool must still serve it.
	if got := settingValues(t, "version")["version"]; got != config.GetVersion() {
		t.Errorf("version in the live database after the imports = %q, want %q", got, config.GetVersion())
	}
}
