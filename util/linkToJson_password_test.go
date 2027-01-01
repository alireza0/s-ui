package util

import "testing"

// These protocols have no user name: the whole userinfo is the password.
func TestLinkPassword(t *testing.T) {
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
			for _, scheme := range []string{"hysteria2", "hy2", "trojan", "anytls"} {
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
