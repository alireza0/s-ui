package service

import (
	"encoding/json"
	"testing"
)

func TestParseTrustedProxies(t *testing.T) {
	good := map[string][]string{
		"":                                 {},
		DefaultTrustedProxies:              {"127.0.0.0/8", "::1/128"},
		"10.0.0.5, 172.16.0.0/12\nfd00::1": {"10.0.0.5/32", "172.16.0.0/12", "fd00::1/128"},
		"192.168.1.7/24":                   {"192.168.1.0/24"},
	}
	for value, want := range good {
		nets, err := ParseTrustedProxies(value)
		if err != nil {
			t.Errorf("%q: %v", value, err)
			continue
		}
		if len(nets) != len(want) {
			t.Errorf("%q: got %v, want %v", value, nets, want)
			continue
		}
		for i, n := range nets {
			if n.String() != want[i] {
				t.Errorf("%q: entry %d = %s, want %s", value, i, n, want[i])
			}
		}
	}

	for _, value := range []string{"nginx", "10.0.0.0/33", "0.0.0.0/0", "::/0", "127.0.0.1, x"} {
		if _, err := ParseTrustedProxies(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestSaveNormalizesTrustedProxies(t *testing.T) {
	db := settingTestDB(t)
	s := &SettingService{}

	payload, _ := json.Marshal(map[string]string{"trustedProxies": "0.0.0.0/0"})
	if err := s.Save(db, payload); err == nil {
		t.Fatal("Save accepted a range that trusts everyone")
	}

	payload, _ = json.Marshal(map[string]string{"trustedProxies": " 127.0.0.1 ,\n10.1.0.0/16 "})
	if err := s.Save(db, payload); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.getString("trustedProxies"); v != "127.0.0.1/32,10.1.0.0/16" {
		t.Errorf("stored %q", v)
	}
}

// An install that never set it trusts only a proxy on the same host, not the
// private ranges it used to.
func TestTrustedProxiesDefaultsToLoopback(t *testing.T) {
	settingTestDB(t)
	s := &SettingService{}
	nets, err := s.GetTrustedProxies()
	if err != nil {
		t.Fatal(err)
	}
	if len(nets) != 2 || nets[0].String() != "127.0.0.0/8" || nets[1].String() != "::1/128" {
		t.Errorf("default = %v", nets)
	}
}
