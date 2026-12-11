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
		"obfs-min-packet-size=-1",
		"obfs-min-packet-size=no&obfs-max-packet-size=1200",
		"obfs-min-packet-size=1200&obfs-max-packet-size=512",
		"obfs-min-packet-size=512&obfs-max-packet-size=2049",
	} {
		if _, _, err := util.GetOutboundForClash(uri+query, 0); err == nil {
			t.Errorf("accepted invalid Gecko options: %s", query)
		}
	}
}

func TestClashHysteria2ProviderDefaults(t *testing.T) {
	openClashTestSettings(t)
	tests := []struct {
		name, query, profile string
		minimum, maximum     int
	}{
		{"unknown-profile", "obfs=gecko&bbr-profile=bbr2", "", 0, 0},
		{"profile-case", "obfs=gecko&bbr-profile=Aggressive", "", 0, 0},
		{"zero-sizes", "obfs=gecko&obfs-min-packet-size=0&obfs-max-packet-size=0", "", 0, 0},
		{"empty-sizes", "obfs=gecko&obfs-min-packet-size=&obfs-max-packet-size=&bbr-profile=standard", "standard", 0, 0},
		{"default-minimum", "obfs=gecko&obfs-min-packet-size=0&obfs-max-packet-size=1100", "", 0, 1100},
		{"default-maximum", "obfs=gecko&obfs-min-packet-size=620&obfs-max-packet-size=0", "", 620, 0},
		{"plain-bbr", "bbr-profile=aggressive", "aggressive", 0, 0},
		{"salamander-bbr", "obfs=salamander&bbr-profile=conservative", "conservative", 0, 0},
	}
	var uris []string
	var direct []Link
	for _, test := range tests {
		uri := "hy2://test@192.0.2.1:443?" + test.query + "&obfs-password=fixture#" + test.name
		uris = append(uris, uri)
		direct = append(direct, Link{Type: "external", Uri: uri})
	}
	plain := strings.Join(uris, "\r\n")
	for _, format := range []string{"direct", "plaintext", "base64"} {
		t.Run(format, func(t *testing.T) {
			links := direct
			if format != "direct" {
				body := plain
				if format == "base64" {
					body = base64.StdEncoding.EncodeToString([]byte(body))
				}
				provider := externalSubTestServer(t, body)
				links = []Link{{Type: "sub", Uri: provider.URL}}
			}
			raw := externalSubTestLinks(t, links)
			service := &ClashService{}
			ordinary, _ := service.GetExternalOutbounds(&raw)
			outbounds, _ := service.GetExternalOutboundsForClash(&raw)
			proxies := externalSubTestProxies(t, service, outbounds)
			if len(ordinary) != len(tests) || len(proxies) != len(tests) {
				t.Fatalf("provider nodes dropped: %d regular, %d Clash, want %d", len(ordinary), len(proxies), len(tests))
			}
			for i, test := range tests {
				proxy := proxies[i]
				if proxy["name"] != test.name {
					t.Errorf("name = %v, want %s", proxy["name"], test.name)
				}
				want := map[string]interface{}{}
				if test.profile != "" {
					want["bbr-profile"] = test.profile
				}
				if test.minimum != 0 {
					want["obfs-min-packet-size"] = test.minimum
				}
				if test.maximum != 0 {
					want["obfs-max-packet-size"] = test.maximum
				}
				for _, key := range []string{"bbr-profile", "obfs-min-packet-size", "obfs-max-packet-size"} {
					if proxy[key] != want[key] {
						t.Errorf("%s %s = %v, want %v", test.name, key, proxy[key], want[key])
					}
				}
			}
		})
	}
}
