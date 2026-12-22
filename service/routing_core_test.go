package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func routingSave(s *ConfigService, obj string, act string, data string) error {
	_, err := s.Save(obj, act, json.RawMessage(data), "", "admin", "localhost", "")
	return err
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

// A save made while the core starts ends that start: it was given the config
// from before the save, and may wait on a host the save just took out.
func TestSaveEndsAStartUnderWay(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	started := hangingStart(t)
	mustFinish(t, "the save", func() {
		if err := routingSave(s, "config", "set", `{"log":{"level":"warn"}}`); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		corePtr.CancelStart()
		t.Fatal("the start still hangs after the save")
	}
	t.Cleanup(func() { _ = s.StopCore() })
}

// A rule saved during a start is in the core that comes up.
func TestRuleSavedDuringAStartReachesTheCore(t *testing.T) {
	s := lifecycleService(t)
	requested, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(requested); <-release })
		_, _ = w.Write([]byte(`{"version":3,"rules":[{"domain":["z.example"]}]}`))
	}))
	t.Cleanup(host.Close)
	if err := s.SettingService.SetConfig(fmt.Sprintf(`{"log":{"level":"error"},"route":{"rule_set":[{"type":"remote","tag":"ads","format":"source","url":%q}]}}`, host.URL)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.StartCore() }()
	<-requested
	if err := routingSave(s, "rules", "new", `{"rule":{"domain":["bad.example"],"action":"reject"}}`); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done
	t.Cleanup(func() { _ = s.StopCore() })
	waitFor(t, "a core with the stored rule", func() bool {
		if !corePtr.IsRunning() {
			_ = s.RestartCore() // the watchdog, without its cooldown
		}
		box := corePtr.GetInstance()
		return box != nil && len(box.Router().Rules()) == 1
	})
}

// What needs a DNS server is not only what a routing reload builds. A save the
// core would only stumble over at its next start is refused.
func TestSaveKeepsTheCoreStartable(t *testing.T) {
	local := func(tags ...string) []any {
		var rows []any
		for _, tag := range tags {
			rows = append(rows, &model.DnsServer{Type: "local", Tag: tag, Options: json.RawMessage(`{}`)})
		}
		return rows
	}
	openconnect := &model.Endpoint{Type: "openconnect", Tag: "oc", Options: json.RawMessage(`{"server":"https://vpn.invalid","username":"u","password":"p"}`)}
	cases := []struct {
		name           string
		rows           []any
		obj, act, data string
		want           string
	}{
		{"resolver of an inbound", append(local("a", "b"), &model.Inbound{Type: "shadowtls", Tag: "st", Enable: true,
			Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":0,"version":1,"handshake":{"server":"example.com","server_port":443,"domain_resolver":"b"}}`)}),
			"dnsservers", "del", `"b"`, "inbound [st]"},
		{"resolver of a Reality handshake", append(local("a", "b"), &model.Tls{Name: "r", Client: json.RawMessage(`{}`),
			Server: json.RawMessage(`{"enabled":true,"reality":{"enabled":true,"handshake":{"server":"example.com","server_port":443,"domain_resolver":"b"}}}`)}),
			"dnsservers", "del", `"b"`, "TLS [r]"},
		{"preferred_by of a DNS rule", append(local("a", "b"), &model.DnsRule{Rule: json.RawMessage(`{"preferred_by":"b","action":"route","server":"a"}`)}),
			"dnsservers", "del", `"b"`, "DNS rule #1"},
		{"second server without a resolver for an endpoint", append(local("a"), openconnect),
			"dnsservers", "new", `{"type":"udp","tag":"b","server":"1.1.1.1"}`, "missing domain resolver"},
		{"detour of a DNS server", []any{&model.Outbound{Type: "direct", Tag: "px", Options: json.RawMessage(`{"connect_timeout":"5s"}`)},
			&model.DnsServer{Type: "udp", Tag: "a", Options: json.RawMessage(`{"server":"1.1.1.1","detour":"px"}`)}},
			"outbounds", "del", `"px"`, "DNS server [a]"},
		{"rule with a rule-set that is not stored", local("a"),
			"rules", "new", `{"rule":{"rule_set":["unsaved"],"action":"reject"}}`, "rule-set not found: unsaved"},
	}
	for _, running := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s, running=%v", tc.name, running), func(t *testing.T) {
				s := lifecycleService(t)
				if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
					t.Fatal(err)
				}
				for _, row := range tc.rows {
					// a fresh id each time the case runs
					switch r := row.(type) {
					case *model.DnsServer:
						r.Id = 0
					case *model.Endpoint:
						r.Id = 0
					case *model.Inbound:
						r.Id = 0
					case *model.Tls:
						r.Id = 0
					case *model.DnsRule:
						r.Id = 0
					case *model.Outbound:
						r.Id = 0
					}
					if err := database.GetDB().Create(row).Error; err != nil {
						t.Fatal(err)
					}
				}
				if running {
					if err := s.StartCore(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.StopCore() })
				} else if err := s.SettingService.SetMaintenance(true); err != nil {
					t.Fatal(err)
				}
				if err := routingSave(s, tc.obj, tc.act, tc.data); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("want %q, got %v", tc.want, err)
				}
			})
		}
	}
}

