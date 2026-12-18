package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

// When the core refuses an edit the database is rolled back, so the running
// core has to keep the outbound too. The edit used to remove it first and never
// put it back: if route.final named it, client traffic then left through the
// first outbound still there, "direct" on a normal install.
func TestRefusedOutboundEditKeepsTheRunningOne(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() {
		_ = corePtr.Stop()
		corePtr = prev
	})

	// Stored after "direct", which every new database starts with
	exit := model.Outbound{Type: "http", Tag: "exit", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1}`)}
	if err := db.Create(&exit).Error; err != nil {
		t.Fatal(err)
	}
	outbounds := OutboundService{}
	stored, err := outbounds.GetAllConfig(db)
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]any{
		"log":       map[string]any{"level": "error"},
		"outbounds": stored,
		"route":     map[string]any{"final": "exit"},
	})
	if err = corePtr.Start(config); err != nil {
		t.Fatalf("start: %v", err)
	}
	running := func() (string, string) {
		manager := corePtr.GetInstance().Outbound()
		exit, loaded := manager.Outbound("exit")
		if !loaded {
			return "", manager.Default().Tag()
		}
		return exit.Type(), manager.Default().Tag()
	}
	edit := func(outboundType string, options map[string]any) error {
		options["id"], options["type"], options["tag"] = exit.Id, outboundType, "exit"
		options["server"], options["server_port"] = "127.0.0.1", 1
		data, _ := json.Marshal(options)
		return outbounds.Save(db, "edit", data)
	}

	err = edit("http", map[string]any{"tls": map[string]any{
		"enabled":          true,
		"certificate_path": filepath.Join(t.TempDir(), "missing.crt"),
	}})
	if err == nil {
		t.Fatal("an outbound with a missing certificate file was saved")
	}
	if outboundType, final := running(); outboundType != "http" || final != "exit" {
		t.Fatalf("after a refused edit the core runs exit as %q and sends unmatched traffic to %q", outboundType, final)
	}

	if err = edit("socks", map[string]any{}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if outboundType, final := running(); outboundType != "socks" || final != "exit" {
		t.Fatalf("after an edit the core runs exit as %q and sends unmatched traffic to %q", outboundType, final)
	}
}
