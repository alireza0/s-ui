package util

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestFillOutJsonNaiveClearsStaleQuic(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "naive",
		Tag:     "naive-in",
		Options: json.RawMessage(`{"listen_port": 443}`),
		// out_json left over from a previous save with QUIC enabled
		OutJson: json.RawMessage(`{"quic": true, "quic_congestion_control": "bbr"}`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	if v, ok := out["quic"]; ok {
		t.Errorf("quic should be removed when quic_congestion_control is cleared, got %v", v)
	}
	if v, ok := out["quic_congestion_control"]; ok {
		t.Errorf("quic_congestion_control should be removed when cleared, got %v", v)
	}
}

func TestFillOutJsonNaiveSetsQuic(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "naive",
		Tag:     "naive-in",
		Options: json.RawMessage(`{"listen_port": 443, "quic_congestion_control": "bbr_standard"}`),
		OutJson: json.RawMessage(`{}`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	if out["quic"] != true {
		t.Errorf("quic = %v, want true", out["quic"])
	}
	if out["quic_congestion_control"] != "bbr" {
		t.Errorf("quic_congestion_control = %v, want bbr (mapped from bbr_standard)", out["quic_congestion_control"])
	}
}

// The client has to speak what the inbound listens for: a udp one without a
// congestion control used to be handed out as HTTPS, a tcp one with a leftover
// congestion control as QUIC.
func TestFillOutJsonNaiveFollowsNetwork(t *testing.T) {
	for _, test := range []struct {
		options    string
		quic       interface{}
		congestion interface{}
	}{
		{`{"network": "udp"}`, true, nil},
		{`{"network": "udp", "quic_congestion_control": "cubic"}`, true, "cubic"},
		{`{"network": "tcp"}`, nil, nil},
		{`{"network": "tcp", "quic_congestion_control": "cubic"}`, nil, nil},
		{`{}`, nil, nil},
		{`{"quic_congestion_control": "cubic"}`, true, "cubic"},
	} {
		inbound := &model.Inbound{
			Type: "naive", Tag: "naive-in",
			Options: json.RawMessage(test.options), OutJson: json.RawMessage(`{}`),
		}
		if err := FillOutJson(inbound, "example.com"); err != nil {
			t.Fatal(err)
		}
		var out map[string]interface{}
		if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
			t.Fatal(err)
		}
		if out["quic"] != test.quic || out["quic_congestion_control"] != test.congestion {
			t.Errorf("%s: quic = %v, quic_congestion_control = %v, want %v and %v", test.options,
				out["quic"], out["quic_congestion_control"], test.quic, test.congestion)
		}
	}
}

// handshake_timeout is entered once on the server side, so out_json has to
// carry it over to the client config the same way it does the TLS versions.
// Client-only keys such as spoof stay untouched.
func TestFillOutJsonTlsHandshakeTimeout(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "vless",
		Tag:     "vless-in",
		Options: json.RawMessage(`{"listen_port": 443}`),
		OutJson: json.RawMessage(`{}`),
		TlsId:   1,
		Tls: &model.Tls{
			Id:     1,
			Name:   "tls",
			Server: json.RawMessage(`{"enabled": true, "handshake_timeout": "20s"}`),
			Client: json.RawMessage(`{"spoof": "allowed.example.com", "spoof_method": "wrong-checksum"}`),
		},
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	tls, ok := out["tls"].(map[string]interface{})
	if !ok {
		t.Fatalf("tls is missing from out_json: %s", inbound.OutJson)
	}
	if tls["handshake_timeout"] != "20s" {
		t.Errorf("handshake_timeout should be copied to the client config, got %v", tls["handshake_timeout"])
	}
	if tls["spoof"] != "allowed.example.com" {
		t.Errorf("spoof should be kept, got %v", tls["spoof"])
	}
	if tls["spoof_method"] != "wrong-checksum" {
		t.Errorf("spoof_method should be kept, got %v", tls["spoof_method"])
	}
}

func TestFillOutJsonSnellV6(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "snell",
		Tag:     "snell-in",
		Options: json.RawMessage(`{"listen_port": 443, "version": 6, "psk": "sharedpsk", "mode": "unshaped"}`),
		// What a freshly created inbound carries before its first save.
		OutJson: json.RawMessage(`null`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	if out["version"] != float64(6) {
		t.Errorf("version = %v, want 6", out["version"])
	}
	if out["psk"] != "sharedpsk" {
		t.Errorf("psk = %v, want sharedpsk", out["psk"])
	}
	if out["mode"] != "unshaped" {
		t.Errorf("mode = %v, want unshaped", out["mode"])
	}
	if out["server"] != "example.com" {
		t.Errorf("server = %v, want example.com", out["server"])
	}
}

// sing-box numbers the two ends of one protocol generation differently: the
// client that speaks to a version 5 inbound is a version 4 outbound.
func TestFillOutJsonSnellV5MapsToClientVersion4(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "snell",
		Tag:     "snell-in",
		Options: json.RawMessage(`{"listen_port": 443, "version": 5, "psk": "sharedpsk", "obfs_mode": "http"}`),
		OutJson: json.RawMessage(`null`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	if out["version"] != float64(4) {
		t.Errorf("version = %v, want 4", out["version"])
	}
	if out["obfs_mode"] != "http" {
		t.Errorf("obfs_mode = %v, want http", out["obfs_mode"])
	}
	if _, ok := out["mode"]; ok {
		t.Error("mode belongs to version 6 and must not appear on a version 4 client")
	}
}

// Switching an existing inbound from version 5 to 6 must not leave the obfs
// options of the old version behind.
func TestFillOutJsonSnellClearsStaleVersionOptions(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "snell",
		Tag:     "snell-in",
		Options: json.RawMessage(`{"listen_port": 443, "version": 6, "psk": "sharedpsk"}`),
		OutJson: json.RawMessage(`{"version": 4, "obfs_mode": "tls", "obfs_host": "bing.com"}`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"obfs_mode", "obfs_host"} {
		if v, ok := out[key]; ok {
			t.Errorf("%s survived the switch to version 6: %v", key, v)
		}
	}
	if out["version"] != float64(6) {
		t.Errorf("version = %v, want 6", out["version"])
	}
}

func TestFillOutJsonHysteria2Realm(t *testing.T) {
	inbound := &model.Inbound{
		Type: "hysteria2",
		Tag:  "hy2-in",
		Options: json.RawMessage(`{"listen_port": 443, "realm": {
			"server_url": "https://realm.example.com", "token": "server-token", "realm_id": "home",
			"stun_servers": ["stun.example.com"], "port_mapping": {"enabled": true}}}`),
		OutJson: json.RawMessage(`{"server_ports": ["2000:3000"], "hop_interval": "30s", "hop_interval_max": "60s", "realm": {"token": "client-token", "realm_id": "stale"}}`),
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"server", "server_port", "server_ports", "hop_interval"} {
		if v, ok := out[key]; ok {
			t.Errorf("%s conflicts with realm, got %v", key, v)
		}
	}
	realm, _ := out["realm"].(map[string]interface{})
	if realm["server_url"] != "https://realm.example.com" || realm["realm_id"] != "home" {
		t.Errorf("realm not taken from the inbound: %v", realm)
	}
	if realm["token"] != "client-token" {
		t.Errorf("token = %v, want the client token kept from out_json", realm["token"])
	}
	if _, ok := realm["port_mapping"]; ok {
		t.Errorf("port_mapping is the server's gateway setting and must not reach clients")
	}

	// Dropping the realm on the inbound brings the server address back.
	inbound.Options = json.RawMessage(`{"listen_port": 443}`)
	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}
	out = nil
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["realm"]; ok {
		t.Errorf("realm survived its removal from the inbound")
	}
	if out["server"] != "example.com" {
		t.Errorf("server = %v, want example.com", out["server"])
	}
}

// sing-box refuses to start a naive outbound whose TLS block carries alpn,
// versions or ciphers, so none of the server profile's values may reach it.
func TestFillOutJsonNaiveDropsUnsupportedTls(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "naive",
		Tag:     "naive-in",
		Options: json.RawMessage(`{"listen_port": 443}`),
		OutJson: json.RawMessage(`{}`),
		TlsId:   1,
		Tls: &model.Tls{
			Id:   1,
			Name: "tls",
			Server: json.RawMessage(`{"enabled": true, "server_name": "naive.example.com",
				"alpn": ["h2", "http/1.1"], "min_version": "1.2", "max_version": "1.3",
				"cipher_suites": ["TLS_AES_128_GCM_SHA256"]}`),
			Client: json.RawMessage(`{"insecure": true, "utls": {"enabled": true, "fingerprint": "chrome"}}`),
		},
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	tls, ok := out["tls"].(map[string]interface{})
	if !ok {
		t.Fatalf("tls is missing from out_json: %s", inbound.OutJson)
	}
	for _, key := range []string{"alpn", "min_version", "max_version", "cipher_suites", "insecure", "utls"} {
		if v, ok := tls[key]; ok {
			t.Errorf("%s is not supported on naive outbound, got %v", key, v)
		}
	}
	if tls["enabled"] != true || tls["server_name"] != "naive.example.com" {
		t.Errorf("enabled and server_name should be kept, got %v", tls)
	}
}

// The same server profile on another protocol keeps its alpn.
func TestFillOutJsonKeepsAlpnForOtherProtocols(t *testing.T) {
	inbound := &model.Inbound{
		Type:    "trojan",
		Tag:     "trojan-in",
		Options: json.RawMessage(`{"listen_port": 443}`),
		OutJson: json.RawMessage(`{}`),
		TlsId:   1,
		Tls: &model.Tls{
			Id:     1,
			Name:   "tls",
			Server: json.RawMessage(`{"enabled": true, "alpn": ["h2", "http/1.1"]}`),
			Client: json.RawMessage(`{}`),
		},
	}

	if err := FillOutJson(inbound, "example.com"); err != nil {
		t.Fatal(err)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(inbound.OutJson, &out); err != nil {
		t.Fatal(err)
	}
	tls, _ := out["tls"].(map[string]interface{})
	if _, ok := tls["alpn"]; !ok {
		t.Errorf("alpn should be kept for trojan, got %v", tls)
	}
}
