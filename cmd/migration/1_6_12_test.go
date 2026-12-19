package migration

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// An api service that was stored before a save generated the secret has none,
// and stays open to whoever reaches its port until the migration adds one.
func TestAddAPIServiceSecrets(t *testing.T) {
	db := openTestDB(t)
	if err := db.AutoMigrate(&model.Service{}); err != nil {
		t.Fatal(err)
	}
	services := []model.Service{
		{Type: "api", Tag: "open", Options: json.RawMessage(`{"listen": "::", "listen_port": 9090}`)},
		{Type: "api", Tag: "emptied", Options: json.RawMessage(`{"listen": "::", "listen_port": 9091, "secret": ""}`)},
		{Type: "api", Tag: "chosen", Options: json.RawMessage(`{"listen": "::", "listen_port": 9092, "secret": "chosen"}`)},
		{Type: "resolved", Tag: "other", Options: json.RawMessage(`{"listen": "::", "listen_port": 5353}`)},
	}
	for i := range services {
		if err := db.Create(&services[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := to1_6_12(db); err != nil {
		t.Fatal(err)
	}
	options := func(tag string) map[string]any {
		t.Helper()
		var stored model.Service
		if err := db.Where("tag = ?", tag).First(&stored).Error; err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(stored.Options, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	generated := map[string]any{}
	for _, tag := range []string{"open", "emptied"} {
		got := options(tag)
		if secret, _ := got["secret"].(string); len(secret) != apiSecretLength {
			t.Errorf("%s: expected a generated secret, got %v", tag, got)
		}
		if got["listen"] != "::" {
			t.Errorf("%s: the other options must survive, got %v", tag, got)
		}
		generated[tag] = got["secret"]
	}
	if got := options("chosen"); got["secret"] != "chosen" {
		t.Errorf("the operator's secret must be kept, got %v", got)
	}
	if got := options("other"); len(got) != 2 {
		t.Errorf("only api services take a secret, got %v", got)
	}

	// The step can run again: a second pass has nothing to do and leaves
	// every secret as it is.
	if err := to1_6_12(db); err != nil {
		t.Fatal(err)
	}
	for tag, secret := range generated {
		if got := options(tag); got["secret"] != secret {
			t.Errorf("%s: a second pass replaced the secret", tag)
		}
	}
}

// sing-box 1.14.10 dropped the ccm and ocm services, and a config holding one
// no longer loads, so the migration removes them and leaves the rest.
func TestDropRemovedServices(t *testing.T) {
	db := openTestDB(t)
	if err := db.AutoMigrate(&model.Service{}); err != nil {
		t.Fatal(err)
	}
	for _, srv := range []model.Service{
		{Type: "ccm", Tag: "claude", Options: json.RawMessage(`{"listen": "::", "listen_port": 8080}`)},
		{Type: "ocm", Tag: "codex", Options: json.RawMessage(`{"listen": "::", "listen_port": 8081}`)},
		{Type: "resolved", Tag: "kept", Options: json.RawMessage(`{"listen": "::", "listen_port": 5353}`)},
	} {
		if err := db.Create(&srv).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := to1_6_12(db); err != nil {
		t.Fatal(err)
	}
	var tags []string
	if err := db.Model(&model.Service{}).Order("tag").Pluck("tag", &tags).Error; err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags[0] != "kept" {
		t.Errorf("expected only the resolved service to remain, got %v", tags)
	}
}
