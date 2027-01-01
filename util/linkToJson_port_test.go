package util

import (
	"encoding/base64"
	"strings"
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

// sing-box refuses the whole config over a single empty server or a port
// outside its range.
func TestLinkWithInvalidAddress(t *testing.T) {
	naive := func(address string) string {
		return "http2://" + base64.StdEncoding.EncodeToString([]byte("user:pass@"+address)) + "#node"
	}
	legacySs := func(address string) string {
		return "ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pass@"+address)) + "#node"
	}
	for _, prefix := range []string{
		"vless://uuid@", "trojan://pass@", "hysteria://", "hysteria2://pass@", "anytls://pass@",
		"tuic://uuid:pass@", "ss://aes-128-gcm:pass@", "naive+https://user:pass@",
	} {
		scheme, _, _ := strings.Cut(prefix, ":")
		t.Run(scheme, func(t *testing.T) {
			for _, address := range []string{"node.example:0", "node.example:65536", "node.example:99999", "", ":443"} {
				if out, _, err := GetOutbound(prefix+address+"/?auth=pass#node", 0); err == nil {
					t.Errorf("%q was accepted: %v", address, *out)
				}
			}
		})
	}
	for name, uri := range map[string]string{
		"ss base64 port 0":                 legacySs("node.example:0"),
		"ss base64 without host":           legacySs(":443"),
		"naive http2 port 99999":           naive("node.example:99999"),
		"naive http2 port not a number":    naive("node.example:https"),
		"naive http2 without host":         naive(""),
		"naive http2 unclosed bracket":     naive("[2001:db8::1"),
		"ipv6 without brackets":            "vless://uuid@2001:db8::1#node",
		"naive http2 ipv6 without bracket": naive("2001:db8::1"),
	} {
		t.Run(name, func(t *testing.T) {
			if out, _, err := GetOutbound(uri, 0); err == nil {
				t.Errorf("accepted: %v", *out)
			}
		})
	}
}