// A stored config that is broken already is mended one save at a time.
func TestSaveMendsABrokenConfigInSteps(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"},"dns":{"final":"gone"},"route":{"final":"nowhere"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.SettingService.SetMaintenance(true); err != nil {
		t.Fatal(err)
	}
	if err := routingSave(s, "dnsservers", "new", `{"type":"local","tag":"gone"}`); err != nil {
		t.Errorf("the first of two repairs was refused: %v", err)
	}
	if err := routingSave(s, "config", "set", `{"log":{"level":"error"},"dns":{"final":"gone"}}`); err != nil {
		t.Errorf("the second repair was refused: %v", err)
	}
	if err := routingSave(s, "config", "set", `{"log":{"level":"error"},"dns":{"final":"other"}}`); err == nil {
		t.Error("the mended config was broken again")
	}
}

// A fault the core can run with, stored by an earlier version, does not let a
// save through that it cannot run with.
func TestStoredFaultDoesNotHideANewOne(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"},"http_clients":[{"tag":"h","detour":"gone"}]}`); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	if err := routingSave(s, "dnsservers", "new", `{"type":"local","tag":"l"}`); err != nil {
		t.Fatal(err)
	}
	if err := routingSave(s, "dnsservers", "new", `{"type":"fakeip","tag":"f","inet4_range":"198.18.0.0/15"}`); err != nil {
		t.Fatal(err)
	}
	if err := routingSave(s, "rules", "new", `{"rule":{"rule_set":["missing"],"action":"reject"}}`); err == nil || !strings.Contains(err.Error(), "rule-set not found: missing") {
		t.Errorf("got %v", err)
	}
	waitFor(t, "a running core", func() bool { return corePtr.IsRunning() })
}

// While a save waits for a rule-set to download, others are not kept waiting
// for the database, and a stop ends the wait.
func TestSlowRuleSetDoesNotHoldTheDatabase(t *testing.T) {
	s := lifecycleService(t)
	base := `{"log":{"level":"error"},"http_clients":[{"tag":"c"}],"route":{"default_http_client":"c"%s}}`
	if err := s.SettingService.SetConfig(fmt.Sprintf(base, "")); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	requested, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	host := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		first.Do(func() { close(requested) })
		<-release
	}))
	t.Cleanup(host.Close)
	result := make(chan error, 1)
	go func() {
		result <- routingSave(s, "config", "set", fmt.Sprintf(base, fmt.Sprintf(`,"rule_set":[{"type":"remote","tag":"x","format":"source","url":%q}]`, host.URL)))
	}()
	<-requested
	mustFinish(t, "another save", func() {
		if err := routingSave(s, "outbounds", "new", `{"type":"direct","tag":"other"}`); err != nil {
			t.Error(err)
		}
	})
	close(release)
	// The host answers with nothing a rule-set can be read from.
	if err := <-result; err == nil {
		t.Error("a rule-set that cannot be read was saved")
	}
	var stored model.Setting
	if err := database.GetDB().Where("key = ?", "config").First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.Value, "rule_set") {
		t.Error("the refused rule-set is stored")
	}
}

