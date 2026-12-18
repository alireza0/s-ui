package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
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

// The core turns each server_ports range into one list element per port, so
// Save has to reject an outbound whose ranges cover more ports than there are,
// before it is stored and before the core ever sees it.
func TestOutboundSaveBoundsServerPorts(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	outbounds := OutboundService{}
	node := func(tag, ports string) json.RawMessage {
		return json.RawMessage(`{"type":"hysteria2","tag":"` + tag + `","server":"192.0.2.1","server_port":443,"password":"p","server_ports":` + ports + `}`)
	}
	list := func(portRange string, n int) string {
		return `["` + strings.Repeat(portRange+`","`, n-1) + portRange + `"]`
	}
	for tag, ports := range map[string]string{
		"plain":  `["20000:50000","443:443"]`,
		"all":    `["1:65535"]`,
		"open":   `[":"]`,
		"single": `"1:65535"`,
		"same":   list("443:443", 1000),
	} {
		if err := outbounds.Save(db, "new", node(tag, ports)); err != nil {
			t.Errorf("%s: refused: %v", tag, err)
		}
	}
	for tag, ports := range map[string]string{
		"wide":    list("1:65535", 16384),
		"twice":   `[":",":"]`,
		"overlap": `["1:","1:40000"]`,
		"entries": list("443:443", 1<<16+1),
	} {
		err := outbounds.Save(db, "new", node(tag, ports))
		if err == nil || !strings.Contains(err.Error(), "server_ports") {
			t.Errorf("%s: saved, err = %v", tag, err)
		}
	}
	var stored int64
	if err := db.Model(model.Outbound{}).Where("type = ?", "hysteria2").Count(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored != 5 {
		t.Errorf("%d outbounds stored, want the 5 that are within bounds", stored)
	}

	// editing an existing outbound goes through the same check
	var plain model.Outbound
	if err := db.Where("tag = ?", "plain").First(&plain).Error; err != nil {
		t.Fatal(err)
	}
	edit := json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"hysteria2","tag":"plain","server_ports":[":",":"]}`, plain.Id))
	if err := outbounds.Save(db, "edit", edit); err == nil {
		t.Error("edit to two full ranges saved")
	}
}

// sing-box reads field names case-insensitively, so a second spelling of the
// key must not reset the count of the first.
func TestOutboundSaveBoundsServerPortsInEverySpelling(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	wide := `["` + strings.Repeat(`1:65535","`, 16383) + `1:65535"]`
	for name, tail := range map[string]string{
		"null after":  `"Server_Ports":` + wide + `,"server_ports":null`,
		"empty after": `"SERVER_PORTS":` + wide + `,"server_ports":[]`,
	} {
		node := json.RawMessage(`{"type":"hysteria2","tag":"` + strings.ReplaceAll(name, " ", "-") + `","server":"192.0.2.1","server_port":443,"password":"p",` + tail + `}`)
		err := (&OutboundService{}).Save(db, "new", node)
		if err == nil || !strings.Contains(err.Error(), "server_ports") {
			t.Errorf("%s: saved, err = %v", name, err)
		}
	}
}
