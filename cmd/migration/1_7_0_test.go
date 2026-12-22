package migration

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// The route rules, the DNS servers and the DNS rules leave the base config for
// their tables, in order and unchanged, and everything else in the dns and
// route sections stays where it was.
func TestMoveRoutingIntoTables(t *testing.T) {
	db := openTestDB(t)
	config := `{
		"log": {"level": "info"},
		"dns": {
			"servers": [
				{"tag": "local", "type": "local"},
				{"tag": "public", "type": "https", "server": "1.1.1.1", "domain_resolver": "local"},
				{"tag": "local", "type": "udp", "server": "8.8.8.8"},
				{"type": "tcp", "server": "9.9.9.9"}
			],
			"rules": [{"domain": ["a.example"], "action": "route", "server": "local"}],
			"final": "public"
		},
		"route": {
			"rules": [
				{"action": "sniff"},
				{"protocol": ["dns"], "action": "hijack-dns"},
				{"domain_suffix": ["ir"], "outbound": "direct"}
			],
			"final": "direct",
			"rule_set": [{"tag": "geo", "type": "local", "format": "binary", "path": "geo.srs"}]
		}
	}`
	if err := db.Create(&model.Setting{Key: "config", Value: config}).Error; err != nil {
		t.Fatal(err)
	}

	if err := to1_7_0(db); err != nil {
		t.Fatal(err)
	}

	var rules []model.RouteRule
	if err := db.Order("position").Find(&rules).Error; err != nil {
		t.Fatal(err)
	}
	wantRules := []string{
		`{"action": "sniff"}`,
		`{"protocol": ["dns"], "action": "hijack-dns"}`,
		`{"domain_suffix": ["ir"], "outbound": "direct"}`,
	}
	if len(rules) != len(wantRules) {
		t.Fatalf("got %d route rules, want %d", len(rules), len(wantRules))
	}
	for i, rule := range rules {
		if string(rule.Rule) != wantRules[i] || rule.Position != i {
			t.Errorf("route rule %d: got %s at %d, want %s", i, rule.Rule, rule.Position, wantRules[i])
		}
	}

	var dnsRules []model.DnsRule
	if err := db.Find(&dnsRules).Error; err != nil {
		t.Fatal(err)
	}
	if len(dnsRules) != 1 || string(dnsRules[0].Rule) != `{"domain": ["a.example"], "action": "route", "server": "local"}` {
		t.Errorf("dns rules: %+v", dnsRules)
	}

	var servers []model.DnsServer
	if err := db.Order("id").Find(&servers).Error; err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, server := range servers {
		got[server.Tag] = server.Type
	}
	want := map[string]string{"local": "local", "public": "https", "3": "tcp"}
	if len(got) != len(want) {
		t.Fatalf("servers: got %v, want %v (the second local is a duplicate)", got, want)
	}
	for tag, kind := range want {
		if got[tag] != kind {
			t.Errorf("server %s: got type %q, want %q", tag, got[tag], kind)
		}
	}
	var public map[string]any
	_ = json.Unmarshal(servers[1].Options, &public)
	if public["server"] != "1.1.1.1" || public["domain_resolver"] != "local" || public["tag"] != nil {
		t.Errorf("public kept the wrong options: %v", public)
	}

	stored, _, err := readSetting(db, "config")
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Log   map[string]any `json:"log"`
		Dns   map[string]any `json:"dns"`
		Route map[string]any `json:"route"`
	}
	if err := json.Unmarshal([]byte(stored), &root); err != nil {
		t.Fatal(err)
	}
	if root.Dns["servers"] != nil || root.Dns["rules"] != nil || root.Route["rules"] != nil {
		t.Errorf("the lists are still in the config: %s", stored)
	}
	if root.Dns["final"] != "public" || root.Route["final"] != "direct" || root.Route["rule_set"] == nil || root.Log["level"] != "info" {
		t.Errorf("the rest of the config was not kept: %s", stored)
	}

	// A second run has nothing left to move.
	if err := to1_7_0(db); err != nil {
		t.Fatal(err)
	}
	var count int64
	db.Model(model.RouteRule{}).Count(&count)
	if count != int64(len(wantRules)) {
		t.Errorf("a second run moved the rules again: %d", count)
	}
}

// Rules that a build with the tables added before the migration ran stay,
// after the rules the config held.
func TestMoveRoutingKeepsRowsAlreadyThere(t *testing.T) {
	db := openTestDB(t)
	if err := db.AutoMigrate(&model.RouteRule{}, &model.DnsServer{}, &model.DnsRule{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.RouteRule{Name: "added", Position: 0, Rule: json.RawMessage(`{"action":"reject"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.DnsServer{Type: "local", Tag: "local", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	config := `{"dns":{"servers":[{"tag":"local","type":"udp","server":"1.1.1.1"}]},"route":{"rules":[{"action":"sniff"}]}}`
	if err := db.Create(&model.Setting{Key: "config", Value: config}).Error; err != nil {
		t.Fatal(err)
	}
	if err := to1_7_0(db); err != nil {
		t.Fatal(err)
	}
	var rules []model.RouteRule
	if err := db.Order("position").Find(&rules).Error; err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || string(rules[0].Rule) != `{"action":"sniff"}` || rules[1].Name != "added" {
		t.Errorf("got %+v", rules)
	}
	var server model.DnsServer
	if err := db.Where("tag = ?", "local").First(&server).Error; err != nil {
		t.Fatal(err)
	}
	if server.Type != "local" {
		t.Errorf("the server already there was replaced: %+v", server)
	}
}

// A database with no config row has nothing to move, and still gets the
// tables.
func TestMoveRoutingWithoutConfig(t *testing.T) {
	db := openTestDB(t)
	if err := to1_7_0(db); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"route_rules", "dns_servers", "dns_rules"} {
		if !db.Migrator().HasTable(table) {
			t.Errorf("table %s was not created", table)
		}
	}
}

// The core has always called a server without a tag by its place in the list,
// and other parts of the config may do so too.
func TestMoveRoutingKeepsImplicitDnsTags(t *testing.T) {
	db := openTestDB(t)
	config := `{"dns":{"servers":[{"type":"local"},{"type":"udp","tag":"dns-1","server":"9.9.9.9"}],"final":"0"}}`
	if err := db.Create(&model.Setting{Key: "config", Value: config}).Error; err != nil {
		t.Fatal(err)
	}
	if err := to1_7_0(db); err != nil {
		t.Fatal(err)
	}
	var tags []string
	if err := db.Model(&model.DnsServer{}).Order("id").Pluck("tag", &tags).Error; err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || tags[0] != "0" || tags[1] != "dns-1" {
		t.Errorf("got tags %v", tags)
	}
}
