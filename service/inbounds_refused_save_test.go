package service

import (
	"encoding/json"
	"fmt"
	"net"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// runningCoreService is enableTestService plus a started core: without one
// Save never gets as far as adding or removing a listener.
func runningCoreService(t *testing.T) *InboundService {
	t.Helper()
	s := enableTestService(t)
	c := corePtr
	if err := c.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return s
}

func unusedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func mixedInbound(id uint, tag string, enable bool, port int) string {
	return fmt.Sprintf(`{"id":%d,"type":"mixed","tag":%q,"enable":%t,"listen":"127.0.0.1","listen_port":%d,"out_json":{}}`, id, tag, enable, port)
}

func inboundId(t *testing.T, tag string) uint {
	t.Helper()
	var inbound model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	return inbound.Id
}

// refusedSave expects the save to fail and rolls its transaction back, which
// is all ConfigService.Save does about a failed save.
func refusedSave(t *testing.T, what string, save func(tx *gorm.DB) error) {
	t.Helper()
	tx := database.GetDB().Begin()
	err := save(tx)
	tx.Rollback()
	if err == nil {
		t.Fatalf("%s was accepted", what)
	}
}

// The core does not know a disabled inbound, so it accepted a second inbound
// under the same tag and opened its port before the unique column refused the
// row. The rollback dropped the row and left the port open, for anybody if
// the refused request named no users.
func TestRefusedNewInboundDoesNotListen(t *testing.T) {
	s := runningCoreService(t)
	port := unusedPort(t)

	saveInbound(t, s, "new", mixedInbound(0, "trial", true, port))
	if !listening(port) {
		t.Fatal("an enabled inbound is not listening")
	}
	saveInbound(t, s, "edit", mixedInbound(inboundId(t, "trial"), "trial", false, port))
	if listening(port) {
		t.Fatal("a disabled inbound is still listening")
	}

	refusedSave(t, "a second inbound with the tag of a disabled one", func(tx *gorm.DB) error {
		return s.Save(tx, "new", json.RawMessage(mixedInbound(0, "trial", true, port)), "", "localhost")
	})
	if listening(port) {
		t.Fatal("the refused inbound is listening")
	}

	refusedSave(t, "an inbound whose out_json is not an object", func(tx *gorm.DB) error {
		data := fmt.Sprintf(`{"type":"mixed","tag":"other","listen":"127.0.0.1","listen_port":%d,"out_json":"x"}`, port)
		return s.Save(tx, "new", json.RawMessage(data), "", "localhost")
	})
	if listening(port) {
		t.Fatal("an inbound without a row is listening")
	}
}

// A rename the database refused had already been carried out in the core: the
// inbound ran on under the refused tag, out of reach of a later delete or
// disable of its own tag.
func TestRefusedInboundRenameKeepsItsTag(t *testing.T) {
	s := runningCoreService(t)
	port := unusedPort(t)

	saveInbound(t, s, "new", mixedInbound(0, "on", true, port))
	saveInbound(t, s, "new", mixedInbound(0, "off", false, unusedPort(t)))

	refusedSave(t, "a rename to the tag of a disabled inbound", func(tx *gorm.DB) error {
		return s.Save(tx, "edit", json.RawMessage(mixedInbound(inboundId(t, "on"), "off", true, port)), "", "localhost")
	})
	if !listening(port) {
		t.Fatal("the refused rename stopped the inbound")
	}
	saveInbound(t, s, "del", `"on"`)
	if listening(port) {
		t.Fatal("the deleted inbound is still listening")
	}
}
