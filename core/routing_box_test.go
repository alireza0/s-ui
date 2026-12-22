package core

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
)

// cachedRuleSetConfig is a core with one remote rule-set and a rule per port.
func cachedRuleSetConfig(ruleSetURL string, experimental string, port int) []byte {
	return []byte(fmt.Sprintf(`{"log": {"level": "error"}, "experimental": %s,
		"http_clients": [{"tag": "c"}],
		"outbounds": [{"type": "direct", "tag": "direct"}],
		"route": {"default_http_client": "c",
			"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": %q}],
			"rules": [{"rule_set": "x", "action": "reject"}, {"port": [%d], "action": "reject"}]}}`,
		experimental, ruleSetURL, port))
}

func ruleSetHost(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"version":3,"rules":[{"domain":["z.example"]}]}`))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

// The first generation is built while NewBox is not done: it was given a copy
// of the registry without the cache file, and a core whose rule-set host was
// down did not start although it had the rule-set on disk.
func TestStartUsesTheCachedRuleSet(t *testing.T) {
	server, _ := ruleSetHost(t)
	cache := fmt.Sprintf(`{"cache_file": {"enabled": true, "path": %q}}`, filepath.Join(t.TempDir(), "cache.db"))
	config := cachedRuleSetConfig(server.URL, cache, 1)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start(config); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	server.Close()
	if err := c.Start(config); err != nil {
		t.Fatalf("the cached rule-set was not used: %v", err)
	}
}

// Neither did it have the clash mode manager, so that no clash_mode rule
// matched until the first reload.
func TestClashModeRuleMatchesFromTheStart(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port, api := freePort(t), freePort(t)
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(target.Close)
	config := func(rules string) []byte {
		return []byte(fmt.Sprintf(`{"log": {"level": "error"},
			"experimental": {"clash_api": {"external_controller": "127.0.0.1:%d", "default_mode": "Global"}},
			"inbounds": [{"type": "mixed", "tag": "in", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [{"type": "direct", "tag": "direct"}], "route": {"rules": %s}}`, api, port, rules))
	}
	if err := c.Start(config(`[{"clash_mode": "Global", "action": "reject"}]`)); err != nil {
		t.Fatal(err)
	}
	proxy, _ := url.Parse(fmt.Sprint("http://127.0.0.1:", port))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 5 * time.Second}
	if resp, err := client.Get(target.URL); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Error("a clash_mode rule did not match in its own mode")
		}
	}

	// The same modes can be reloaded, a new one needs the manager made anew.
	if err := c.ReloadRouting(config(`[{"clash_mode": "Global", "port": [1], "action": "reject"}]`)); err != nil {
		t.Errorf("a reload with the same clash modes: %v", err)
	}
	if err := c.ReloadRouting(config(`[{"clash_mode": "Night", "action": "reject"}]`)); !errors.Is(err, ErrRestartNeeded) {
		t.Errorf("a clash mode the API does not list was taken in place: %v", err)
	}
}

// With no cache file, a reload does not download the rule-sets again, and does
// not depend on their hosts.
func TestReloadKeepsDownloadedRuleSets(t *testing.T) {
	server, hits := ruleSetHost(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start(cachedRuleSetConfig(server.URL, `{}`, 1)); err != nil {
		t.Fatal(err)
	}
	if err := c.ReloadRouting(cachedRuleSetConfig(server.URL, `{}`, 2)); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Errorf("the rule-set was downloaded %d times", hits.Load())
	}
	// Another address under the same tag is another rule-set.
	if err := c.ReloadRouting(cachedRuleSetConfig(server.URL+"/other", `{}`, 2)); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Errorf("the rule-set was downloaded %d times after its address changed", hits.Load())
	}
	server.Close()
	if err := c.ReloadRouting(cachedRuleSetConfig(server.URL+"/other", `{}`, 3)); err != nil {
		t.Errorf("a reload with the rule-set host down: %v", err)
	}
	if ruleSet, _ := c.GetInstance().Router().RuleSet("x"); ruleSet == nil {
		t.Error("the rule-set is gone")
	}
}

// Closing the box ends a generation that is still waiting for a download.
func TestStopEndsAPreparation(t *testing.T) {
	requested, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requested <- struct{}{}
		<-release
	}))
	t.Cleanup(func() { close(release); server.Close() })
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(`{"log": {"level": "error"}, "http_clients": [{"tag": "c"}], "route": {"default_http_client": "c"}}`)); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- c.ReloadRouting(cachedRuleSetConfig(server.URL, `{}`, 1)) }()
	<-requested
	began := time.Now()
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Error("a routing was applied to a stopped core")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the preparation goes on after the stop")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the stop took %v", took)
	}
}

// CheckConfig finds what only the building of the objects shows, listens on
// nothing and leaves the running core alone.
func TestCheckConfig(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	config := func(resolver string) []byte {
		return []byte(fmt.Sprintf(`{"log": {"level": "error"}, "dns": {"servers": [{"type": "local", "tag": "a"}]},
			"inbounds": [{"type": "shadowtls", "tag": "st", "listen": "127.0.0.1", "listen_port": %d, "version": 1,
				"handshake": {"server": "example.com", "server_port": 443, "domain_resolver": %q}}]}`, port, resolver))
	}
	if err := c.Start(config("a")); err != nil {
		t.Fatal(err)
	}
	box := c.GetInstance()
	// the port is taken by the running core
	if err := c.CheckConfig(config("a")); err != nil {
		t.Errorf("a config the core runs with: %v", err)
	}
	if err := c.CheckConfig(config("gone")); err == nil || !strings.Contains(err.Error(), "domain resolver not found: gone") {
		t.Errorf("a missing domain resolver: %v", err)
	}
	for _, rules := range []string{
		`"route": {"rules": [{"type": "logical", "mode": "or", "rules": [{"rule_set": "gone"}], "action": "reject"}]}`,
		`"dns": {"rules": [{"rule_set": ["gone"], "action": "reject"}]}`,
	} {
		if err := c.CheckConfig([]byte("{" + rules + "}")); err == nil || !strings.Contains(err.Error(), "rule-set not found: gone") {
			t.Errorf("%s: %v", rules, err)
		}
	}
	if c.GetInstance() != box || !portBound(port) {
		t.Error("the check reached the running core")
	}
}

// Names sing-box looks up when a part starts are looked up by the check, and
// what only looks like such a name is not.
func TestCheckConfigFindsLateReferences(t *testing.T) {
	c := NewCore()
	inbound := `{"type": "mixed", "tag": "in", "listen": "127.0.0.1", "listen_port": 2}`
	for _, tc := range []struct{ config, want string }{
		{`{"route": {"default_http_client": "gone"}}`, "http_client not found: gone"},
		{`{"http_clients": [{"tag": "c"}], "route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "http_client": "gone"}]}}`, "http_client not found: gone"},
		{`{"http_clients": [{"tag": "c"}], "route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "http_client": "c"}]}}`, ""},
		{`{"http_clients": [{"tag": "c", "detour": "gone"}]}`, "outbound detour not found: gone"},
		{`{"dns": {"servers": [{"type": "udp", "tag": "a", "server": "1.1.1.1", "detour": "gone"}]}}`, "outbound detour not found: gone"},
		{`{"route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "download_detour": "gone"}]}}`, "outbound detour not found: gone"},
		{`{"outbounds": [{"type": "http", "tag": "a", "server": "1.1.1.1", "server_port": 1, "detour": "b"}, {"type": "direct", "tag": "b"}]}`, ""},
		{`{"dns": {"servers": [{"type": "hosts", "tag": "h", "predefined": {"detour": "10.0.0.1"}}]}}`, ""},
		{`{"dns": {"servers": [{"type": "tailscale", "tag": "ts", "endpoint": "gone"}]}}`, "endpoint not found: gone"},
		{`{"dns": {"servers": [{"type": "udp", "tag": "a", "server": "1.1.1.1", "detour": "d"}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, "detour to an empty direct outbound"},
		{`{"http_clients": [{"tag": "c", "detour": "d"}], "route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "http_client": "c"}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, "rule-set[0]: detour of the HTTP client to an empty direct outbound"},
		{`{"http_clients": [{"tag": "c", "detour": "d"}], "route": {"default_http_client": "c", "rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x"}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, "rule-set[0]: detour of the HTTP client to an empty direct outbound"},
		{`{"route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "http_client": {"detour": "d"}}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, "rule-set[0]: detour of the HTTP client to an empty direct outbound"},
		// sing-box takes it here, and a client no rule-set uses keeps nothing from starting
		{`{"route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": "https://h.invalid/x", "download_detour": "d"}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, ""},
		{`{"http_clients": [{"tag": "c", "detour": "d"}], "outbounds": [{"type": "direct", "tag": "d"}]}`, ""},
		// this one never looks
		{`{"dns": {"servers": [{"type": "local", "tag": "a", "detour": "d"}]}, "outbounds": [{"type": "direct", "tag": "d"}]}`, ""},
		{`{"endpoints": [{"type": "tailscale", "tag": "ep"}], "dns": {"servers": [{"type": "tailscale", "tag": "a", "endpoint": "ep"}, {"type": "tailscale", "tag": "b", "endpoint": "ep"}, {"type": "local", "tag": "l"}]}, "route": {"default_domain_resolver": "l"}}`, "only one DNS server is allowed"},
		{`{"route": {"rules": [{"preferred_by": "gone", "action": "reject"}]}}`, "outbound not found: gone"},
		{`{"route": {"rules": [{"preferred_by": "direct", "action": "reject"}]}}`, "outbound type does not support preferred routes: direct"},
		{`{"dns": {"rules": [{"preferred_by": "gone", "action": "reject"}]}}`, "DNS server not found: gone"},
		{`{"dns": {"servers": [{"type": "udp", "tag": "u", "server": "1.1.1.1"}], "rules": [{"preferred_by": "u", "action": "reject"}]}}`, "DNS server type does not support preferred_by: udp"},
		{`{"inbounds": [{"type": "trojan", "tag": "a", "listen": "127.0.0.1", "listen_port": 1, "tls": {"enabled": true, "certificate_provider": "gone"}}]}`, "certificate provider not found: gone"},
		// the detour of what listens is an inbound
		{`{"inbounds": [{"type": "direct", "tag": "a", "listen": "127.0.0.1", "listen_port": 1, "detour": "in"}, ` + inbound + `]}`, ""},
	} {
		err := c.CheckConfig([]byte(tc.config))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: want %q, got %v", tc.config, tc.want, err)
		}
	}
}

// WIFI rules in a rule-set show only once it is loaded.
func TestReloadFindsWIFIRulesInARuleSet(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatal(err)
	}
	config := `{"log": {"level": "error"}, "route": {"rule_set": [{"type": "inline", "tag": "home", "rules": [{"wifi_ssid": ["x"]}]}],
		"rules": [{"rule_set": "home", "action": "reject"}]}}`
	if err := c.ReloadRouting([]byte(config)); !errors.Is(err, ErrRestartNeeded) {
		t.Errorf("got %v", err)
	}
}

// A userspace network stack runs from the moment its endpoint is made. The
// check makes endpoints, and has to end them, whether the rest can be made or
// not.
func TestCheckConfigEndsTheEndpointsItMakes(t *testing.T) {
	const key = "YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="
	config := func(final string) []byte {
		return []byte(fmt.Sprintf(`{"log": {"level": "error"}, "dns": {"servers": [{"type": "local", "tag": "local"}], "final": %q},
			"endpoints": [
				{"type": "wireguard", "tag": "wg", "address": ["172.16.0.2/32"], "private_key": %q,
					"peers": [{"address": "127.0.0.1", "port": 2408, "public_key": %q, "allowed_ips": ["0.0.0.0/0"]}]},
				{"type": "openconnect", "tag": "oc", "server": "https://127.0.0.1:1", "username": "u", "password": "p"}
			]}`, final, key, key))
	}
	c := NewCore()
	run := func() {
		if err := c.CheckConfig(config("local")); err != nil {
			t.Fatal(err)
		}
		if err := c.CheckConfig(config("gone")); err == nil {
			t.Fatal("a missing DNS server was not found")
		}
	}
	settled := func(limit int) int {
		n := runtime.NumGoroutine()
		for i := 0; i < 100 && n > limit; i++ {
			time.Sleep(20 * time.Millisecond)
			n = runtime.NumGoroutine()
		}
		return n
	}
	run()
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 10; i++ {
		run()
	}
	if after := settled(before); after > before {
		t.Errorf("20 checks left %d goroutines", after-before)
	}
}

// The manager of the box keeps every HTTP client it makes until the box closes,
// and with a client that a rule-set describes itself, the whole generation.
func TestReloadLeavesNoHTTPClientInTheBox(t *testing.T) {
	server, _ := ruleSetHost(t)
	config := func(port int) []byte {
		return []byte(fmt.Sprintf(`{"log": {"level": "error"}, "http_clients": [{"tag": "c"}],
			"outbounds": [{"type": "direct", "tag": "main"}, {"type": "direct", "tag": "other", "connect_timeout": "5s"}],
			"route": {"rule_set": [{"type": "remote", "tag": "x", "format": "source", "url": %q, "http_client": {"detour": "other"}}],
				"rules": [{"rule_set": "x", "action": "reject"}, {"port": [%d], "action": "reject"}]}}`, server.URL, port))
	}
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start(config(1)); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < 5; i++ {
		if err := c.ReloadRouting(config(i)); err != nil {
			t.Fatal(err)
		}
	}
	http := c.GetInstance().routing.current().http
	if detours, _ := http.box().(adapter.Referrer).References(); strings.Contains(strings.Join(detours, ","), "other") {
		t.Errorf("the box holds the client of a rule-set: %v", detours)
	}
	if detours, _ := http.References(); !strings.Contains(strings.Join(detours, ","), "other") {
		t.Errorf("the client of the rule-set is not known: %v", detours)
	}
}

func TestRulesDuration(t *testing.T) {
	c := NewCore()
	for config, want := range map[string]time.Duration{
		`{}`: 0,
		`{"route": {"rules": [{"action": "sniff"}, {"port": [1], "action": "reject"}]}}`: 300 * time.Millisecond,
		`{"route": {"rules": [{"action": "sniff", "timeout": "20s"}, {"action": "resolve"},
			{"type": "logical", "mode": "or", "rules": [{"port": [1]}], "action": "sniff", "timeout": "5s"}]}}`: 35 * time.Second,
	} {
		var options option.Options
		if err := options.UnmarshalJSONContext(c.ctx, []byte(config)); err != nil {
			t.Fatal(err)
		}
		if got := rulesDuration(options); got != want {
			t.Errorf("%s: got %v, want %v", config, got, want)
		}
	}
}

// Without a default resolver an outbound is told, when it is made, whether to
// go by the DNS rules, by how many DNS servers there are.
func TestSecondDNSServerAsksForARestart(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	config := func(servers string, resolver string) []byte {
		return []byte(fmt.Sprintf(`{"log": {"level": "error"}, "dns": {"servers": [%s]}, "route": {%s}}`, servers, resolver))
	}
	one, two := `{"type": "local", "tag": "a"}`, `{"type": "local", "tag": "a"}, {"type": "local", "tag": "b"}`
	three := two + `, {"type": "local", "tag": "c"}`
	resolver := `"default_domain_resolver": "a"`
	for _, tc := range []struct {
		from, to, resolver string
		want               error
	}{
		{one, two, "", ErrRestartNeeded},
		{two, one, "", ErrRestartNeeded},
		{two, three, "", nil},
		{one, two, resolver, nil},
	} {
		if err := c.Start(config(tc.from, tc.resolver)); err != nil {
			t.Fatal(err)
		}
		if err := c.ReloadRouting(config(tc.to, tc.resolver)); !errors.Is(err, tc.want) {
			t.Errorf("%s -> %s, %s: got %v", tc.from, tc.to, tc.resolver, err)
		}
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
	}
}

// A routing that is prepared and not used leaves the remembered rule-sets as
// they are.
func TestDiscardedRoutingChangesNoRuleSet(t *testing.T) {
	server, hits := ruleSetHost(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start(cachedRuleSetConfig(server.URL, `{}`, 1)); err != nil {
		t.Fatal(err)
	}
	prepared, err := c.PrepareRouting(cachedRuleSetConfig(server.URL+"/other", `{}`, 1))
	if err != nil {
		t.Fatal(err)
	}
	prepared.Discard()
	server.Close()
	if err := c.ReloadRouting(cachedRuleSetConfig(server.URL, `{}`, 2)); err != nil {
		t.Errorf("after %d downloads: %v", hits.Load(), err)
	}
}

// A fault that is there already does not hide a new one, and is not taken for
// new because it moved in its list or because another was mended.
func TestNewError(t *testing.T) {
	c := NewCore()
	check := func(rules string) error {
		return c.CheckConfig([]byte(`{"route": {"rules": [` + rules + `]}}`))
	}
	const a, b, fine = `{"rule_set": "a", "action": "reject"}`, `{"rule_set": "b", "action": "reject"}`, `{"port": 1, "action": "reject"}`
	unbuildable := `{"port": 1, "outbound": "gone"}`
	for _, tc := range []struct{ before, after, want string }{
		{fine, a, "rule-set not found: a"},
		{a, a, ""},
		{a, fine + "," + a, ""},
		{a, a + "," + b, "rule-set not found: b"},
		{a, a + "," + a, "rule-set not found: a"},
		{a + "," + b, b, ""},
		{a, fine, ""},
		{a, a + "," + unbuildable, "gone"},
		{unbuildable + "," + a, a, ""},
	} {
		err := NewError(check(tc.before), check(tc.after))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s -> %s: want %q, got %v", tc.before, tc.after, tc.want, err)
		}
	}
}
