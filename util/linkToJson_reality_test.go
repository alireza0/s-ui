package util

import (
	"reflect"
	"testing"
)

// sing-box refuses a Reality outbound without uTLS, and with it the whole
// config. Xray uses chrome for a link that names no fingerprint.
func TestRealityLinkAlwaysHasUtls(t *testing.T) {
	const reality = "vless://11111111-1111-1111-1111-111111111111@192.0.2.10:443?security=reality&sni=example.com&pbk=key&sid=1234"
	for _, tc := range []struct {
		name string
		uri  string
		want interface{}
	}{
		{"no fp", reality + "#node", "chrome"},
		{"empty fp", reality + "&fp=#node", "chrome"},
		{"fp", reality + "&fp=firefox#node", "firefox"},
		{"trojan without fp", "trojan://pass@192.0.2.10:443?security=reality&sni=example.com&pbk=key&sid=1234#node", "chrome"},
		{"tls without fp", "vless://11111111-1111-1111-1111-111111111111@192.0.2.10:443?security=tls&sni=example.com#node", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := GetOutbound(tc.uri, 0)
			if err != nil {
				t.Fatal(err)
			}
			tls, _ := (*out)["tls"].(map[string]interface{})
			var want interface{}
			if tc.want != nil {
				want = map[string]interface{}{"enabled": true, "fingerprint": tc.want}
			}
			if got := tls["utls"]; !reflect.DeepEqual(got, want) {
				t.Errorf("utls = %v, want %v", got, want)
			}
		})
	}
}
