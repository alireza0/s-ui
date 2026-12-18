package core

import (
	"fmt"
	"net"
	"testing"

	"github.com/sagernet/sing-box/adapter"
)

// A connection authenticated before its user was removed can reach the tracker
// after the single sweep that removal makes. It is turned away there, and its
// connection closed.
func TestSessionTrackerClosesLateSessionOfRemovedUser(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.setInboundUsers("in", map[string]struct{}{"bob": {}}, true)

	aliceClient, _ := trackConn(t, tracker, "in", "alice")
	defer aliceClient.Close()
	if sessions := tracker.Sessions(); len(sessions) != 0 {
		t.Fatalf("expected alice's late connection to be closed, got %+v", sessions)
	}
	if _, err := aliceClient.Read(make([]byte, 1)); err == nil {
		t.Fatal("alice's late connection is still open")
	}

	bobClient, _ := trackConn(t, tracker, "in", "bob")
	defer bobClient.Close()
	// Neither a session without a user nor an inbound without a list is asked.
	anonymousClient, _ := trackConn(t, tracker, "in", "")
	defer anonymousClient.Close()
	otherClient, _ := trackConn(t, tracker, "other", "alice")
	defer otherClient.Close()
	if sessions := tracker.Sessions(); len(sessions) != 3 {
		t.Fatalf("expected the sessions of bob, of no user and of another inbound, got %+v", sessions)
	}
}

// Entered before routing, a connection of a removed user is refused outright:
// nothing is dialed for it.
func TestEnterRefusesRemovedUser(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.setInboundUsers("in", map[string]struct{}{}, true)
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	if _, _, letIn := tracker.enterConnection(t.Context(), server, adapter.InboundContext{Inbound: "in", User: "alice"}); letIn {
		t.Fatal("a removed user's connection was let in")
	}
	if sessions := tracker.Sessions(); len(sessions) != 0 {
		t.Fatalf("expected no sessions, got %+v", sessions)
	}
}

// The core keeps each inbound's users as it applies them. A removed inbound
// keeps an empty list, so that re-adding the tag is what lets users back in,
// and saving it again cannot revive a removed user's held connection.
func TestCoreRecordsInboundUsers(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	vless := func(users string) []byte {
		return []byte(fmt.Sprintf(`{"type":"vless","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[%s]}`, port, users))
	}
	alice := `{"name":"alice","uuid":"11111111-1111-1111-1111-111111111111"}`
	bob := `{"name":"bob","uuid":"22222222-2222-2222-2222-222222222222"}`
	if err := c.Start([]byte(fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[%s]}`, vless(alice+","+bob)))); err != nil {
		t.Fatalf("start: %v", err)
	}
	tracker := c.GetInstance().SessionTracker()
	users := func() map[string]struct{} {
		tracker.access.Lock()
		defer tracker.access.Unlock()
		return tracker.inboundUsers["in"]
	}
	if len(users()) != 2 {
		t.Fatalf("expected the users the core started with, got %v", users())
	}
	if handled, err := c.UpdateInboundUsers(vless(bob)); !handled || err != nil {
		t.Fatalf("update: %v %v", handled, err)
	}
	if _, kept := users()["alice"]; kept || len(users()) != 1 {
		t.Fatalf("expected only bob after the update, got %v", users())
	}
	if err := c.RemoveInbound("in"); err != nil {
		t.Fatal(err)
	}
	if list := users(); list == nil || len(list) != 0 {
		t.Fatalf("expected an empty list for a removed inbound, got %v", list)
	}
	if err := c.AddInbound(vless(alice)); err != nil {
		t.Fatal(err)
	}
	if _, added := users()["alice"]; !added || len(users()) != 1 {
		t.Fatalf("expected the users of the inbound added again, got %v", users())
	}
}
