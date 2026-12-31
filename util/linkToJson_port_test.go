package util

import (
	"encoding/base64"
	"testing"
)

// The port of these links is optional, and Hysteria2 spells its default out in
// the URI scheme. The port was defaulted, but the host of such a link was lost,
// so the node came out with an empty server.
func TestLinkWithoutPort(t *testing.T) {
	naive := base64.StdEncoding.EncodeToString([]byte("user:pass@node.example"))
	legacySs := base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pass@node.example"))
	for _, tc := range []struct {
		name   string
		uri    string
		server string
		port   int
	}{
		{"vless", "vless://uuid@node.example?type=tcp#node", "node.example", 80},
		{"vless tls", "vless://uuid@node.example?security=tls#node", "node.example", 443},
		{"trojan", "trojan://pass@node.example#node", "node.example", 443},
		{"trojan without tls", "trojan://pass@node.example?security=none#node", "node.example", 80},
		{"hysteria", "hysteria://node.example?auth=pass#node", "node.example", 443},
		{"hysteria2", "hysteria2://pass@node.example/?sni=real.example#node", "node.example", 443},
		{"anytls", "anytls://pass@node.example/?sni=real.example#node", "node.example", 443},
		{"tuic", "tuic://uuid:pass@node.example?alpn=h3#node", "node.example", 443},
		{"shadowsocks", "ss://aes-128-gcm:pass@node.example#node", "node.example", 443},
		{"shadowsocks base64", "ss://" + legacySs + "#node", "node.example", 443},
		{"naive", "naive+https://user:pass@node.example#node", "node.example", 443},
		{"naive http2", "http2://" + naive + "#node", "node.example", 443},
		{"empty port", "hysteria2://pass@node.example:/#node", "node.example", 443},
		{"ipv4", "hysteria2://pass@192.0.2.1#node", "192.0.2.1", 443},
		{"ipv6", "hysteria2://pass@[2001:db8::1]#node", "2001:db8::1", 443},
		{"ipv6 with port", "hysteria2://pass@[2001:db8::1]:8443#node", "2001:db8::1", 8443},
		// ambiguous, so its last group must not be taken for a port
		{"ipv6 without brackets", "vless://uuid@2001:db8::1#node", "", 80},
		{"with port", "hysteria2://pass@node.example:8443#node", "node.example", 8443},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := GetOutbound(tc.uri, 0)
			if err != nil {
				t.Fatal(err)
			}
			if server := (*out)["server"]; server != tc.server {
				t.Errorf("server = %q, want %q", server, tc.server)
			}
			if port := (*out)["server_port"]; port != tc.port {
				t.Errorf("server_port = %v, want %d", port, tc.port)
			}
		})
	}
}
