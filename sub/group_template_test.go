package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gopkg.in/yaml.v3"
)

func TestPerGroupSubscriptionTemplates(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// External subscription carrying a node named "VipOnlyGroup" to verify
	// clashTakenNames uses the resolved per-group template rather than the
	// global template alone.
	extServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("socks://203.0.113.9:1080#VipOnlyGroup\n"))
	}))
	t.Cleanup(extServer.Close)

	inbounds := []model.Inbound{
		{
			Type: "vless", Tag: "base-in", Enable: true, Addrs: json.RawMessage(`[]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"base-in","server":"192.0.2.1","server_port":443}`),
		},
		{
			Type: "vless", Tag: "res-in", Enable: true, Addrs: json.RawMessage(`[]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"res-in","server":"192.0.2.2","server_port":443}`),
		},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}

	globalClash := `mode: rule
proxy-groups:
  - name: StandardGroup
    type: select
    proxies:
      - base-in
rules:
  - MATCH,StandardGroup
`
	vipClash := `mode: rule
proxy-groups:
  - name: VipOnlyGroup
    type: select
    proxies:
      - res-in
      - base-in
rules:
  - MATCH,VipOnlyGroup
`
	clashGroups, _ := json.Marshal(map[string]string{
		"vip":  vipClash,
		"家宽组": vipClash,
	})

	globalJson := `{"final":"proxy","rules":[{"domain_suffix":["example.org"],"outbound":"proxy"}]}`
	vipJson := `{"final":"direct","rules":[{"domain_suffix":["vip.example"],"outbound":"proxy"}]}`
	jsonGroups, _ := json.Marshal(map[string]string{"vip": vipJson})

	settings := []model.Setting{
		{Key: "subClashExt", Value: globalClash},
		{Key: "subClashExtGroups", Value: string(clashGroups)},
		{Key: "subClashNoDefGrp", Value: "true"},
		{Key: "subJsonExt", Value: globalJson},
		{Key: "subJsonExtGroups", Value: string(jsonGroups)},
	}
	if err := db.Create(&settings).Error; err != nil {
		t.Fatal(err)
	}

	linksJSON, _ := json.Marshal([]map[string]string{{"type": "sub", "uri": extServer.URL}})
	clients := []model.Client{
		{
			Name:     "alice",
			Group:    "vip",
			Enable:   true,
			Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-1111-1111-111111111111"}}`),
			Inbounds: json.RawMessage(`[1,2]`),
			Links:    linksJSON,
		},
		{
			Name:     "bob",
			Group:    "regular",
			Enable:   true,
			Config:   json.RawMessage(`{"vless":{"uuid":"22222222-2222-2222-2222-222222222222"}}`),
			Inbounds: json.RawMessage(`[1]`),
		},
		{
			Name:     "carol",
			Group:    "",
			Enable:   true,
			Config:   json.RawMessage(`{"vless":{"uuid":"33333333-3333-3333-3333-333333333333"}}`),
			Inbounds: json.RawMessage(`[1]`),
		},
		{
			Name:     "dave",
			Group:    " 家宽组 ",
			Enable:   true,
			Config:   json.RawMessage(`{"vless":{"uuid":"44444444-4444-4444-4444-444444444444"}}`),
			Inbounds: json.RawMessage(`[1,2]`),
		},
	}
	if err := db.Create(&clients).Error; err != nil {
		t.Fatal(err)
	}

	clashSvc := ClashService{}

	// 1. VIP client gets vipClash, and external node colliding with VipOnlyGroup is renamed.
	aliceYAML, _, err := clashSvc.GetClash("alice")
	if err != nil {
		t.Fatalf("GetClash(alice): %v", err)
	}
	var aliceDoc map[string]interface{}
	if err := yaml.Unmarshal([]byte(*aliceYAML), &aliceDoc); err != nil {
		t.Fatalf("unmarshal alice Clash YAML: %v", err)
	}
	aliceGroups := proxyGroupList(aliceDoc["proxy-groups"])
	if len(aliceGroups) != 1 || aliceGroups[0]["name"] != "VipOnlyGroup" {
		t.Fatalf("alice got groups %v, want only VipOnlyGroup", aliceGroups)
	}
	var aliceProxyNames []string
	for _, p := range proxyGroupList(aliceDoc["proxies"]) {
		if n, ok := p["name"].(string); ok {
			aliceProxyNames = append(aliceProxyNames, n)
		}
	}
	foundRenamed := false
	for _, n := range aliceProxyNames {
		if n == "VipOnlyGroup" {
			t.Fatalf("external node collided with per-group Clash template group name 'VipOnlyGroup': %v", aliceProxyNames)
		}
		if n == "VipOnlyGroup-2" {
			foundRenamed = true
		}
	}
	if !foundRenamed {
		t.Fatalf("expected colliding external node to be renamed to VipOnlyGroup-2, got %v", aliceProxyNames)
	}

	// 2. Unmapped group ("regular") and empty group ("") fall back to global subClashExt.
	for _, name := range []string{"bob", "carol"} {
		out, _, err := clashSvc.GetClash(name)
		if err != nil {
			t.Fatalf("GetClash(%s): %v", name, err)
		}
		var doc map[string]interface{}
		if err := yaml.Unmarshal([]byte(*out), &doc); err != nil {
			t.Fatalf("unmarshal %s Clash YAML: %v", name, err)
		}
		groups := proxyGroupList(doc["proxy-groups"])
		if len(groups) != 1 || groups[0]["name"] != "StandardGroup" {
			t.Fatalf("%s got groups %v, want fallback StandardGroup", name, groups)
		}
	}

	// 2b. Unicode group name with surrounding whitespace resolves to its override.
	daveYAML, _, err := clashSvc.GetClash("dave")
	if err != nil {
		t.Fatalf("GetClash(dave): %v", err)
	}
	var daveDoc map[string]interface{}
	if err := yaml.Unmarshal([]byte(*daveYAML), &daveDoc); err != nil {
		t.Fatalf("unmarshal dave Clash YAML: %v", err)
	}
	if groups := proxyGroupList(daveDoc["proxy-groups"]); len(groups) != 1 || groups[0]["name"] != "VipOnlyGroup" {
		t.Fatalf("dave got groups %v, want VipOnlyGroup", groups)
	}

	// 3. Sing-Box JSON subscription respects subJsonExtGroups and falls back to subJsonExt.
	jsonSvc := JsonService{}
	aliceJSON, _, err := jsonSvc.GetJson("alice", "")
	if err != nil {
		t.Fatalf("GetJson(alice): %v", err)
	}
	var aliceCfg map[string]interface{}
	if err := json.Unmarshal([]byte(*aliceJSON), &aliceCfg); err != nil {
		t.Fatal(err)
	}
	if route, _ := aliceCfg["route"].(map[string]interface{}); route["final"] != "direct" {
		t.Fatalf("alice JSON route.final = %v, want direct (from vip group template)", route["final"])
	}

	bobJSON, _, err := jsonSvc.GetJson("bob", "")
	if err != nil {
		t.Fatalf("GetJson(bob): %v", err)
	}
	var bobCfg map[string]interface{}
	if err := json.Unmarshal([]byte(*bobJSON), &bobCfg); err != nil {
		t.Fatal(err)
	}
	if route, _ := bobCfg["route"].(map[string]interface{}); route["final"] != "proxy" {
		t.Fatalf("bob JSON route.final = %v, want proxy (from global template)", route["final"])
	}
}
