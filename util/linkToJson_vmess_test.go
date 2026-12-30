package util

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The links s-ui writes have to come back as the same node. They did not: the
// port is a string in them, which went into server_port as it was, and a "/"
// in the base64 cut the payload off there.
func TestVmessReadsItsOwnLinks(t *testing.T) {
	const uuid = "11111111-1111-1111-1111-111111111111"
	inbound := inboundFor(t, "vmess", nil)
	inbound.Addrs = json.RawMessage(`[{"server": "node.example", "server_port": 8443, "remark": "🇩🇪 Berlin"}]`)
	links := LinkGenerator(clientConfigFor(t, "vmess", map[string]interface{}{"uuid": uuid}), inbound, "example.test", "client")
	if len(links) != 1 {
		t.Fatalf("got %d links, want 1", len(links))
	}
	payload := strings.TrimPrefix(links[0], "vmess://")
	if !strings.Contains(payload, "/") {
		t.Fatalf("the payload has no / in it, the case is not covered: %s", payload)
	}

	for _, link := range []string{links[0], links[0] + "/"} {
		out, _, err := GetOutbound(link, 0)
		if err != nil {
			t.Fatalf("%s: %v", link, err)
		}
		for key, want := range map[string]interface{}{"server": "node.example", "server_port": 8443, "uuid": uuid} {
			if got := (*out)[key]; got != want {
				t.Errorf("%s = %#v, want %#v", key, got, want)
			}
		}
	}
}

// sing-box takes a number only, and refuses the whole config over a string.
func TestVmessPort(t *testing.T) {
	cases := map[string]interface{}{
		`443`:     443,
		`"443"`:   443,
		`" 443 "`: 443,
		`""`:      nil,
		`"https"`: nil,
		`"0"`:     nil,
		`"65536"`: nil,
		`0`:       nil,
		`-1`:      nil,
		`65536`:   nil,
		`1e300`:   nil,
		`443.5`:   nil,
		`true`:    nil,
		`null`:    nil,
	}
	for port, want := range cases {
		payload := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, `{"v":"2","ps":"vm","add":"1.2.3.4","port":%s,"id":"b831381d-6324-4d53-ad4f-8cda48b30811","net":"tcp"}`, port))
		out, _, err := GetOutbound("vmess://"+payload, 0)
		if want == nil {
			if err == nil {
				t.Errorf("port %s was accepted as %#v", port, (*out)["server_port"])
			}
			continue
		}
		if err != nil {
			t.Errorf("port %s: %v", port, err)
			continue
		}
		if got := (*out)["server_port"]; got != want {
			t.Errorf("port %s became %#v, want %#v", port, got, want)
		}
	}
}