// Renaming a rule changes nothing the core knows of.
func TestRenamingARuleLeavesTheCoreAlone(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.RouteRule{Name: "a", Rule: json.RawMessage(`{"action":"sniff"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	rule := corePtr.GetInstance().Router().Rules()[0]
	if err := routingSave(s, "rules", "edit", `{"id":1,"name":"b","rule":{"action":"sniff"}}`); err != nil {
		t.Fatal(err)
	}
	if corePtr.GetInstance().Router().Rules()[0] != rule {
		t.Error("the routing was reloaded for a name")
	}
	rows, _ := (&RouteRuleService{}).GetAll()
	if rows[0].Name != "b" {
		t.Errorf("the name was not stored: %q", rows[0].Name)
	}
}

// The HTTP client a rule-set downloads with is needed at the next start only.
func TestSaveKeepsTheHTTPClientOfARuleSet(t *testing.T) {
	s := lifecycleService(t)
	config := func(client string) string {
		return fmt.Sprintf(`{"log":{"level":"error"},"http_clients":[{"tag":%q}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"http://127.0.0.1:1/x","http_client":"dl"}]}}`, client)
	}
	if err := s.SettingService.SetConfig(config("dl")); err != nil {
		t.Fatal(err)
	}
	if err := s.SettingService.SetMaintenance(true); err != nil {
		t.Fatal(err)
	}
	if err := routingSave(s, "config", "set", config("renamed")); err == nil || !strings.Contains(err.Error(), "http_client not found: dl") {
		t.Errorf("got %v", err)
	}
}

// A preferred_by rule holds its endpoint from the moment it starts, which is
// before the save commits. An endpoint edited in between would leave the rule
// with the closed one.
func TestPreparedRoutingNeedsTheSameEndpoints(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	endpoint := func(mtu int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"mtu":%d,"address":["172.16.0.2/32"],"private_key":"YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=","peers":[{"address":"127.0.0.1","port":2408,"public_key":"YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=","allowed_ips":["0.0.0.0/0"]}]}`, mtu))
	}
	db := database.GetDB()
	if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "wg", Options: endpoint(1400)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	rule := json.RawMessage(`{"rule":{"preferred_by":["wg"],"action":"reject"}}`)
	plan, err := s.planRouting("rules", "new", rule, "")
	if err != nil || plan.prepared == nil {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	defer plan.prepared.Discard()
	if err := db.Model(&model.Endpoint{}).Where("tag = ?", "wg").Update("options", endpoint(1300)).Error; err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	defer tx.Rollback()
	if _, err := s.saveRouting(tx, "rules", "new", rule, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.confirmPlan(tx, plan); err != errSavedMeanwhile {
		t.Errorf("got %v", err)
	}
}

// An edit made from an older content of the row is refused; a caller that
// sends no stamp is not checked.
func TestStaleRowEditIsRefused(t *testing.T) {
	db := routingTestDB(t)
	rules, servers := RouteRuleService{}, DnsServerService{}
	if err := rules.Save(db, "new", json.RawMessage(`{"name":"a","rule":{"action":"sniff"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := servers.Save(db, "new", json.RawMessage(`{"type":"local","tag":"a"}`)); err != nil {
		t.Fatal(err)
	}
	rows, _ := rules.GetAll()
	list, _ := servers.GetAll()
	stamp := string(list[0]["stamp"])
	editRule := func(name, stamp string) error {
		return rules.Save(db, "edit", json.RawMessage(fmt.Sprintf(`{"id":1,"stamp":%q,"name":%q,"rule":{"action":"sniff"}}`, stamp, name)))
	}
	editServer := func(options string) error {
		return servers.Save(db, "edit", json.RawMessage(`{"id":1,"type":"local","tag":"a",`+options+`}`))
	}
	if err := editRule("b", rows[0].Stamp); err != nil {
		t.Errorf("a current edit: %v", err)
	}
	if err := editRule("c", rows[0].Stamp); err == nil {
		t.Error("a stale edit of a rule was saved")
	}
	if err := editRule("d", ""); err != nil {
		t.Errorf("an edit without a stamp: %v", err)
	}
	if err := rules.Save(db, "del", json.RawMessage(fmt.Sprintf(`{"id":1,"stamp":%q}`, rows[0].Stamp))); err == nil {
		t.Error("a rule was deleted from a page that shows another content")
	}
	rows, _ = rules.GetAll()
	if len(rows) != 1 {
		t.Fatalf("%d rules left", len(rows))
	}
	if err := rules.Save(db, "del", json.RawMessage(fmt.Sprintf(`{"id":1,"stamp":%q}`, rows[0].Stamp))); err != nil {
		t.Errorf("a current deletion: %v", err)
	}
	if rows, _ = rules.GetAll(); len(rows) != 0 {
		t.Error("the rule is still there")
	}
	if err := editServer(`"prefer_go":true,"stamp":` + stamp); err != nil {
		t.Errorf("a current edit: %v", err)
	}
	if err := editServer(`"stamp":` + stamp); err == nil {
		t.Error("a stale edit of a DNS server was saved")
	}
	var stored model.DnsServer
	db.First(&stored)
	if strings.Contains(string(stored.Options), "stamp") {
		t.Errorf("the stamp was stored: %s", stored.Options)
	}
}

// sing-box takes a list of tags for a rule-set.
func TestImportRuleSetWithSeveralTags(t *testing.T) {
	db := routingTestDB(t)
	rules := RouteRuleService{}
	for _, tc := range []struct {
		ruleSets string
		want     int
		refused  bool
	}{
		{`[{"type":"local","tag":["a","b"],"format":"source","path":"{tag}.json"}]`, 1, false},
		{`[{"type":"local","tag":"b","format":"source","path":"b.json"},{"type":"local","tag":"c","format":"source","path":"c.json"}]`, 2, false},
		{`[{"type":"local","format":"source","path":"b.json"}]`, 2, true},
		{`["x"]`, 2, true},
	} {
		err := rules.Import(db, json.RawMessage(`{"mode":"merge","rule_set":`+tc.ruleSets+`}`))
		if (err != nil) != tc.refused {
			t.Errorf("%s: %v", tc.ruleSets, err)
		}
		var stored []any
		_ = json.Unmarshal(builtConfig(t)["route"]["rule_set"], &stored)
		if len(stored) != tc.want {
			t.Errorf("%s: %d rule-sets stored, want %d", tc.ruleSets, len(stored), tc.want)
		}
	}
}

// The config a save is checked with has one user per inbound: the number of
// clients must not decide how long the database is locked.
func TestCheckedConfigHasOneUserPerInbound(t *testing.T) {
	db := routingTestDB(t)
	if err := db.Create(&model.Inbound{Type: "trojan", Tag: "in", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":1}`)}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		createClient(t, db, &model.Client{Enable: true, Name: fmt.Sprint("c", i), Inbounds: json.RawMessage(`[1]`),
			Config: json.RawMessage(fmt.Sprintf(`{"trojan":{"name":"c%d","password":"p%d"}}`, i, i))})
	}
	for maxUsers, want := range map[int]int{0: 5, 1: 1} {
		routing, err := loadRouting(db)
		if err != nil {
			t.Fatal(err)
		}
		config, err := (&ConfigService{}).buildConfig(db, routing, maxUsers)
		if err != nil {
			t.Fatal(err)
		}
		var built struct {
			Inbounds []struct {
				Users []any `json:"users"`
			} `json:"inbounds"`
		}
		_ = json.Unmarshal(*config, &built)
		if len(built.Inbounds) != 1 || len(built.Inbounds[0].Users) != want {
			t.Errorf("maxUsers %d: %+v", maxUsers, built)
		}
	}
}

