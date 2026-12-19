package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func mustSaveInTx(t *testing.T, what string, save func(tx *gorm.DB) error) {
	t.Helper()
	tx := database.GetDB().Begin()
	if err := save(tx); err != nil {
		tx.Rollback()
		t.Fatalf("%s: %v", what, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

// Editing a TLS pair read the ids of its services by scanning full rows into
// a []uint, which failed as soon as one service used the pair: the edit was
// refused, and by then the pair's inbounds had been restarted with it. The
// core is not started here -- the lookup works the same without it.
func TestEditOfTlsUsedByServiceIsSaved(t *testing.T) {
	lifecycleService(t)
	s := &TlsService{}

	mustSaveInTx(t, "new tls", func(tx *gorm.DB) error {
		return s.Save(tx, "new", json.RawMessage(`{"name":"office","server":{"enabled":true,"alpn":["h2"]},"client":{}}`), "localhost")
	})
	var pair model.Tls
	if err := database.GetDB().Where("name = ?", "office").First(&pair).Error; err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"api-1", "api-2"} {
		mustSaveInTx(t, "new service", func(tx *gorm.DB) error {
			return s.ServicesService.Save(tx, "new", json.RawMessage(
				`{"type":"api","tag":"`+tag+`","listen":"127.0.0.1","listen_port":19090,"tls_id":`+itoa(pair.Id)+`}`))
		})
	}

	mustSaveInTx(t, "edit of a pair that services use", func(tx *gorm.DB) error {
		return s.Save(tx, "edit", json.RawMessage(
			`{"id":`+itoa(pair.Id)+`,"name":"office","server":{"enabled":true,"alpn":["http/1.1"]},"client":{}}`), "localhost")
	})
	if err := database.GetDB().First(&pair, pair.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pair.Server), "http/1.1") {
		t.Errorf("the edit was not stored: %s", pair.Server)
	}
}
