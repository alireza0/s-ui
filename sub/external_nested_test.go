package sub

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/util"
)

// An external node may hold an object or a list in a field that takes one
// value. None of that may end up in the Clash proxy.
func TestClashDropsNestedValuesOfScalarFields(t *testing.T) {
	openClashTestSettings(t)
	var outbound map[string]interface{}
	err := json.Unmarshal([]byte(`{"type": "trojan", "tag": "node", "server": "192.0.2.1",
		"server_port": {"a": {"a": 1}}, "password": [["x"]],
		"tls": {"enabled": true, "alpn": ["h2", {"a": 1}, "http/1.1"]},
		"transport": {"type": "ws", "headers": {"X-One": {"a": 1}, "X-Two": [["x"]], "X-Three": "kept"}}}`), &outbound)
	if err != nil {
		t.Fatal(err)
	}
	proxies := externalSubTestProxies(t, &ClashService{}, []map[string]interface{}{outbound})
	if len(proxies) != 1 {
		t.Fatalf("expected a single proxy, got %d", len(proxies))
	}
	proxy := proxies[0]
	if proxy["port"] != nil || proxy["password"] != nil {
		t.Errorf("port or password kept a nested value: %v / %v", proxy["port"], proxy["password"])
	}
	if want := []interface{}{"h2", "http/1.1"}; !reflect.DeepEqual(proxy["alpn"], want) {
		t.Errorf("alpn = %#v, want %#v", proxy["alpn"], want)
	}
	wsOpts, _ := proxy["ws-opts"].(map[string]interface{})
	want := map[string]interface{}{"X-One": nil, "X-Two": nil, "X-Three": "kept"}
	if !reflect.DeepEqual(wsOpts["headers"], want) {
		t.Errorf("headers = %#v, want %#v", wsOpts["headers"], want)
	}
}

// The JSON and the Clash subscription are both written indented, so neither may
// be handed an external outbound nested thousands of levels deep, be it a node
// of a fetched subscription or a single link. The deepest valid outbound, XHTTP
// with download settings, has to stay.
func TestExternalOutboundsNestingIsBounded(t *testing.T) {
	const depth = 2000
	nested := strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth)
	provider := externalSubTestServer(t, `{"outbounds": [
		{"type": "trojan", "tag": "deep-port", "server": "192.0.2.1", "password": "x", "server_port": `+nested+`},
		{"type": "trojan", "tag": "deep-unknown", "server": "192.0.2.1", "password": "x", "server_port": 443, "x": `+nested+`},
		{"type": "vless", "tag": "kept", "server": "192.0.2.1", "uuid": "u", "server_port": 443,
			"transport": {"type": "xhttp", "extra": {"downloadSettings": {"xhttpSettings": {"extra": {"xmux": {"maxConcurrency": {"from": 1, "to": 2}}}}}}}}
	]}`)
	raw := externalSubTestLinks(t, []Link{
		{Type: "sub", Uri: provider.URL},
		{Type: "external", Uri: "vmess://" + util.ByteToB64Str([]byte(`{"ps": "deep-link", "add": "192.0.2.1", "net": "tcp", "id": "u", "port": `+nested+`}`))},
		{Type: "external", Uri: "vmess://" + util.ByteToB64Str([]byte(`{"ps": "kept-link", "add": "192.0.2.1", "net": "tcp", "id": "u", "port": 443}`))},
	})
	service := &LinkService{}
	want := []string{"kept", "kept-link"}
	if _, tags := service.GetExternalOutbounds(&raw); !reflect.DeepEqual(tags, want) {
		t.Errorf("JSON subscription has %v, want %v", tags, want)
	}
	if _, tags := service.GetExternalOutboundsForClash(&raw); !reflect.DeepEqual(tags, want) {
		t.Errorf("Clash subscription has %v, want %v", tags, want)
	}
}

// The list on the way down counts as a level; the empty object holds no value
// and counts as none.
func TestNestsWithin(t *testing.T) {
	var value interface{}
	if err := json.Unmarshal([]byte(`{"a": [{"b": 1}], "c": {}}`), &value); err != nil {
		t.Fatal(err)
	}
	if !nestsWithin(value, 3) {
		t.Error("depth 3 rejected a value that lies three levels down")
	}
	if nestsWithin(value, 2) {
		t.Error("depth 2 accepted a value that lies three levels down")
	}
}
