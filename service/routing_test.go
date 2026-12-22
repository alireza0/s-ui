package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func routingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	// A stored config: without one the default stands in, with its own rows.
	if err := (&SettingService{}).SetConfig(`{}`); err != nil {
		t.Fatal(err)
	}
	return db
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// builtConfig decodes the config GetConfig builds.
func builtConfig(t *testing.T) map[string]map[string]json.RawMessage {
	t.Helper()
	config, err := (&ConfigService{}).GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(*config, &root); err != nil {
		t.Fatal(err)
	}
	sections := map[string]map[string]json.RawMessage{}
	for _, key := range []string{"dns", "route"} {
		var obj map[string]json.RawMessage
		_ = json.Unmarshal(root[key], &obj)
		sections[key] = obj
	}
	return sections
}

func ruleOutbounds(t *testing.T, rules json.RawMessage) []string {
	t.Helper()
	var list []map[string]any
	if err := json.Unmarshal(rules, &list); err != nil {
		t.Fatal(err)
	}
	var outbounds []string
	for _, rule := range list {
		if _, named := rule["name"]; named {
			t.Errorf("a rule reached the config with the panel's name: %v", rule)
		}
		outbound, _ := rule["outbound"].(string)
		outbounds = append(outbounds, outbound)
	}
	return outbounds
}

// The rules come out in the order the table keeps, and every action that
// changes that order does what it says.
func TestRouteRuleActions(t *testing.T) {
	db := routingTestDB(t)
	rules := RouteRuleService{}
	save := func(act string, data any) error {
		return db.Transaction(func(tx *gorm.DB) error { return rules.Save(tx, act, mustJSON(t, data)) })
	}
	rule := func(outbound string) map[string]any {
		return map[string]any{"domain": []string{outbound + ".example"}, "outbound": outbound}
	}
	order := func() string {
		return strings.Join(ruleOutbounds(t, builtConfig(t)["route"]["rules"]), ",")
	}

	for _, out := range []string{"a", "b", "c"} {
		if err := save("new", map[string]any{"name": " rule " + out + " ", "rule": rule(out)}); err != nil {
			t.Fatalf("new %s: %v", out, err)
		}
	}
	if got := order(); got != "a,b,c" {
		t.Fatalf("got %s", got)
	}
	stored, err := rules.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if stored[0].Name != "rule a" {
		t.Errorf("the name was not trimmed: %q", stored[0].Name)
	}

	ids := []uint{stored[2].Id, stored[0].Id, stored[1].Id}
	if err := save("sort", ids); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "c,a,b" {
		t.Fatalf("after sort got %s", got)
	}
	from := []uint{stored[0].Id, stored[1].Id, stored[2].Id}
	if err := save("sort", map[string]any{"ids": []uint{from[1], from[0], from[2]}, "from": from}); err == nil {
		t.Error("an order made from an old one undid the last")
	}
	if err := save("sort", map[string]any{"ids": ids, "from": ids}); err != nil {
		t.Errorf("an order made from the current one: %v", err)
	}
	if err := save("sort", ids[:2]); err == nil {
		t.Error("a sort that leaves a rule out was accepted")
	}

	if err := save("edit", map[string]any{"id": stored[0].Id, "name": "first", "rule": rule("x")}); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "c,x,b" {
		t.Fatalf("after edit got %s", got)
	}
	if err := save("edit", map[string]any{"id": 999, "rule": rule("y")}); err == nil {
		t.Error("an edit of a deleted rule was accepted")
	}

	if err := save("del", stored[2].Id); err != nil {
		t.Fatal(err)
	}
	if err := save("addbulk", []map[string]any{{"rule": rule("d")}, {"name": "e", "rule": rule("e")}}); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "x,b,d,e" {
		t.Fatalf("after del and addbulk got %s", got)
	}

	if err := save("replace", []map[string]any{{"rule": rule("z")}}); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "z" {
		t.Fatalf("after replace got %s", got)
	}

	// What sing-box cannot read is refused, and nothing of it is kept.
	for _, bad := range []any{
		map[string]any{"rule": map[string]any{"domian": []string{"typo.example"}, "outbound": "z"}},
		map[string]any{"rule": map[string]any{"domain": "a.example", "action": "teleport"}},
		map[string]any{"rule": "sniff"},
	} {
		if err := save("new", bad); err == nil {
			t.Errorf("an invalid rule was saved: %v", bad)
		}
	}
	if err := save("replace", []map[string]any{{"rule": rule("ok")}, {"rule": map[string]any{"bad": true}}}); err == nil {
		t.Error("a replace with an invalid rule was saved")
	}
	if got := order(); got != "z" {
		t.Fatalf("a refused save changed the rules: %s", got)
	}
	dns := builtConfig(t)["dns"]
	if _, ok := dns["servers"]; ok {
		t.Error("empty tables were given lists in the config")
	}
	if _, ok := dns["rules"]; ok {
		t.Error("empty tables were given lists in the config")
	}
}

