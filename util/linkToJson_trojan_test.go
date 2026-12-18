package util

import (
	"strings"
	"testing"
)

// Trojan is a protocol over TLS, and its links normally come without a security
// parameter. Such a link used to be converted into an outbound with TLS off,
// which put the password hash and the destination on the wire unencrypted.
func TestTrojanLinkDefaultsToTls(t *testing.T) {
	for _, tc := range []struct {
		name    string
		uri     string
		enabled bool
		port    int
	}{
		{"usual", "trojan://pass@example.com:8443?sni=example.com#node", true, 8443},
		{"usual without port", "trojan://pass@example.com?sni=example.com#node", true, 443},
		{"no query", "trojan://pass@example.com:8443#node", true, 8443},
		{"explicit tls", "trojan://pass@example.com:8443?security=tls&sni=example.com#node", true, 8443},
		{"explicit none", "trojan://pass@example.com:8080?security=none&type=ws&path=%2Fws#node", false, 8080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := GetOutbound(tc.uri, 0)
			if err != nil {
				t.Fatal(err)
			}
			tls, _ := (*out)["tls"].(map[string]interface{})
			if enabled, _ := tls["enabled"].(bool); enabled != tc.enabled {
				t.Errorf("tls = %v, want enabled=%v", tls, tc.enabled)
			}
			if port := (*out)["server_port"]; port != tc.port {
				t.Errorf("server_port = %v, want %d", port, tc.port)
			}
		})
	}
}

// A missing security parameter means TLS, so the link generated for a trojan
// inbound without TLS has to state that, or importing it would switch TLS on.
func TestTrojanLinkWithoutTlsRoundTrips(t *testing.T) {
	inbound := inboundFor(t, "trojan", nil)
	links := LinkGenerator(clientConfigFor(t, "trojan", map[string]interface{}{"password": "secret"}), inbound, "example.test", "")
	if len(links) != 1 || !strings.Contains(links[0], "security=none") {
		t.Fatalf("unexpected generated links: %v", links)
	}
	out, _, err := GetOutbound(links[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	tls, _ := (*out)["tls"].(map[string]interface{})
	if enabled, _ := tls["enabled"].(bool); enabled {
		t.Errorf("tls = %v, want it off", tls)
	}
}
