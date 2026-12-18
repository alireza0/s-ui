package service

import (
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func inboundListening(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprint("127.0.0.1:", port), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// The deplete and reset jobs push the users of inbounds to the core once their
// own transaction is committed. Done on the plain handle, that push could run
// alongside a save: it still saw the row of an inbound the save was deleting
// and put the inbound back into the core, minus the users the deletion had
// already removed from it. It must queue behind the save, like another save.
func TestSyncInboundsUsersWaitsForASave(t *testing.T) {
	s := enableTestService(t)
	t.Cleanup(func() { _ = corePtr.Stop() })
	if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	saveInbound(t, s, "new", fmt.Sprintf(`{"type":"http","tag":"deleted","listen":"127.0.0.1","listen_port":%d}`, port))
	if !inboundListening(port) {
		t.Fatal("the new inbound is not listening")
	}
	var id uint
	database.GetDB().Model(model.Inbound{}).Select("id").Where("tag = ?", "deleted").Scan(&id)

	// A save that has removed the inbound from the core but is not committed yet
	save := database.GetDB().Begin()
	if err := s.Save(save, "del", json.RawMessage(`"deleted"`), "", "localhost"); err != nil {
		save.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.SyncInboundsUsers([]uint{id}) }()

	select {
	case err := <-done:
		save.Rollback()
		t.Fatalf("the update did not wait for the save in progress (returned %v)", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := save.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SyncInboundsUsers: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the update was still waiting after the save had committed")
	}
	if inboundListening(port) {
		t.Fatal("the deleted inbound is back in the core")
	}
}