// The running core has a loaded rule-set in memory and does without its client.
// The next start does not.
func TestLoadedRuleSetKeepsAWorkingClient(t *testing.T) {
	s := lifecycleService(t)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":3,"rules":[{"domain":["z.example"]}]}`))
	}))
	t.Cleanup(host.Close)
	config := func(detour string) string {
		return fmt.Sprintf(`{"log":{"level":"error"},"http_clients":[{"tag":"c","detour":%q}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":%q,"http_client":"c"}]}}`, detour, host.URL)
	}
	if err := s.SettingService.SetConfig(config("px")); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Outbound{Id: 7, Type: "direct", Tag: "px", Options: json.RawMessage(`{"connect_timeout":"5s"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	for _, save := range [][3]string{
		{"config", "set", config("direct")},
		{"outbounds", "edit", `{"id":7,"type":"direct","tag":"px"}`},
	} {
		if err := routingSave(s, save[0], save[1], save[2]); err == nil || !strings.Contains(err.Error(), "empty direct outbound") {
			t.Errorf("%s: %v", save[0], err)
		}
	}
	if err := s.RestartCore(); err != nil {
		t.Errorf("the core does not start any more: %v", err)
	}
}

// The first remote rule-set brings a default HTTP client with it. It is tried
// out like any other before it is stored, and needs no restart.
func TestFirstRemoteRuleSetIsTriedOut(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	box := corePtr.GetInstance()
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/good" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":3,"rules":[{"domain":["z.example"]}]}`))
	}))
	t.Cleanup(host.Close)
	config := func(path string) string {
		return fmt.Sprintf(`{"log":{"level":"error"},"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":%q}]}}`, host.URL+path)
	}
	if err := routingSave(s, "config", "set", config("/bad")); err == nil {
		t.Error("a rule-set that is not there was saved")
	}
	if err := routingSave(s, "config", "set", config("/good")); err != nil {
		t.Errorf("a good rule-set: %v", err)
	}
	if corePtr.GetInstance() != box {
		t.Error("the core was restarted")
	}
	if err := s.RestartCore(); err != nil {
		t.Errorf("the core does not start with what was saved: %v", err)
	}
}

