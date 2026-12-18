package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// saveInTx does one save in a transaction of its own, like the api: commit
// when the save succeeds, rollback when it returns an error.
func saveInTx(t *testing.T, save func(tx *gorm.DB) error) error {
	t.Helper()
	tx := database.GetDB().Begin()
	if err := save(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	return nil
}

// An edit dialog keeps the tls_id it was opened with, also after that TLS pair
// has been deleted from another page. Save looked the pair up with Find, which
// returns no error when the row is missing: the inbound or service was stored
// and started without TLS, and an empty pair was inserted for it to refer to.
func TestSaveRefusesMissingTlsPair(t *testing.T) {
	enableTestService(t)
	db := database.GetDB()

	pair := model.Tls{Name: "a", Server: json.RawMessage(`{"enabled":true}`), Client: json.RawMessage(`{}`)}
	if err := db.Create(&pair).Error; err != nil {
		t.Fatal(err)
	}
	existing, missing := itoa(pair.Id), itoa(pair.Id+1)

	tests := []struct {
		name  string
		model interface{}
		save  func(tx *gorm.DB, act string, tlsId string) error
	}{
		{
			name:  "inbounds",
			model: model.Inbound{},
			save: func(tx *gorm.DB, act string, tlsId string) error {
				return (&InboundService{}).Save(tx, act, json.RawMessage(
					`{"id":1,"type":"mixed","tag":"a","listen":"::","listen_port":1080,"tls_id":`+tlsId+`}`), "", "localhost")
			},
		},
		{
			name:  "services",
			model: model.Service{},
			save: func(tx *gorm.DB, act string, tlsId string) error {
				return (&ServicesService{}).Save(tx, act, json.RawMessage(
					`{"id":1,"type":"resolved","tag":"a","tls_id":`+tlsId+`}`))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := saveInTx(t, func(tx *gorm.DB) error { return tt.save(tx, "new", missing) }); err == nil {
				t.Fatal("new with the id of a TLS pair that does not exist was saved")
			}
			if err := saveInTx(t, func(tx *gorm.DB) error { return tt.save(tx, "new", existing) }); err != nil {
				t.Fatalf("new with an existing TLS pair: %v", err)
			}
			if err := saveInTx(t, func(tx *gorm.DB) error { return tt.save(tx, "edit", missing) }); err == nil {
				t.Fatal("edit to the id of a TLS pair that does not exist was saved")
			}

			var rows, pairs int64
			if err := db.Model(tt.model).Where("tls_id = ?", pair.Id).Count(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(model.Tls{}).Count(&pairs).Error; err != nil {
				t.Fatal(err)
			}
			if rows != 1 || pairs != 1 {
				t.Fatalf("after the refused saves: %d objects on the existing pair and %d pairs, want 1 and 1", rows, pairs)
			}
		})
	}
}
