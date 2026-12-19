package sub

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gopkg.in/yaml.v3"
)

func initSettings(t *testing.T, settings ...model.Setting) {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	if len(settings) > 0 {
		if err := database.GetDB().Create(&settings).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// One Clash template serves every client, and a client with access to fewer
// inbounds lacks some of the proxies it names. Mihomo refused the whole
// profile over the first unknown name ("proxy not found").
func TestClashDropsNamesTheClientLacks(t *testing.T) {
	template := `mode: rule
proxies:
  - {name: own, type: socks5, server: 192.0.2.9, port: 1080}
proxy-groups:
  - name: Res
    type: select
    proxies: [res-in]
  - name: Main
    type: select
    proxies: [res-in, base-in, Res, own, DIRECT, all]
  - name: Provided
    type: select
    use: [prov]
    proxies: [res-in]
rules:
  - DOMAIN-SUFFIX,bank.com,res-in
  - DOMAIN-SUFFIX,a.com,Res
  - IP-CIDR,10.0.0.0/8,res-in,no-resolve
  - AND,((DOMAIN,b.com),(NETWORK,UDP)),Main
  - GEOIP,Private,direct
  - MATCH,Nowhere
sub-rules:
  sr:
    - DOMAIN,c.com,res-in
    - MATCH,Main
`
	initSettings(t, model.Setting{Key: "subClashNoDefGrp", Value: "true"})
	outbounds := []map[string]interface{}{
		{"type": "vless", "tag": "base-in", "server": "192.0.2.1", "server_port": 443, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
	}
	out, err := (&ClashService{}).ConvertToClashMeta(&outbounds, template)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Groups   []map[string]interface{} `yaml:"proxy-groups"`
		Rules    []string                 `yaml:"rules"`
		SubRules map[string][]string      `yaml:"sub-rules"`
	}
	if err := yaml.Unmarshal([]byte(out), &config); err != nil {
		t.Fatal(err)
	}

	groups := map[string]interface{}{}
	for _, g := range config.Groups {
		groups[g["name"].(string)] = g["proxies"]
	}
	// Res names only a proxy the client lacks: it falls back to the client's own.
	if got := proxyNames(groups["Res"]); !reflect.DeepEqual(got, []string{"base-in"}) {
		t.Errorf("Res = %v, want [base-in]", got)
	}
	// A literal "all" stays when the panel is not expanding it.
	if got := proxyNames(groups["Main"]); !reflect.DeepEqual(got, []string{"base-in", "Res", "own", "DIRECT", "all"}) {
		t.Errorf("Main = %v", got)
	}
	// A group with a provider may have no proxies list at all.
	if got, present := groups["Provided"]; present && got != nil {
		t.Errorf("Provided kept proxies %v", got)
	}

	wantRules := []string{
		"DOMAIN-SUFFIX,a.com,Res",
		"AND,((DOMAIN,b.com),(NETWORK,UDP)),Main",
		"GEOIP,Private,direct",
		"MATCH,Nowhere",
	}
	if !reflect.DeepEqual(config.Rules, wantRules) {
		t.Errorf("rules = %v, want %v", config.Rules, wantRules)
	}
	if got := config.SubRules["sr"]; !reflect.DeepEqual(got, []string{"MATCH,Main"}) {
		t.Errorf("sub-rules = %v", got)
	}
}

// A client with no proxies left the default Auto group empty, which Mihomo
// rejects as well.
func TestClashEmptyDefaultGroupFallsBackToDirect(t *testing.T) {
	initSettings(t)
	out, err := (&ClashService{}).ConvertToClashMeta(&[]map[string]interface{}{}, basicClashConfig)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Groups []map[string]interface{} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal([]byte(out), &config); err != nil {
		t.Fatal(err)
	}
	for _, g := range config.Groups {
		if len(proxyNames(g["proxies"])) == 0 {
			t.Errorf("group %v has no proxies", g["name"])
		}
	}
}

func TestClashRuleTarget(t *testing.T) {
	for rule, want := range map[string]string{
		"DOMAIN,a.com,Proxy":                       "Proxy",
		"IP-CIDR,1.1.1.0/24,Proxy,no-resolve":      "Proxy",
		"SRC-IP-CIDR,1.1.1.0/24,Proxy,src":         "Proxy",
		"OR,((DOMAIN,a.com),(DOMAIN,b.com)),Proxy": "Proxy",
		"MATCH,Proxy":                              "",
		"SUB-RULE,(NETWORK,tcp),sr":                "",
		"GEOIP,Private":                            "",
	} {
		if got := clashRuleTarget(rule); got != want {
			t.Errorf("clashRuleTarget(%q) = %q, want %q", rule, got, want)
		}
	}
}

// sing-box refuses a config whose route names an outbound it does not have.
func TestJsonDropsOutboundsTheClientLacks(t *testing.T) {
	initSettings(t, model.Setting{Key: "subJsonExt", Value: `{
		"rules": [
			{"action": "sniff"},
			{"domain_suffix": ["bank.com"], "outbound": "res-in"},
			{"type": "logical", "mode": "and", "rules": [{"network": "udp"}], "outbound": "res-in"},
			{"domain_suffix": ["a.com"], "outbound": "base-in"},
			{"protocol": "dns", "action": "hijack-dns"}
		],
		"final": "res-in"
	}`})
	jsonConfig := map[string]interface{}{}
	tags := map[string]bool{"proxy": true, "auto": true, "direct": true, "base-in": true}
	if err := (&JsonService{}).addOthers(&jsonConfig, tags); err != nil {
		t.Fatal(err)
	}
	route := jsonConfig["route"].(map[string]interface{})
	got, _ := json.Marshal(route["rules"])
	want := `[{"action":"sniff"},{"domain_suffix":["a.com"],"outbound":"base-in"},{"action":"hijack-dns","protocol":"dns"}]`
	if string(got) != want {
		t.Errorf("rules = %s, want %s", got, want)
	}
	if route["final"] != "proxy" {
		t.Errorf("final = %v, want proxy", route["final"])
	}
}
