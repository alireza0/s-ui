package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gopkg.in/yaml.v3"
)

// Node names in an external subscription are whatever its provider writes.
// A node that reused a name already present in the profile was passed through
// unchanged, and since sing-box and Clash reject duplicate names the client
// could no longer load the profile at all, the panel's own nodes included.
func TestExternalTagsYieldToProfileNames(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	names := []string{
		"direct", "proxy", "auto", // outbounds every JSON profile starts with
		"vless-in", "mixed-in-socks", // nodes the client has on the panel
		"a", "a", "a-1", // clash among the external nodes
		"Proxy", "Auto", "DIRECT", // Clash default groups and a built-in policy
		"home", "Streaming", // proxy and group defined by the Clash template
		"partner",
	}
	var feed []string
	for _, name := range names {
		feed = append(feed, "socks://203.0.113.7:1080#"+name)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Join(feed, "\n")))
	}))
	t.Cleanup(provider.Close)

	inbounds := []model.Inbound{
		{Type: "vless", Tag: "vless-in", Enable: true, Addrs: json.RawMessage(`[]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"vless-in","server":"192.0.2.1","server_port":443}`)},
		{Type: "mixed", Tag: "mixed-in", Enable: true, Addrs: json.RawMessage(`[]`),
			OutJson: json.RawMessage(`{"type":"mixed","tag":"mixed-in","server":"192.0.2.1","server_port":1080}`)},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	links, err := json.Marshal([]Link{{Type: "sub", Uri: provider.URL}})
	if err != nil {
		t.Fatal(err)
	}
	client := model.Client{
		Name:     "alice",
		Enable:   true,
		Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-4111-8111-111111111111"},"mixed":{"username":"alice","password":"secret"}}`),
		Inbounds: json.RawMessage(`[1,2]`),
		Links:    links,
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	template := `proxies:
  - {name: home, type: socks5, server: 192.0.2.2, port: 1080}
proxy-groups:
  - {name: Streaming, type: select, proxies: [home]}
rules:
  - MATCH,Proxy
`
	if err := db.Create(&model.Setting{Key: "subClashExt", Value: template}).Error; err != nil {
		t.Fatal(err)
	}

	result, _, err := (&JsonService{}).GetJson("alice", "json")
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		Outbounds []struct {
			Tag       string
			Outbounds []string
		}
	}
	if err := json.Unmarshal([]byte(*result), &profile); err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, outbound := range profile.Outbounds {
		tags = append(tags, outbound.Tag)
	}
	want := []string{
		"proxy", "auto", "direct",
		"vless-in", "mixed-in-socks", "mixed-in-http",
		"direct-2", "proxy-2", "auto-2",
		"vless-in-2", "mixed-in-socks-2",
		"a", "a-1", "a-1-2",
		"Proxy", "Auto", "DIRECT",
		"home", "Streaming",
		"partner",
	}
	if !reflect.DeepEqual(tags, want) {
		t.Errorf("json tags = %q, want %q", tags, want)
	}
	// A renamed node must be listed under its new name by the groups too.
	if got := profile.Outbounds[1].Outbounds; !reflect.DeepEqual(got, want[3:]) {
		t.Errorf("json urltest members = %q, want %q", got, want[3:])
	}

	result, _, err = (&ClashService{}).GetClash("alice")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Proxies []struct{ Name string }
		Groups  []struct {
			Name    string
			Proxies []string
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal([]byte(*result), &config); err != nil {
		t.Fatal(err)
	}
	tags = nil
	for _, proxy := range config.Proxies {
		tags = append(tags, proxy.Name)
	}
	want = []string{
		"home",
		"vless-in", "mixed-in-socks", "mixed-in-http",
		"direct", "proxy", "auto",
		"vless-in-2", "mixed-in-socks-2",
		"a", "a-1", "a-1-2",
		"Proxy-2", "Auto-2", "DIRECT-2",
		"home-2", "Streaming-2",
		"partner",
	}
	if !reflect.DeepEqual(tags, want) {
		t.Errorf("clash proxies = %q, want %q", tags, want)
	}
	for _, group := range config.Groups {
		if group.Name == "Auto" && !reflect.DeepEqual(group.Proxies, want[1:]) {
			t.Errorf("clash Auto members = %q, want %q", group.Proxies, want[1:])
		}
	}
}
