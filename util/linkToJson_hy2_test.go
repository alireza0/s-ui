package util

import "testing"

// Gecko arrived with sing-box 1.14; only salamander was read from a link, so a
// gecko node imported with no obfuscation at all. #1328
func TestHysteria2LinkObfsTypes(t *testing.T) {
	for _, obfsType := range []string{"salamander", "gecko"} {
		t.Run(obfsType, func(t *testing.T) {
			out, _, err := GetOutbound("hysteria2://pass@example.com:443/?sni=example.com&obfs="+obfsType+"&obfs-password=secret#node", 0)
			if err != nil {
				t.Fatal(err)
			}
			obfs, _ := (*out)["obfs"].(map[string]interface{})
			if obfs["type"] != obfsType || obfs["password"] != "secret" {
				t.Fatalf("obfs = %v, want %s with the link's password", (*out)["obfs"], obfsType)
			}
		})
	}
}

// A server with userpass auth expects "user:pass" as the password.
func TestHysteria2LinkUserPass(t *testing.T) {
	for _, tc := range []struct{ name, userinfo, want string }{
		{"password only", "secret@", "secret"},
		{"user and password", "alice:secret@", "alice:secret"},
		{"escaped colon", "alice%3Asecret@", "alice:secret"},
		{"escaped characters", "alice:p%40ss%2Fword@", "alice:p@ss/word"},
		{"colon in the password", "alice:one:two@", "alice:one:two"},
		{"empty password", "alice:@", "alice:"},
		{"no userinfo", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, scheme := range []string{"hysteria2", "hy2"} {
				out, _, err := GetOutbound(scheme+"://"+tc.userinfo+"example.com:443/?sni=example.com#node", 0)
				if err != nil {
					t.Fatal(err)
				}
				if got := (*out)["password"]; got != tc.want {
					t.Errorf("%s: password = %q, want %q", scheme, got, tc.want)
				}
			}
		})
	}
}