// DNS rules are kept like route rules, under dns.rules.
func TestDnsRuleActions(t *testing.T) {
	db := routingTestDB(t)
	if err := (&DnsRuleService{}).Save(db, "new", mustJSON(t, map[string]any{
		"name": "block ads", "rule": map[string]any{"domain_suffix": []string{"ads.example"}, "action": "reject"},
	})); err != nil {
		t.Fatal(err)
	}
	if err := (&DnsRuleService{}).Save(db, "new", mustJSON(t, map[string]any{
		"rule": map[string]any{"domain_suffix": []string{"x"}, "action": "route", "srever": "local"},
	})); err == nil {
		t.Error("a DNS rule with an unknown key was saved")
	}
	var rules []map[string]any
	if err := json.Unmarshal(builtConfig(t)["dns"]["rules"], &rules); err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 || rules[0]["action"] != "reject" || rules[0]["name"] != nil {
		t.Errorf("got %v", rules)
	}
}

// A DNS server is stored like an outbound, and one that something still names
// cannot be deleted or renamed away.
func TestDnsServerSave(t *testing.T) {
	db := routingTestDB(t)
	servers := DnsServerService{}
	save := func(act string, data any) error {
		return db.Transaction(func(tx *gorm.DB) error { return servers.Save(tx, act, mustJSON(t, data)) })
	}
	if err := save("new", map[string]any{"type": "local", "tag": "local"}); err != nil {
		t.Fatal(err)
	}
	if err := save("new", map[string]any{"type": "https", "tag": "public", "server": "1.1.1.1", "domain_resolver": "local"}); err != nil {
		t.Fatal(err)
	}
	if err := save("new", map[string]any{"type": "udp", "tag": "public", "server": "8.8.8.8"}); err == nil {
		t.Error("a second server with the same tag was saved")
	}
	if err := save("new", map[string]any{"type": "carrier-pigeon", "tag": "slow"}); err == nil {
		t.Error("a server of an unknown type was saved")
	}
	if err := save("new", map[string]any{"type": "local"}); err == nil {
		t.Error("a server without a tag was saved")
	}

	var built []map[string]any
	if err := json.Unmarshal(builtConfig(t)["dns"]["servers"], &built); err != nil {
		t.Fatal(err)
	}
	if len(built) != 2 || built[1]["tag"] != "public" || built[1]["server"] != "1.1.1.1" || built[1]["id"] != nil {
		t.Fatalf("got %v", built)
	}

	expectUsed := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
	// public names local as its resolver
	expectUsed(t, save("del", "local"), "DNS server [public]")
	var local model.DnsServer
	if err := db.Where("tag = ?", "local").First(&local).Error; err != nil {
		t.Fatal(err)
	}
	expectUsed(t, save("edit", map[string]any{"id": local.Id, "type": "local", "tag": "host"}), "DNS server [public]")
	if err := save("edit", map[string]any{"id": local.Id, "type": "local", "tag": "local", "prefer_go": true}); err != nil {
		t.Fatalf("an edit keeping the tag was refused: %v", err)
	}

	if err := db.Create(&model.Outbound{Type: "direct", Tag: "out", Options: json.RawMessage(`{"domain_resolver":{"server":"public"}}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Type: "hysteria2", Tag: "hy", Options: json.RawMessage(`{"realm":{"stun_servers":["stun.example"],"stun_domain_resolver":"public"}}`)}).Error; err != nil {
		t.Fatal(err)
	}
	setFullConfig(t, `{
		"dns": {"final": "public", "rules": [{"domain": ["a.example"], "action": "route", "server": "public"}]},
		"route": {"default_domain_resolver": "public", "rules": [{"action": "resolve", "server": "public"}]},
		"ntp": {"enabled": true, "server": "time.example", "domain_resolver": "public"}
	}`)
	// setFullConfig replaced the servers too
	if err := save("new", map[string]any{"type": "https", "tag": "public", "server": "1.1.1.1"}); err != nil {
		t.Fatal(err)
	}
	refs, err := dnsServerReferences(db, "public")
	if err != nil {
		t.Fatal(err)
	}
	want := "dns.final, route.default_domain_resolver, the base config, DNS rule #1, route rule #1, outbound [out], inbound [hy]"
	if got := strings.Join(refs, ", "); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if refs, _ := dnsServerReferences(db, "other"); len(refs) != 0 {
		t.Errorf("an unused server is reported as used: %v", refs)
	}
}

// A base config posted with one of the lists the tables hold is refused: the
// list would be dropped without a word when the core is built.
func TestConfigSaveRefusesTableLists(t *testing.T) {
	s := lifecycleService(t)
	for _, config := range []string{
		`{"route":{"rules":[]}}`,
		`{"dns":{"servers":[{"type":"local","tag":"local"}]}}`,
		`{"dns":{"rules":[]}}`,
	} {
		_, err := s.Save("config", "set", json.RawMessage(config), "", "admin", "localhost", "")
		if err == nil || !strings.Contains(err.Error(), "not part of the base config") {
			t.Errorf("%s: got %v", config, err)
		}
	}
}

// A new installation gets the default rows, and a reset of the settings puts
// them back together with the default base config that names them.
func TestDefaultRoutingRows(t *testing.T) {
	db := clientTestDB(t)
	settings := SettingService{}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	count := func(m any) int64 {
		var n int64
		db.Model(m).Count(&n)
		return n
	}
	if count(&model.RouteRule{}) != int64(len(defaultRouteRules)) || count(&model.DnsServer{}) != int64(len(defaultDnsServers)) {
		t.Fatal("a new installation did not get the default rows")
	}

	if err := db.Create(&model.DnsServer{Type: "udp", Tag: "mine", Options: json.RawMessage(`{"server":"9.9.9.9"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	// A start with the config stored adds nothing.
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	if count(&model.DnsServer{}) != int64(len(defaultDnsServers))+1 {
		t.Fatal("the rows were reset while the config was stored")
	}

	if err := settings.ResetSettings(); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	if count(&model.DnsServer{}) != int64(len(defaultDnsServers)) || count(&model.RouteRule{}) != int64(len(defaultRouteRules)) {
		t.Error("a reset did not bring the default rows back")
	}
}

// An import changes the rules and the rule-sets they name in one save: either
// alone would leave a rule naming a rule-set that is not there.
func TestRouteRuleImport(t *testing.T) {
	db := routingTestDB(t)
	setFullConfig(t, `{"route":{"final":"direct","rule_set":[{"tag":"old","type":"local","format":"binary","path":"old.srs"}],
		"rules":[{"rule_set":"old","outbound":"direct"}]}}`)
	rules := RouteRuleService{}
	ruleSet := func(tag string) map[string]any {
		return map[string]any{"tag": tag, "type": "local", "format": "binary", "path": tag + ".srs"}
	}
	importData := func(mode string, final string, tags ...string) json.RawMessage {
		var sets []any
		var list []any
		for _, tag := range tags {
			sets = append(sets, ruleSet(tag))
			list = append(list, map[string]any{"name": tag, "rule": map[string]any{"rule_set": tag, "outbound": "direct"}})
		}
		return mustJSON(t, map[string]any{"mode": mode, "rules": list, "rule_set": sets, "final": final})
	}
	state := func() (string, string, string) {
		built := builtConfig(t)["route"]
		var sets []map[string]any
		_ = json.Unmarshal(built["rule_set"], &sets)
		var setTags []string
		for _, rs := range sets {
			setTags = append(setTags, rs["tag"].(string))
		}
		var list []map[string]any
		_ = json.Unmarshal(built["rules"], &list)
		var ruleTags []string
		for _, rule := range list {
			ruleTags = append(ruleTags, rule["rule_set"].(string))
		}
		var final string
		_ = json.Unmarshal(built["final"], &final)
		return strings.Join(setTags, ","), strings.Join(ruleTags, ","), final
	}

	if err := rules.Import(db, importData("merge", "", "old", "geo")); err != nil {
		t.Fatal(err)
	}
	if sets, list, final := state(); sets != "old,geo" || list != "old,old,geo" || final != "direct" {
		t.Errorf("merge: rule-sets %s, rules %s, final %s", sets, list, final)
	}
	if err := rules.Import(db, importData("replace", "proxy", "ads")); err != nil {
		t.Fatal(err)
	}
	if sets, list, final := state(); sets != "ads" || list != "ads" || final != "proxy" {
		t.Errorf("replace: rule-sets %s, rules %s, final %s", sets, list, final)
	}
	if err := rules.Import(db, json.RawMessage(`{"mode":"merge","rules":[{"rule":{"bad":1}}],"rule_set":[]}`)); err == nil {
		t.Error("an import with an invalid rule was accepted")
	}

}

// Until a config is stored, the default one stands in for it, and the default
// rows with it: that config names DNS servers the empty tables do not have.
func TestDefaultConfigComesWithItsRows(t *testing.T) {
	clientTestDB(t)
	built := builtConfig(t)
	var servers []map[string]any
	if err := json.Unmarshal(built["dns"]["servers"], &servers); err != nil || len(servers) != len(defaultDnsServers) {
		t.Fatalf("servers: %v %v", servers, err)
	}
	var rules []any
	if err := json.Unmarshal(built["route"]["rules"], &rules); err != nil || len(rules) != len(defaultRouteRules) {
		t.Fatalf("rules: %v %v", rules, err)
	}
}

// With the core running, a change to the rules, the DNS servers, the DNS rules
// or the routing parts of the base config reaches it without a restart, and
// what it cannot load is refused with nothing stored. A change to any other
// part of the base config still restarts it.
func TestRoutingSavesReloadTheRunningCore(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	box := corePtr.GetInstance()
	save := func(obj, act string, data any) error {
		_, err := s.Save(obj, act, mustJSON(t, data), "", "admin", "localhost", "")
		return err
	}
	rules := func() int { return len(corePtr.GetInstance().Router().Rules()) }
	sameBox := func(t *testing.T) {
		t.Helper()
		if corePtr.GetInstance() != box {
			t.Fatal("the core was restarted")
		}
	}

	if err := save("rules", "new", map[string]any{"name": "ads", "rule": map[string]any{"domain": []string{"ads.example"}, "action": "reject"}}); err != nil {
		t.Fatal(err)
	}
	sameBox(t)
	if rules() != 1 {
		t.Fatalf("the core has %d rules", rules())
	}
	if err := save("rules", "new", map[string]any{"rule": map[string]any{"domain": []string{"x.example"}, "outbound": "nowhere"}}); err == nil {
		t.Fatal("a rule naming an outbound that does not exist was saved")
	}
	var count int64
	database.GetDB().Model(model.RouteRule{}).Count(&count)
	if count != 1 || rules() != 1 {
		t.Fatalf("a refused rule was kept: %d stored, %d in the core", count, rules())
	}

	if err := save("dnsservers", "new", map[string]any{"type": "local", "tag": "host"}); err != nil {
		t.Fatal(err)
	}
	if err := save("dnsrules", "new", map[string]any{"rule": map[string]any{"domain": []string{"a.example"}, "action": "route", "server": "host"}}); err != nil {
		t.Fatal(err)
	}
	if err := save("dnsrules", "new", map[string]any{"rule": map[string]any{"domain": []string{"b.example"}, "action": "route", "server": "nowhere"}}); err == nil {
		t.Fatal("a DNS rule naming a server that does not exist was saved")
	}
	if err := save("config", "set", map[string]any{"log": map[string]any{"level": "error"}, "dns": map[string]any{"final": "host"}}); err != nil {
		t.Fatal(err)
	}
	sameBox(t)
	if err := save("config", "set", map[string]any{"log": map[string]any{"level": "error"}, "dns": map[string]any{"final": "nowhere"}}); err == nil {
		t.Fatal("a final DNS server that does not exist was saved")
	}
	sameBox(t)
	if err := save("rules", "del", 1); err != nil {
		t.Fatal(err)
	}
	sameBox(t)
	if rules() != 0 {
		t.Fatalf("the core still has %d rules", rules())
	}

	if err := save("config", "set", map[string]any{"log": map[string]any{"level": "warn"}, "dns": map[string]any{"final": "host"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for corePtr.GetInstance() == box || corePtr.GetInstance() == nil {
		if time.Now().After(deadline) {
			t.Fatal("a change outside the routing did not restart the core")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRoutingOnlyChange(t *testing.T) {
	cases := []struct {
		before, after string
		want          bool
	}{
		{`{"dns":{"final":"a"}}`, `{"dns":{"final":"b","servers":[]}}`, true},
		{`{"route":{"final":"x","rule_set":[]}}`, `{"route":{"final":"x","rule_set":[{"tag":"l","type":"local","path":"a"}]}}`, true},
		{`{"route":{"final":"x"}}`, `{"route":{"final":"y"}}`, false},
		{`{"log":{"level":"info"}}`, `{"log":{"level":"warn"}}`, false},
		// the default HTTP client GetConfig declares for it belongs to the routing
		{`{"route":{}}`, `{"route":{"rule_set":[{"tag":"r","type":"remote","url":"https://example.com/r.srs"}]}}`, true},
		{`{"log":{"level":"info"},"dns":{}}`, `{"dns":{},"log":{"level":"info"}}`, true},
	}
	for _, tc := range cases {
		if got := routingOnlyChange(tc.before, tc.after); got != tc.want {
			t.Errorf("%s -> %s: got %v", tc.before, tc.after, got)
		}
	}
}

// A save that fails after the core was given its routing takes that back: the
// operator is told nothing was saved, and the core must not say otherwise.
func TestRoutingIsTakenBackWithTheSave(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	box := corePtr.GetInstance()
	db := database.GetDB()
	rule := mustJSON(t, map[string]any{"rule": map[string]any{"domain": []string{"a.example"}, "action": "reject"}})

	if err := db.Exec("CREATE TRIGGER no_changes BEFORE INSERT ON changes BEGIN SELECT RAISE(ABORT, 'no'); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save("rules", "new", rule, "", "admin", "localhost", ""); err == nil {
		t.Fatal("the save did not fail")
	}
	if corePtr.GetInstance() != box || len(box.Router().Rules()) != 0 {
		t.Fatalf("the core kept %d rule(s) of a save that failed", len(corePtr.GetInstance().Router().Rules()))
	}

	if err := db.Exec("DROP TRIGGER no_changes").Error; err != nil {
		t.Fatal(err)
	}
	failCommits(t)
	if _, err := s.Save("rules", "new", rule, "", "admin", "localhost", ""); err == nil {
		t.Fatal("the commit did not fail")
	}
	if corePtr.GetInstance() != box || len(box.Router().Rules()) != 0 {
		t.Fatal("the core kept a rule whose commit failed")
	}
}

// A DNS server that belongs to an endpoint cannot be replaced in a running
// core, so the save asks for a restart and is not refused.
func TestBoundDnsServerAsksForARestart(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	if err := database.GetDB().Create(&model.Endpoint{Type: "tailscale", Tag: "ep", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.DnsServer{Type: "tailscale", Tag: "ts", Options: json.RawMessage(`{"endpoint":"ep"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	plan, err := s.planRouting("rules", "new", mustJSON(t, map[string]any{"rule": map[string]any{"domain": []string{"a.example"}, "action": "reject"}}), "")
	if !plan.restart || err != nil {
		t.Errorf("restart=%v err=%v", plan.restart, err)
	}
}
