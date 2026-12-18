package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// An "edit" finishes with tx.Save, and GORM inserts whatever that cannot
// update. Saving an edit dialog that was still open after its object had been
// deleted therefore created the object again. For an inbound that meant coming
// back without the clients the deletion had detached, so a mixed inbound that
// used to require a login returned as an open proxy.
func TestSaveEditOfDeletedRowIsRefused(t *testing.T) {
	enableTestService(t)
	db := database.GetDB()

	tests := []struct {
		name  string
		model interface{}
		save  func(act string, data string) error
		first string
		edit  string
	}{
		{
			name:  "inbounds",
			model: model.Inbound{},
			save: func(act string, data string) error {
				return (&InboundService{}).Save(db, act, json.RawMessage(data), "", "localhost")
			},
			first: `{"type":"mixed","tag":"a","listen":"::","listen_port":1080}`,
			edit:  `{"id":%d,"type":"mixed","tag":"a","listen":"::","listen_port":1081}`,
		},
		{
			name:  "outbounds",
			model: model.Outbound{},
			save: func(act string, data string) error {
				return (&OutboundService{}).Save(db, act, json.RawMessage(data))
			},
			first: `{"type":"http","tag":"a","server":"192.0.2.1","server_port":8080}`,
			edit:  `{"id":%d,"type":"http","tag":"a","server":"192.0.2.1","server_port":8081}`,
		},
		{
			name:  "endpoints",
			model: model.Endpoint{},
			save: func(act string, data string) error {
				return (&EndpointService{}).Save(db, act, json.RawMessage(data))
			},
			first: `{"type":"wireguard","tag":"b"}`,
			edit:  `{"id":%d,"type":"wireguard","tag":"b","mtu":1400}`,
		},
		{
			name:  "services",
			model: model.Service{},
			save: func(act string, data string) error {
				return (&ServicesService{}).Save(db, act, json.RawMessage(data))
			},
			first: `{"type":"resolved","tag":"a"}`,
			edit:  `{"id":%d,"type":"resolved","tag":"a","listen_port":5353}`,
		},
		{
			name:  "tls",
			model: model.Tls{},
			save: func(act string, data string) error {
				return (&TlsService{}).Save(db, act, json.RawMessage(data), "localhost")
			},
			first: `{"name":"a","server":{"enabled":true},"client":{}}`,
			edit:  `{"id":%d,"name":"b","server":{"enabled":true},"client":{}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count := func() int64 {
				var n int64
				if err := db.Model(tt.model).Count(&n).Error; err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := count()
			if err := tt.save("new", tt.first); err != nil {
				t.Fatalf("save new: %v", err)
			}
			var id uint
			if err := db.Model(tt.model).Select("max(id)").Scan(&id).Error; err != nil {
				t.Fatal(err)
			}
			edit := fmt.Sprintf(tt.edit, id)

			// While the row exists the edit goes through and stays one row
			if err := tt.save("edit", edit); err != nil {
				t.Fatalf("save edit: %v", err)
			}
			if n := count(); n != before+1 {
				t.Fatalf("an edit of %s must not add a row, table went from %d to %d", tt.name, before+1, n)
			}

			if err := db.Where("id = ?", id).Delete(tt.model).Error; err != nil {
				t.Fatal(err)
			}
			err := tt.save("edit", edit)
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("an edit of deleted %s must be refused, got: %v", tt.name, err)
			}
			if n := count(); n != before {
				t.Fatalf("an edit of deleted %s must not create it again, %d rows instead of %d", tt.name, n, before)
			}
		})
	}
}
