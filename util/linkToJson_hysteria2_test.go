package util

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/sagernet/sing-box/option"
)

func TestHysteria2GeckoLinkOptions(t *testing.T) {
	const options = "?obfs=gecko&obfs-password=fixture&obfs-min-packet-size=620&obfs-max-packet-size=1100&bbr-profile=conservative"
	for _, scheme := range []string{"hy2", "hysteria2"} {
		t.Run(scheme, func(t *testing.T) {
			uri := scheme + "://test@192.0.2.1:443" + options + "#gecko"
			regular, _, err := GetOutbound(uri, 0)
			if err != nil {
				t.Fatal(err)
			}
			clash, _, err := GetOutboundForClash(uri, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(regular, clash) {
				t.Fatal("Hysteria2 options differ between regular and Clash import")
			}
			raw, err := json.Marshal(regular)
			if err != nil {
				t.Fatal(err)
			}
			var outbound option.Hysteria2OutboundOptions
			if err := json.Unmarshal(raw, &outbound); err != nil {
				t.Fatal(err)
			}
			if outbound.Obfs == nil || outbound.Obfs.Type != "gecko" || outbound.Obfs.Password != "fixture" {
				t.Fatalf("Gecko options = %+v", outbound.Obfs)
			}
			if outbound.Obfs.GeckoOptions.MinPacketSize != 620 || outbound.Obfs.GeckoOptions.MaxPacketSize != 1100 || outbound.BBRProfile != "conservative" {
				t.Errorf("Gecko range or BBR profile lost: %+v / %s", outbound.Obfs.GeckoOptions, outbound.BBRProfile)
			}
		})
	}
}

func TestHysteria2OptionalGeckoSettings(t *testing.T) {
	for _, test := range []struct {
		name, query string
		want        map[string]interface{}
	}{
		{"defaults", "", map[string]interface{}{}},
		{"zero minimum", "&obfs-min-packet-size=0", map[string]interface{}{}},
		{"zero maximum", "&obfs-max-packet-size=0", map[string]interface{}{}},
		{"zero bounds", "&obfs-min-packet-size=0&obfs-max-packet-size=0", map[string]interface{}{}},
		{"empty minimum", "&obfs-min-packet-size=", map[string]interface{}{}},
		{"empty maximum", "&obfs-max-packet-size=", map[string]interface{}{}},
		{"empty bounds", "&obfs-min-packet-size=&obfs-max-packet-size=", map[string]interface{}{}},
		{"minimum", "&obfs-min-packet-size=620", map[string]interface{}{"min_packet_size": 620}},
		{"maximum", "&obfs-max-packet-size=1100", map[string]interface{}{"max_packet_size": 1100}},
		{"minimum with default maximum", "&obfs-min-packet-size=620&obfs-max-packet-size=0", map[string]interface{}{"min_packet_size": 620}},
		{"maximum with default minimum", "&obfs-min-packet-size=0&obfs-max-packet-size=1100", map[string]interface{}{"max_packet_size": 1100}},
	} {
		t.Run(test.name, func(t *testing.T) {
			outbound, _, err := GetOutbound("hy2://test@192.0.2.1:443?obfs=gecko&obfs-password=fixture"+test.query, 0)
			if err != nil {
				t.Fatal(err)
			}
			obfs := (*outbound)["obfs"].(map[string]interface{})
			delete(obfs, "type")
			delete(obfs, "password")
			if !reflect.DeepEqual(obfs, test.want) {
				t.Errorf("Gecko settings = %v, want %v", obfs, test.want)
			}
		})
	}
}

func TestHysteria2UnknownBBRProfiles(t *testing.T) {
	for _, scheme := range []string{"hy2", "hysteria2"} {
		for _, profile := range []string{"bbr2", "Aggressive", "unknown"} {
			t.Run(scheme+"/"+profile, func(t *testing.T) {
				uri := scheme + "://test@192.0.2.1:443?bbr-profile=" + profile + "#node"
				outbound, tag, err := GetOutbound(uri, 0)
				if err != nil || outbound == nil {
					t.Fatalf("unknown BBR profile rejected the link: %v", err)
				}
				if tag != "node" {
					t.Errorf("tag = %q, want node", tag)
				}
				if _, exists := (*outbound)["bbr_profile"]; exists {
					t.Error("unknown BBR profile must be omitted")
				}
			})
		}
	}
}

func TestHysteria2BBRWithoutGecko(t *testing.T) {
	for _, obfs := range []string{"", "&obfs=salamander&obfs-password=fixture"} {
		outbound, _, err := GetOutbound("hy2://test@192.0.2.1:443?bbr-profile=aggressive"+obfs, 0)
		if err != nil {
			t.Fatal(err)
		}
		if (*outbound)["bbr_profile"] != "aggressive" {
			t.Error("BBR profile should not depend on Gecko obfuscation")
		}
	}
}