// A restart waits for its turn and is not lost, whatever the start it finds is
// doing; several at once come down to one.
func TestRestartWaitsForItsTurn(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	lifecycleMu.Lock() // a start that cannot be cancelled yet
	done := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() { done <- s.restartWithStored() }()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if err := database.GetDB().Create(&model.RouteRule{Rule: json.RawMessage(`{"action":"sniff"}`)}).Error; err != nil {
		t.Fatal(err)
	}
	lifecycleMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if box := corePtr.GetInstance(); box == nil || len(box.Router().Rules()) != 1 {
		t.Error("the core does not run what was stored last")
	}
}

// Outbounds and endpoints that the base config or a DNS server needs stay.
func TestUsedOutboundsAndEndpointsStay(t *testing.T) {
	db := routingTestDB(t)
	setFullConfig(t, `{"http_clients":[{"tag":"dl","detour":"px"}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://h.invalid/x","download_detour":"old"}]},"dns":{"servers":[{"type":"tailscale","tag":"ts","endpoint":"ep"}]}}`)
	if err := db.Create(&model.Outbound{Type: "direct", Tag: "px", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Endpoint{Type: "tailscale", Tag: "ep", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&OutboundService{}).Save(db, "del", json.RawMessage(`"px"`)); err == nil || !strings.Contains(err.Error(), "the base config") {
		t.Errorf("outbound: %v", err)
	}
	if err := db.Create(&model.Outbound{Type: "direct", Tag: "old", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&OutboundService{}).Save(db, "del", json.RawMessage(`"old"`)); err == nil || !strings.Contains(err.Error(), "the base config") {
		t.Errorf("outbound by download_detour: %v", err)
	}
	if err := (&EndpointService{}).Save(db, "del", json.RawMessage(`"ep"`)); err == nil || !strings.Contains(err.Error(), "DNS server [ts]") {
		t.Errorf("endpoint: %v", err)
	}
}

// What the check needs is read ahead of the transaction of the save. An inbound
// that is saved in between is checked again, with the save refused if it needs
// what the save takes away.
func TestPlanIsCheckedAgainAfterAnotherSave(t *testing.T) {
	s := lifecycleService(t)
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	for _, tag := range []string{"a", "b"} {
		if err := db.Create(&model.DnsServer{Type: "local", Tag: tag, Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	edit := json.RawMessage(`{"id":2,"type":"local","tag":"c"}`)
	plan, err := s.planRouting("dnsservers", "edit", edit, "")
	if err != nil || !plan.restart {
		t.Fatalf("%+v %v", plan, err)
	}
	confirm := func() error {
		tx := db.Begin()
		defer tx.Rollback()
		if err := tx.Exec("UPDATE dns_servers SET tag = 'c' WHERE id = 2").Error; err != nil {
			t.Fatal(err)
		}
		return s.confirmPlan(tx, plan)
	}
	if err := confirm(); err != nil {
		t.Errorf("nothing else was saved: %v", err)
	}
	inbound := &model.Inbound{Type: "shadowtls", Tag: "st", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":0,"version":1,"handshake":{"server":"example.com","server_port":443,"domain_resolver":"a"}}`)}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := confirm(); err != nil {
		t.Errorf("an inbound that needs another server: %v", err)
	}
	if err := db.Model(inbound).Update("options", []byte(strings.Replace(string(inbound.Options), `"a"`, `"b"`, 1))).Error; err != nil {
		t.Fatal(err)
	}
	// Before the save the core starts with it, after it no more.
	if err := confirm(); err == nil || !strings.Contains(err.Error(), "domain resolver not found: b") {
		t.Errorf("an inbound that needs the renamed server: %v", err)
	}
}

// A save that needs a restart is tried out like any other: a routing that does
// not start is refused, and does not take the running core down.
func TestRestartingSaveIsTriedOut(t *testing.T) {
	for name, tc := range map[string]struct{ obj, act, data string }{
		"second DNS server": {"dnsservers", "new", `{"type":"udp","tag":"b","server":"1.1.1.1","detour":"direct"}`},
		"base config":       {"config", "set", `{"log":{"level":"warn"},"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"http://127.0.0.1:1/x"}]}}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := lifecycleService(t)
			if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
				t.Fatal(err)
			}
			db := database.GetDB()
			if err := db.Create(&model.DnsServer{Type: "local", Tag: "a", Options: json.RawMessage(`{}`)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.StartCore(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.StopCore() })
			box := corePtr.GetInstance()
			if err := routingSave(s, tc.obj, tc.act, tc.data); err == nil {
				t.Error("a routing that does not start was saved")
			}
			if corePtr.GetInstance() != box {
				t.Error("the core was restarted")
			}
		})
	}
}

// After a reset of the settings the defaults are stored once, and before a
// save adds to them.
func TestSaveAfterASettingsReset(t *testing.T) {
	s := lifecycleService(t)
	settings := SettingService{}
	for i := 0; i < 10; i++ {
		if err := settings.ResetSettings(); err != nil {
			t.Fatal(err)
		}
		var both sync.WaitGroup
		for j := 0; j < 2; j++ {
			both.Add(1)
			go func() { defer both.Done(); _, _ = settings.GetAllSetting() }()
		}
		both.Wait()
		if rows, _ := (&RouteRuleService{}).GetAll(); len(rows) != len(defaultRouteRules) {
			t.Fatalf("%d default rules", len(rows))
		}
	}
	if err := settings.ResetSettings(); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "maintenance", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := routingSave(s, "rules", "new", `{"name":"mine","rule":{"port":[1],"action":"reject"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	if rows, _ := (&RouteRuleService{}).GetAll(); len(rows) != len(defaultRouteRules)+1 || rows[len(rows)-1].Name != "mine" {
		t.Errorf("the saved rule is gone: %d rules", len(rows))
	}
}

func TestServiceOfADnsServerStays(t *testing.T) {
	db := routingTestDB(t)
	setFullConfig(t, `{"dns":{"servers":[{"type":"resolved","tag":"r","service":"res"}]}}`)
	if err := db.Create(&model.Service{Type: "resolved", Tag: "res", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	services := ServicesService{}
	for _, tc := range [][2]string{{"del", `"res"`}, {"edit", `{"id":1,"type":"resolved","tag":"other"}`}, {"edit", `{"id":1,"type":"derp","tag":"res"}`}} {
		if err := services.Save(db, tc[0], json.RawMessage(tc[1])); err == nil || !strings.Contains(err.Error(), "DNS server [r]") {
			t.Errorf("%v: %v", tc, err)
		}
	}
	// Any other edit is stored and starts the core again.
	edit := json.RawMessage(`{"id":1,"type":"resolved","tag":"res","listen_port":53}`)
	if held, err := editedServiceIsHeld(db, edit); err != nil || !held {
		t.Errorf("held=%v %v", held, err)
	}
	if err := services.Save(db, "edit", edit); err != nil {
		t.Errorf("an edit that keeps tag and type: %v", err)
	}
	if err := db.Create(&model.Service{Type: "derp", Tag: "free", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	if held, err := editedServiceIsHeld(db, json.RawMessage(`{"id":2,"type":"derp","tag":"free"}`)); err != nil || held {
		t.Errorf("a service nothing uses: held=%v %v", held, err)
	}
}

// A DNS server keeps the outbound it dials through from its first question on,
// and an edit closes that one. The server must go on with the edited outbound,
// and the connections of the clients must not notice.
func TestEditedOutboundReachesTheDNSServer(t *testing.T) {
	s := lifecycleService(t)
	// A proxy that only counts who asks it.
	proxy := func() (int, *atomic.Int32) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		asked := &atomic.Int32{}
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				asked.Add(1)
				_ = conn.Close()
			}
		}()
		return listener.Addr().(*net.TCPAddr).Port, asked
	}
	oldPort, oldAsked := proxy()
	newPort, newAsked := proxy()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()

	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	for _, row := range []any{
		&model.Outbound{Id: 7, Type: "http", Tag: "via", Options: json.RawMessage(fmt.Sprintf(`{"server":"127.0.0.1","server_port":%d}`, oldPort))},
		&model.DnsServer{Type: "tcp", Tag: "remote", Options: json.RawMessage(`{"server":"192.0.2.1","detour":"via"}`)},
		&model.Inbound{Type: "mixed", Tag: "in", Enable: true, Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port))},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StartCore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopCore() })
	box := corePtr.GetInstance()
	// Resolves a domain nobody asked for yet.
	names := 0
	ask := func() {
		names++
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "CONNECT n%d.example:80 HTTP/1.1\r\nHost: n%d.example:80\r\n\r\n", names, names)
		_, _ = conn.Read(make([]byte, 1))
	}
	waitFor(t, "a question through the outbound", func() bool { ask(); return oldAsked.Load() > 0 })

	edit := func(options string) error {
		return routingSave(s, "outbounds", "edit", `{"id":7,"tag":"via",`+options+`}`)
	}
	if err := edit(`"type":"direct"`); err == nil || !strings.Contains(err.Error(), "empty direct outbound") {
		t.Fatalf("an edit the DNS server cannot start with: %v", err)
	}
	if err := edit(fmt.Sprintf(`"type":"http","server":"127.0.0.1","server_port":%d`, newPort)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a question through the edited outbound", func() bool { ask(); return newAsked.Load() > 0 })
	if corePtr.GetInstance() != box {
		t.Error("the core was started again for it")
	}
}

// What an edit of an outbound or endpoint takes to reach all that uses it.
func TestUseOfAnEditedTag(t *testing.T) {
	db := routingTestDB(t)
	setFullConfig(t, `{"ntp":{"enabled":true,"server":"t.invalid","detour":"clock"},
		"http_clients":[{"tag":"dl","detour":"px"},{"tag":"crt","detour":"acme"}],
		"certificate_providers":[{"type":"acme","tag":"c","domain":["h.invalid"],"http_client":"crt"},{"type":"tailscale","tag":"t","endpoint":"tsc"}],
		"route":{"final":"last","rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://h.invalid/x","download_detour":"old"}],
			"rules":[{"preferred_by":"one","action":"reject"},{"domain":["a"],"outbound":"rule"}]},
		"dns":{"servers":[{"type":"tailscale","tag":"ts","endpoint":"ep"},{"type":"udp","tag":"u","server":"192.0.2.1","detour":"dns"}]}}`)
	for tag, want := range map[string][3]bool{
		// routing, box, held
		"clock": {false, true, true},
		"px":    {true, false, false},
		"acme":  {true, true, true},
		"tsc":   {false, true, true},
		"last":  {false, false, true},
		"old":   {true, false, false},
		"one":   {true, false, true},
		"rule":  {false, false, false},
		"ep":    {false, false, true},
		"dns":   {true, false, false},
	} {
		use, err := routeReferences(db, tag)
		if err != nil {
			t.Fatal(err)
		}
		if got := [3]bool{use.routing, use.box, use.held}; got != want || len(use.refs) == 0 {
			t.Errorf("%s: got %v %v, want %v", tag, got, use.refs, want)
		}
	}
}
