package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func saveService(t *testing.T, act string, data string) map[string]interface{} {
	t.Helper()
	s := &ServicesService{}
	tx := database.GetDB().Begin()
	if err := s.Save(tx, act, json.RawMessage(data)); err != nil {
		tx.Rollback()
		t.Fatalf("save %s: %v", act, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var srv model.Service
	if err := database.GetDB().Order("id desc").First(&srv).Error; err != nil {
		t.Fatal(err)
	}
	full, err := srv.MarshalFull()
	if err != nil {
		t.Fatal(err)
	}
	return *full
}

// The panel's form leaves the secret of an api service empty, and sing-box
// answers anyone who reaches the port of a service that has no secret.
func TestSaveAPIServiceAlwaysHasSecret(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	saved := saveService(t, "new", `{"id":0,"type":"api","tag":"api-1","listen":"::","listen_port":9090,"tls_id":0}`)
	generated, _ := saved["secret"].(string)
	if len(generated) != 32 {
		t.Fatalf("an api service saved without a secret must get a generated one, got %v", saved["secret"])
	}
	if saved["listen"] != "::" || saved["listen_port"] != float64(9090) {
		t.Fatalf("the other options must be kept, got %v", saved)
	}

	saved = saveService(t, "edit", `{"id":1,"type":"api","tag":"api-1","listen":"::","listen_port":9090,"tls_id":0,"secret":""}`)
	if secret, _ := saved["secret"].(string); len(secret) != 32 {
		t.Fatalf("an emptied secret must be replaced, got %v", saved["secret"])
	}

	saved = saveService(t, "edit", `{"id":1,"type":"api","tag":"api-1","listen":"::","listen_port":9090,"tls_id":0,"secret":"chosen"}`)
	if saved["secret"] != "chosen" {
		t.Fatalf("the operator's secret must be kept, got %v", saved["secret"])
	}

	saved = saveService(t, "new", `{"id":0,"type":"resolved","tag":"resolved-1","listen":"::","listen_port":5353,"tls_id":0}`)
	if _, exists := saved["secret"]; exists {
		t.Fatalf("only api services take a secret, got %v", saved)
	}
}
