package sub

import (
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gopkg.in/yaml.v3"
)

// "Enable UDP by default" skipped anytls, which Mihomo also keeps TCP-only
// unless the proxy opts in; and an anytls proxy without insecure set got
// skip-cert-verify: null (#1291).
func TestClashDefaultUdpCoversAnytls(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "subClashUdp", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}

	outbounds := []map[string]interface{}{
		{"type": "vless", "tag": "v", "server": "a.com", "server_port": 443, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
		{"type": "anytls", "tag": "at", "server": "a.com", "server_port": 443, "password": "p",
			"tls": map[string]interface{}{"enabled": true, "server_name": "a.com"}},
	}
	out, err := (&ClashService{}).ConvertToClashMeta(&outbounds, basicClashConfig)
	if err != nil {
		t.Fatal(err)
	}

	var config struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(out), &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Proxies) != 2 {
		t.Fatalf("expected 2 proxies, got %d", len(config.Proxies))
	}
	for _, proxy := range config.Proxies {
		if proxy["udp"] != true {
			t.Errorf("%v: udp = %v, want true", proxy["name"], proxy["udp"])
		}
	}
	anytls := config.Proxies[1]
	if v, present := anytls["skip-cert-verify"]; present {
		t.Errorf("anytls: skip-cert-verify must be left out when insecure is unset, got %v", v)
	}
	if anytls["sni"] != "a.com" {
		t.Errorf("anytls: sni = %v, want a.com", anytls["sni"])
	}
}

// With "Support 'all'" on, each name in a proxy group made the expansion rebuild
// the list collected so far, so a Clash fetch with tens of thousands of nodes
// burned minutes of CPU. One pass must do, with order and de-duplication kept.
func TestExpandAllProxyTagIsLinear(t *testing.T) {
	got := expandAllProxyTag([]string{"Auto", "b", "", "ALL", "x", "all", "Auto"}, []string{"a", "b", "c"})
	if want := []string{"Auto", "b", "a", "c", "x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expandAllProxyTag = %v, want %v", got, want)
	}

	// The shape of a default group: each node listed by name, "all" nowhere.
	tags := make([]string, 2000)
	for i := range tags {
		tags[i] = "node-" + strconv.Itoa(i)
	}
	proxies := append([]string{"Auto"}, tags...)
	if got := expandAllProxyTag(proxies, tags); !reflect.DeepEqual(got, proxies) {
		t.Fatalf("got %d names back, want the %d passed in", len(got), len(proxies))
	}
	// Rebuilding per name allocates several times per name; a single pass
	// needs only a few allocations altogether. Time is not measured.
	allocs := testing.AllocsPerRun(5, func() { expandAllProxyTag(proxies, tags) })
	if allocs > float64(len(tags))/10 {
		t.Fatalf("expanding %d names took %.0f allocations", len(tags), allocs)
	}
}
