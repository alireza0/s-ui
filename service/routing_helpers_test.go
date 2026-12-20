package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// newInstallConfig is the whole config a new installation builds: the default
// base config with the default rows of the routing tables put in, as the panel
// stores them on its first start.
func newInstallConfig(t *testing.T) []byte {
	t.Helper()
	clientTestDB(t)
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	config, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatal(err)
	}
	return *config
}

// setFullConfig stores a config written the way sing-box reads it: its route
// rules, DNS servers and DNS rules go into their tables, in place of what they
// held, and the rest becomes the base config.
func setFullConfig(t *testing.T, config string) {
	t.Helper()
	db := database.GetDB()
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(config), &root); err != nil {
		t.Fatal(err)
	}
	take := func(section, key string) []json.RawMessage {
		var obj map[string]json.RawMessage
		if raw, ok := root[section]; ok {
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
		}
		var list []json.RawMessage
		if raw, ok := obj[key]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				t.Fatal(err)
			}
			delete(obj, key)
			root[section], _ = json.Marshal(obj)
		}
		return list
	}
	servers := take("dns", "servers")
	dnsRules := take("dns", "rules")
	routeRules := take("route", "rules")

	for _, table := range []string{"route_rules", "dns_rules", "dns_servers"} {
		if err := db.Exec("DELETE FROM " + table).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, rule := range routeRules {
		if err := db.Create(&model.RouteRule{Position: i, Rule: rule}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, rule := range dnsRules {
		if err := db.Create(&model.DnsRule{Position: i, Rule: rule}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range servers {
		var server model.DnsServer
		if err := server.UnmarshalJSON(raw); err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&server).Error; err != nil {
			t.Fatal(err)
		}
	}
	base, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).SetConfig(string(base)); err != nil {
		t.Fatal(err)
	}
}
