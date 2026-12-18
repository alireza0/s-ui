package database

import (
	"encoding/json"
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
