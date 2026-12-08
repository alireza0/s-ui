package util

import (
	"encoding/json"
	"net/url"
	"testing"
)

// The GUI stores UOT in out_json, but Naive share links used to drop it.
// Both supported JSON forms must reach every advertised transport.
func TestNaiveLinksCarryUDPOverTCP(t *testing.T) {
	cases := []struct {
		name    string
		outJSON string
		wantUOT string
	}{
		{"absent", "", ""},
		{"unset", `{}`, ""},
		{"boolean enabled", `{"udp_over_tcp":true}`, "1"},
		{"boolean disabled", `{"udp_over_tcp":false}`, ""},
		{"GUI enabled", `{"udp_over_tcp":{"enabled":true}}`, "1"},
		{"versioned enabled", `{"udp_over_tcp":{"enabled":true,"version":2}}`, "1"},
		{"object disabled", `{"udp_over_tcp":{"enabled":false,"version":2}}`, ""},
		{"object unset", `{"udp_over_tcp":{}}`, ""},
		{"null", `{"udp_over_tcp":null}`, ""},
		{"invalid type", `{"udp_over_tcp":"true"}`, ""},
		{"invalid JSON", `{"udp_over_tcp":`, ""},
	}
	networks := []struct {
		name    string
		value   string
		schemes []string
	}{
		{"TCP and UDP", "", []string{"http2", "naive+https", "naive+quic"}},
		{"TCP", "tcp", []string{"http2", "naive+https"}},
		{"UDP", "udp", []string{"http2", "naive+quic"}},
	}
	for _, network := range networks {
		for _, tc := range cases {
			t.Run(network.name+"/"+tc.name, func(t *testing.T) {
				inbound := inboundFor(t, "naive", map[string]interface{}{"network": network.value})
				inbound.OutJson = json.RawMessage(tc.outJSON)
				links := LinkGenerator(clientConfigFor(t, "naive", map[string]interface{}{"username": "user", "password": "password"}), inbound, "example.test", "client")
				if len(links) != len(network.schemes) {
					t.Fatalf("got %d links, want %d", len(links), len(network.schemes))
				}
				for i, link := range links {
					u, err := url.Parse(link)
					if err != nil {
						t.Fatal(err)
					}
					if u.Scheme != network.schemes[i] {
						t.Errorf("scheme = %q, want %q", u.Scheme, network.schemes[i])
					}
					if u.Query().Get("uot") != tc.wantUOT {
						t.Errorf("%s: uot = %q, want %q", u.Scheme, u.Query().Get("uot"), tc.wantUOT)
					}
				}
			})
		}
	}
}
