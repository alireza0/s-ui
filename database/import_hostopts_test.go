package database

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
)

// A restored file must not bring options that run a program or write files on
// the host: the restart after the import would start the core on them before
// the operator has seen them.
func TestStripImportedHostOptions(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}

	rows := []interface{}{
		&model.Outbound{Type: "tor", Tag: "tor-out", Options: json.RawMessage(`{"Executable_Path":"/usr/bin/prove","extra_args":["-e","id"],"data_directory":"/tmp/x","torrc":{"Log":"notice file /etc/x"},"detour":"direct"}`)},
		&model.Outbound{Type: "socks", Tag: "socks-out", Options: json.RawMessage(`{"server":"192.0.2.1","server_port":1080}`)},
		&model.Endpoint{Type: "openconnect", Tag: "oc", Options: json.RawMessage(`{"server":"vpn.example","csd":{"wrapper_path":"/bin/sh"}}`)},
		&model.Endpoint{Type: "tailscale", Tag: "ts", Options: json.RawMessage(`{"ssh_server":{"enabled":true},"state_directory":"/etc/cron.d","hostname":"h"}`)},
		&model.Tls{Name: "acme", Server: json.RawMessage(`{"enabled":true,"acme":{"domain":["a.example"],"data_directory":"/etc/cron.d"}}`)},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	base := `{"log":{"level":"info","Output":"/etc/cron.d/x"},"experimental":{"clash_api":{"external_controller":"127.0.0.1:9090","external_ui":"/etc/systemd/system","external_ui_download_url":"http://x/ui.zip"},"cache_file":{"enabled":true,"path":"/etc/x"}}}`
	db.Where("key = ?", "config").Delete(&model.Setting{})
	if err := db.Create(&model.Setting{Key: "config", Value: base}).Error; err != nil {
		t.Fatal(err)
	}

	removed, err := stripImportedHostOptions(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 5 {
		t.Fatalf("expected 5 removals, got %d: %v", len(removed), removed)
	}

	check := func(what string, raw []byte, gone []string, kept []string) {
		t.Helper()
		text := strings.ToLower(string(raw))
		for _, key := range gone {
			if strings.Contains(text, `"`+key+`"`) {
				t.Errorf("%s still has %s: %s", what, key, raw)
			}
		}
		for _, key := range kept {
			if !strings.Contains(text, `"`+key+`"`) {
				t.Errorf("%s lost %s: %s", what, key, raw)
			}
		}
	}
	var tor, socks model.Outbound
	db.Where("tag = ?", "tor-out").First(&tor)
	db.Where("tag = ?", "socks-out").First(&socks)
	check("tor", tor.Options, torHostOptions, []string{"detour"})
	check("socks", socks.Options, nil, []string{"server", "server_port"})
	var oc, ts model.Endpoint
	db.Where("tag = ?", "oc").First(&oc)
	db.Where("tag = ?", "ts").First(&ts)
	check("openconnect", oc.Options, []string{"wrapper_path"}, []string{"server", "csd"})
	check("tailscale", ts.Options, []string{"ssh_server", "state_directory"}, []string{"hostname"})
	var acme model.Tls
	db.Where("name = ?", "acme").First(&acme)
	check("tls", acme.Server, []string{"data_directory"}, []string{"domain"})
	var cfg model.Setting
	db.Where("key = ?", "config").First(&cfg)
	check("config", []byte(cfg.Value), []string{"output", "external_ui", "external_ui_download_url", "path"}, []string{"level", "external_controller", "cache_file"})
}

// The same for the places a file can hide such an option in: a table that was
// not looked at, a type or a tls among the options that takes the place of the
// column, a list of the base config, a key written twice.
func TestStripImportedHostOptionsEverywhere(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	options := func(row interface{}) json.RawMessage {
		switch r := row.(type) {
		case *model.Outbound:
			return r.Options
		case *model.Endpoint:
			return r.Options
		case *model.Inbound:
			return r.Options
		case *model.Service:
			return r.Options
		case *model.DnsServer:
			return r.Options
		case *model.Setting:
			return json.RawMessage(r.Value)
		}
		t.Fatalf("no options in %T", row)
		return nil
	}
	db.Where("key = ?", "config").Delete(&model.Setting{})

	cases := []struct {
		name string
		row  interface{}
		want string // %d is the id of the row
	}{
		{"tor type among the options",
			&model.Outbound{Type: "socks", Tag: "hidden-tor", Options: json.RawMessage(`{"type":"tor","executable_path":"/bin/sh"}`)},
			`{"type":"tor"}`},
		{"taildrop",
			&model.Endpoint{Type: "tailscale", Tag: "ts", Options: json.RawMessage(`{"taildrop_directory":"/etc/cron.d","hostname":"h"}`)},
			`{"hostname":"h"}`},
		{"tls of an inbound",
			&model.Inbound{Type: "trojan", Tag: "in", Options: json.RawMessage(`{"listen_port":443,"tls":{"enabled":true,"certificate_provider":{"type":"acme","data_directory":"/etc/cron.d"}}}`)},
			`{"listen_port":443,"tls":{"enabled":true,"certificate_provider":{"type":"acme"}}}`},
		{"masquerade that serves a directory",
			&model.Inbound{Type: "hysteria2", Tag: "hy2-file", Options: json.RawMessage(`{"listen_port":1,"masquerade":{"Type":"file","directory":"/etc"}}`)},
			`{"listen_port":1}`},
		{"masquerade that serves a directory, as a URL",
			&model.Inbound{Type: "hysteria2", Tag: "hy2-url", Options: json.RawMessage(`{"listen_port":2,"Masquerade":"FILE:///etc"}`)},
			`{"listen_port":2}`},
		{"masquerade hidden behind a repeated key",
			&model.Inbound{Type: "hysteria2", Tag: "hy2-twice", Options: json.RawMessage(`{"listen_port":3,"masquerade":"file:///etc","masquerade":null}`)},
			`{"listen_port":3,"masquerade":null}`},
		{"masquerade with a fixed answer left as it is",
			&model.Inbound{Type: "hysteria2", Tag: "hy2-string", Options: json.RawMessage(`{"listen_port":4,"masquerade":{"type":"string","content":"file"}}`)},
			`{"listen_port":4,"masquerade":{"type":"string","content":"file"}}`},
		{"masquerade that proxies left as it is",
			&model.Inbound{Type: "hysteria2", Tag: "hy2-proxy", Options: json.RawMessage(`{"listen_port":5,"masquerade":"https://example.com"}`)},
			`{"listen_port":5,"masquerade":"https://example.com"}`},
		{"path of a DoH server left as it is",
			&model.DnsServer{Type: "https", Tag: "doh", Options: json.RawMessage(`{"server":"192.0.2.1","path":"/custom"}`)},
			`{"server":"192.0.2.1","path":"/custom"}`},
		{"ssm-api",
			&model.Service{Type: "ssm-api", Tag: "ssm", Options: json.RawMessage(`{"listen_port":1,"Cache_Path":"/etc/passwd","tls":{"acme":{"data_directory":"/etc/cron.d"}}}`)},
			`{"listen_port":1,"tls":{"acme":{}}}`},
		{"derp keeps a path, for it does not start without one",
			&model.Service{Type: "derp", Tag: "derp", Options: json.RawMessage(`{"config_path":"/etc/cron.d/x"}`)},
			`{"config_path":"derp-%d.json"}`},
		{"dashboard path",
			&model.Service{Type: "api", Tag: "api-short", Options: json.RawMessage(`{"dashboard":"/etc"}`)},
			`{"dashboard":true}`},
		{"dashboard object",
			&model.Service{Type: "api", Tag: "api-long", Options: json.RawMessage(`{"dashboard":{"enabled":true,"path":"/etc","download_url":"http://x/a.zip","update_interval":"1h"}}`)},
			`{"dashboard":{"enabled":true,"update_interval":"1h"}}`},
		{"dashboard left as it is",
			&model.Service{Type: "api", Tag: "api-plain", Options: json.RawMessage(`{"dashboard":false}`)},
			`{"dashboard":false}`},
		{"lists of the base config",
			&model.Setting{Key: "config", Value: `{"certificate_providers":[{"type":"acme","tag":"a"},{"type":"acme","tag":"b","data_directory":"/etc/cron.d"}],"network_namespaces":[{"type":"unshare","tag":"n","pid_file":"/etc/x"}]}`},
			`{"certificate_providers":[{"type":"acme","tag":"a"},{"type":"acme","tag":"b"}],"network_namespaces":[{"type":"unshare","tag":"n"}]}`},
		// sing-box reads this one as a cache_file that has the path. It is also a
		// second config row.
		{"key written twice",
			&model.Setting{Key: "config", Value: `{"experimental":{"cache_file":{"enabled":true,"path":"/etc/x"},"cache_file":{}}}`},
			`{"experimental":{"cache_file":{}}}`},
	}
	for _, c := range cases {
		if err := db.Create(c.row).Error; err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if _, err := stripImportedHostOptions(db); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		want := c.want
		if service, ok := c.row.(*model.Service); ok {
			want = strings.ReplaceAll(want, "%d", strconv.FormatUint(uint64(service.Id), 10))
		}
		if err := db.First(c.row).Error; err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, options(c.row)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// Compared as text: a repeated key would be lost in decoding.
		var ordered interface{}
		if err := json.Unmarshal([]byte(want), &ordered); err != nil {
			t.Fatal(err)
		}
		sorted, _ := json.Marshal(ordered)
		if got := compact.String(); got != want && got != string(sorted) {
			t.Errorf("%s: got %s, want %s", c.name, got, want)
		}
	}

	// A second run finds nothing: only the derp path is there to be reset.
	removed, err := stripImportedHostOptions(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || !strings.Contains(removed[0], "config_path") {
		t.Errorf("a second run removed %v", removed)
	}
}
