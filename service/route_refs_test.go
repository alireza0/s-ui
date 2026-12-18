package service

import (
	"encoding/json"
	"gorm.io/gorm"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

// sing-box refuses to build a box whose route names a missing outbound, so the
// panel must not let a referenced outbound or endpoint disappear.
func TestRouteReferencesBlockRemoval(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	settings := SettingService{}
	err := settings.SetConfig(`{"route":{"final":"wg","rules":[
		{"domain":["a.example"],"outbound":"proxy"},
		{"type":"logical","mode":"or","rules":[{"domain":["b.example"]}],"action":"route","outbound":"proxy"},
		{"domain":["c.example"],"action":"reject"}
	]}}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"proxy", "free"} {
		if err := db.Create(&model.Outbound{Type: "direct", Tag: tag, Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "wg", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	var proxy model.Outbound
	if err := db.Where("tag = ?", "proxy").First(&proxy).Error; err != nil {
		t.Fatal(err)
	}

	outbounds := OutboundService{}
	endpoints := EndpointService{}
	tagJSON := func(tag string) json.RawMessage {
		data, _ := json.Marshal(tag)
		return data
	}
	expectBlocked := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatal("a referenced tag was dropped")
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected %q in %v", want, err)
		}
	}

	t.Run("delete referenced outbound", func(t *testing.T) {
		err := outbounds.Save(db, "del", tagJSON("proxy"))
		expectBlocked(t, err, "route.rules[0], route.rules[1]")
	})
	t.Run("rename referenced outbound", func(t *testing.T) {
		data, _ := json.Marshal(map[string]any{"id": proxy.Id, "type": "direct", "tag": "proxy2"})
		err := outbounds.Save(db, "edit", data)
		expectBlocked(t, err, "outbound [proxy]")
	})
	t.Run("edit referenced outbound without rename", func(t *testing.T) {
		data, _ := json.Marshal(map[string]any{"id": proxy.Id, "type": "direct", "tag": "proxy"})
		if err := outbounds.Save(db, "edit", data); err != nil {
			t.Fatalf("an edit keeping the tag was refused: %v", err)
		}
	})
	t.Run("delete referenced endpoint", func(t *testing.T) {
		err := endpoints.Save(db, "del", tagJSON("wg"))
		expectBlocked(t, err, "route.final")
	})
	t.Run("delete unreferenced outbound", func(t *testing.T) {
		if err := outbounds.Save(db, "del", tagJSON("free")); err != nil {
			t.Fatalf("an unreferenced outbound could not be deleted: %v", err)
		}
	})
}

// preferred_by is a reference to its endpoint just as outbound is, and one the
// core resolves a single time at start. It has to be found whether it is
// written as one tag or as a list, and at any depth of a logical rule.
func TestRouteReferencesPreferredBy(t *testing.T) {
	db := clientTestDB(t)
	settings := SettingService{}
	err := settings.SetConfig(`{"route":{"final":"last","rules":[
		{"preferred_by":"one","outbound":"direct"},
		{"preferred_by":["two","three"],"action":"reject"},
		{"type":"logical","mode":"and","rules":[
			{"type":"logical","mode":"or","rules":[{"preferred_by":["four"]}]}
		],"outbound":"by-tag"}
	]}}`)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		tag  string
		refs string
		held bool
	}{
		{"one", "route.rules[0]", true},
		{"three", "route.rules[1]", true},
		{"four", "route.rules[2]", true},
		{"last", "route.final", true},
		{"by-tag", "route.rules[2]", false},
		{"direct", "route.rules[0]", false},
		{"free", "", false},
	}
	for _, tc := range cases {
		refs, held, err := routeReferences(db, tc.tag)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(refs, ", ") != tc.refs || held != tc.held {
			t.Errorf("%s: got %v held=%v, want [%s] held=%v", tc.tag, refs, held, tc.refs, tc.held)
		}
	}

	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "one", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	err = (&EndpointService{}).Save(db, "del", json.RawMessage(`"one"`))
	if err == nil || !strings.Contains(err.Error(), "route.rules[0]") {
		t.Errorf("an endpoint named by preferred_by was deleted: %v", err)
	}
}

// sing-box keeps outbounds and endpoints in one tag namespace and refuses a
// config that has a tag in both. They live in two tables here, so each save
// must consult the other table; with the core stopped it is the only check.
func TestOutboundEndpointShareTags(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	if err := db.Create(&model.Outbound{Type: "direct", Tag: "proxy", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "wg", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	var proxy model.Outbound
	if err := db.Where("tag = ?", "proxy").First(&proxy).Error; err != nil {
		t.Fatal(err)
	}
	var wg model.Endpoint
	if err := db.Where("tag = ?", "wg").First(&wg).Error; err != nil {
		t.Fatal(err)
	}

	outbounds := OutboundService{}
	endpoints := EndpointService{}
	save := func(save func(*gorm.DB, string, json.RawMessage) error, act string, id uint, kind string, tag string) error {
		data, _ := json.Marshal(map[string]any{"id": id, "type": kind, "tag": tag})
		return save(db, act, data)
	}
	expectRefused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}

	t.Run("new outbound with the tag of an endpoint", func(t *testing.T) {
		expectRefused(t, save(outbounds.Save, "new", 0, "direct", "wg"), "already used by an endpoint")
	})
	t.Run("outbound renamed to the tag of an endpoint", func(t *testing.T) {
		expectRefused(t, save(outbounds.Save, "edit", proxy.Id, "direct", "wg"), "already used by an endpoint")
	})
	t.Run("new endpoint with the tag of an outbound", func(t *testing.T) {
		expectRefused(t, save(endpoints.Save, "new", 0, "wireguard", "proxy"), "already used by an outbound")
	})
	t.Run("endpoint renamed to the tag of an outbound", func(t *testing.T) {
		expectRefused(t, save(endpoints.Save, "edit", wg.Id, "wireguard", "proxy"), "already used by an outbound")
	})
	t.Run("tags of their own", func(t *testing.T) {
		if err := save(outbounds.Save, "new", 0, "direct", "proxy2"); err != nil {
			t.Fatalf("new outbound: %v", err)
		}
		if err := save(outbounds.Save, "edit", proxy.Id, "direct", "proxy"); err != nil {
			t.Fatalf("edit outbound: %v", err)
		}
		if err := save(endpoints.Save, "new", 0, "wireguard", "wg2"); err != nil {
			t.Fatalf("new endpoint: %v", err)
		}
		if err := save(endpoints.Save, "edit", wg.Id, "wireguard", "wg"); err != nil {
			t.Fatalf("edit endpoint: %v", err)
		}
	})
}
