package sub

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A pinned link carries insecure only because no CA signed the node. Reading it
// back lost the pin and kept insecure, so the outbound trusted any certificate.
func TestExternalLinkCertificatePin(t *testing.T) {
	openClashTestSettings(t)
	service := &ClashService{}
	pin := strings.Repeat("AB:", 31) + "AB"
	hexPin := strings.Repeat("ab", 32)
	vmess := `{"v":"2","ps":"node","add":"192.0.2.1","port":443,"id":"uuid","net":"tcp","tls":"tls","sni":"node.example","allowInsecure":1,"pcs":"` + hexPin + `"}`
	for uri, wantFingerprint := range map[string]string{
		"hysteria2://pass@192.0.2.1:443/?sni=node.example&insecure=1&pinSHA256=" + pin + "#node":            hexPin,
		"hysteria://192.0.2.1:443/?auth=pass&peer=node.example&insecure=1&pinSHA256=" + hexPin + "#node":    hexPin,
		"tuic://uuid:pass@192.0.2.1:443?sni=node.example&insecure=1&pcs=" + hexPin + "#node":                hexPin,
		"anytls://pass@192.0.2.1:443?sni=node.example&insecure=1&pcs=" + hexPin + "#node":                   hexPin,
		"trojan://pass@192.0.2.1:443?security=tls&sni=node.example&allowInsecure=1&pcs=" + hexPin + "#node": hexPin,
		"vless://uuid@192.0.2.1:443?security=tls&sni=node.example&allowInsecure=1&pcs=" + hexPin + "#node":  hexPin,
		"https://user:pass@192.0.2.1:443?sni=node.example&insecure=1&pcs=" + hexPin + "#node":               hexPin,
		// too short to be a certificate hash: Mihomo has nothing to compare
		"hysteria2://pass@192.0.2.1:443/?sni=node.example&insecure=1&pinSHA256=abcd#node": "",
		// vmess keeps its pin in the JSON body, out of reach of the query
		"vmess://" + base64.StdEncoding.EncodeToString([]byte(vmess)): "",
	} {
		raw := externalSubTestLinks(t, []Link{{Type: "external", Uri: uri}})
		ordinary, _ := service.GetExternalOutbounds(&raw)
		clash, _ := service.GetExternalOutboundsForClash(&raw)
		if len(ordinary) != 1 || len(clash) != 1 {
			t.Fatalf("%s: got %d and %d outbounds", uri, len(ordinary), len(clash))
		}
		tls, _ := ordinary[0]["tls"].(map[string]interface{})
		if tls["enabled"] != true || tls["insecure"] != nil || tls["pinSHA256"] != nil {
			t.Errorf("%s: sing-box tls = %v, want the CA check and no unknown field", uri, tls)
		}
		proxies := externalSubTestProxies(t, service, clash)
		if len(proxies) != 1 {
			t.Fatalf("%s: got %d Clash proxies", uri, len(proxies))
		}
		fingerprint, _ := proxies[0]["fingerprint"].(string)
		if proxies[0]["skip-cert-verify"] != nil || fingerprint != wantFingerprint {
			t.Errorf("%s: Clash proxy = %v, want fingerprint %q and no skip-cert-verify", uri, proxies[0], wantFingerprint)
		}
	}
}

// A link that has insecure and no pin is still converted the way it is written.
func TestExternalLinkInsecureWithoutPin(t *testing.T) {
	openClashTestSettings(t)
	service := &ClashService{}
	raw := externalSubTestLinks(t, []Link{{Type: "external", Uri: "hysteria2://pass@192.0.2.1:443/?sni=node.example&insecure=1#node"}})
	ordinary, _ := service.GetExternalOutbounds(&raw)
	clash, _ := service.GetExternalOutboundsForClash(&raw)
	if len(ordinary) != 1 || len(clash) != 1 {
		t.Fatalf("got %d and %d outbounds", len(ordinary), len(clash))
	}
	if tls, _ := ordinary[0]["tls"].(map[string]interface{}); tls["insecure"] != true {
		t.Errorf("sing-box tls = %v, want insecure", tls)
	}
	proxies := externalSubTestProxies(t, service, clash)
	if len(proxies) != 1 || proxies[0]["skip-cert-verify"] != true || proxies[0]["fingerprint"] != nil {
		t.Errorf("Clash proxies = %v, want skip-cert-verify and no fingerprint", proxies)
	}
}
