package sub

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/util"

	"gopkg.in/yaml.v3"
)

// Mihomo reads the gecko packet sizes from their own keys, not from the obfs
// type. #1328
func TestClashHysteria2GeckoPacketSizes(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	var outbound map[string]interface{}
	err := json.Unmarshal([]byte(`{"type": "hysteria2", "tag": "hy2", "server": "192.0.2.1", "server_port": 443, "password": "p",
		"obfs": {"type": "gecko", "password": "secret", "min_packet_size": 600, "max_packet_size": 1100},
		"tls": {"enabled": true, "server_name": "hy2.example"}}`), &outbound)
	if err != nil {
		t.Fatal(err)
	}
	outbounds := []map[string]interface{}{outbound}
	result, err := (&ClashService{}).ConvertToClashMeta(&outbounds, "mode: rule\n")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(result), &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Proxies) != 1 {
		t.Fatalf("got %d proxies, want one", len(config.Proxies))
	}
	p := config.Proxies[0]
	if p["obfs"] != "gecko" || p["obfs-password"] != "secret" {
		t.Errorf("obfs = %v / %v", p["obfs"], p["obfs-password"])
	}
	if p["obfs-min-packet-size"] != 600 || p["obfs-max-packet-size"] != 1100 {
		t.Errorf("packet sizes = %v / %v, want 600 / 1100", p["obfs-min-packet-size"], p["obfs-max-packet-size"])
	}
}

func TestClashHysteria2ExternalGeckoOptions(t *testing.T) {
	openClashTestSettings(t)
	const address = "test@192.0.2.1:443?sni=node.example&obfs=gecko&obfs-password=fixture"
	const options = "&obfs-min-packet-size=512&obfs-max-packet-size=1200&bbr-profile=aggressive"
	direct := "hy2://" + address + options + "#direct"
	fetched := "hysteria2://" + address + options + "#fetched"
	defaults := "hy2://" + address + "#defaults"
	body := base64.StdEncoding.EncodeToString([]byte(strings.Join([]string{fetched, defaults}, "\r\n")))
	provider := externalSubTestServer(t, body)
	links := externalSubTestLinks(t, []Link{
		{Type: "external", Uri: direct},
		{Type: "sub", Uri: provider.URL},
	})
	service := &ClashService{}
	outbounds, _ := service.GetExternalOutboundsForClash(&links)
	proxies := externalSubTestProxies(t, service, outbounds)
	if len(proxies) != 3 {
		t.Fatalf("got %d proxies, want three", len(proxies))
	}
	for i, name := range []string{"direct", "fetched"} {
		p := proxies[i]
		if p["name"] != name || p["obfs"] != "gecko" || p["obfs-password"] != "fixture" ||
			p["obfs-min-packet-size"] != 512 || p["obfs-max-packet-size"] != 1200 || p["bbr-profile"] != "aggressive" {
			t.Errorf("%s: Gecko settings = %v", name, p)
		}
	}
	for _, key := range []string{"obfs-min-packet-size", "obfs-max-packet-size", "bbr-profile"} {
		if _, found := proxies[2][key]; found {
			t.Errorf("link without %s should use the client's default", key)
		}
	}
	regular, _, err := util.GetOutbound(direct, 0)
	if err != nil {
		t.Fatal(err)
	}
	if (*regular)["bbr_profile"] != "aggressive" {
		t.Fatal("BBR profile missing from the regular outbound")
	}
	obfs := (*regular)["obfs"].(map[string]interface{})
	if obfs["min_packet_size"] != 512 || obfs["max_packet_size"] != 1200 {
		t.Fatal("Gecko packet sizes missing from the regular outbound")
	}
}

func TestClashHysteria2RejectsInvalidGeckoOptions(t *testing.T) {
	const uri = "hy2://test@192.0.2.1:443?obfs=gecko&obfs-password=fixture&"
	for _, query := range []string{
		"obfs-min-packet-size=0",
		"obfs-min-packet-size=no&obfs-max-packet-size=1200",
		"obfs-min-packet-size=1200&obfs-max-packet-size=512",
		"obfs-min-packet-size=512&obfs-max-packet-size=2049",
		"bbr-profile=unknown",
	} {
		if _, _, err := util.GetOutboundForClash(uri+query, 0); err == nil {
			t.Errorf("accepted invalid Gecko options: %s", query)
		}
	}
}
