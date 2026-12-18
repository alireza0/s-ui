package core

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
)

// The route rules of the panel's default config. The DNS server answers from a
// fixed list, so no resolver is needed to run the tests.
const hijackDNSCoreConfig = `{
	"log": {"level": "error"},
	"dns": {"servers": [{"type": "hosts", "tag": "hosts", "predefined": {"tracked.test": "192.0.2.1"}}]},
	"route": {"rules": [{"action": "sniff"}, {"protocol": ["dns"], "action": "hijack-dns"}]}
}`

// An A query for tracked.test.
var trackedQuery = append(append([]byte{0x12, 0x34, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}, "\x07tracked\x04test\x00"...), 0, 1, 0, 1)

// Deliberately not routable: a DNS query sent there is answered by the core.
var hijackedAddress = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 53), Port: 53}

func startTrackedSocks(t *testing.T) (*SessionTracker, int) {
	t.Helper()
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(hijackDNSCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	// The inbound is added to the running core, the way the panel adds one.
	port := freePort(t)
	inbound := fmt.Sprintf(`{"type":"socks","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[{"username":"alice","password":"secret"}]}`, port)
	if err := c.AddInbound([]byte(inbound)); err != nil {
		t.Fatalf("add inbound: %v", err)
	}
	return c.GetInstance().SessionTracker(), port
}

// socksRequest authenticates to the SOCKS5 inbound as alice and makes a single
// request: command 1 is a connect to the address, command 3 a UDP associate.
// The connection is returned with the port from the server's reply.
func socksRequest(t *testing.T, proxyPort int, command byte, address *net.TCPAddr) (net.Conn, int) {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", proxyPort))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	request := append([]byte{5, command, 0, 1}, address.IP.To4()...)
	request = binary.BigEndian.AppendUint16(request, uint16(address.Port))
	var reply []byte
	for _, step := range []struct {
		request     []byte
		replyLength int
		accepted    byte
	}{
		{[]byte{5, 1, 2}, 2, 2},
		{[]byte("\x01\x05alice\x06secret"), 2, 0},
		{request, 10, 0},
	} {
		if _, err = conn.Write(step.request); err != nil {
			t.Fatal(err)
		}
		reply = make([]byte, step.replyLength)
		if _, err = io.ReadFull(conn, reply); err != nil {
			t.Fatal(err)
		}
		if reply[1] != step.accepted {
			t.Fatalf("socks request % x refused: % x", step.request, reply)
		}
	}
	return conn, int(binary.BigEndian.Uint16(reply[8:]))
}

// waitTraffic keeps draining the aggregate counters until every one that is
// asked for has reached its expected value. The core counts a write once it
// has been made, so the bytes can be with the peer slightly before they are
// counted. Traffic counted twice ends up above the expected value.
func waitTraffic(t *testing.T, tracker *SessionTracker, want map[string]int64) {
	t.Helper()
	got := map[string]int64{}
	drain := func() bool {
		for _, stat := range *tracker.GetStats() {
			direction := "/down"
			if stat.Direction {
				direction = "/up"
			}
			got[stat.Resource+"/"+stat.Tag+direction] += stat.Traffic
		}
		for key, traffic := range want {
			if got[key] < traffic {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(5 * time.Second)
	for !drain() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	drain()
	for key, traffic := range want {
		if got[key] != traffic {
			t.Fatalf("expected %d bytes for %s, got %d (all: %v)", traffic, key, got[key], got)
		}
	}
}

func waitSessions(t *testing.T, tracker *SessionTracker, count int) []SessionInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sessions := tracker.Sessions()
		if len(sessions) == count {
			return sessions
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d sessions, got %+v", count, sessions)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Connection trackers are called by sing-box only when a connection goes to an
// outbound. A connection answered by hijack-dns never came that far: a client
// could carry data in DNS queries and answers without any of it being charged
// to the quota, and the connection survived the client being disabled.
func TestHijackedDNSIsCountedAndCut(t *testing.T) {
	tracker, port := startTrackedSocks(t)
	conn, _ := socksRequest(t, port, 1, hijackedAddress)

	// DNS over TCP puts the length in front of every message.
	query := append(binary.BigEndian.AppendUint16(nil, uint16(len(trackedQuery))), trackedQuery...)
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	answerLength := make([]byte, 2)
	if _, err := io.ReadFull(conn, answerLength); err != nil {
		t.Fatalf("no answer from hijack-dns: %v", err)
	}
	answer := make([]byte, binary.BigEndian.Uint16(answerLength))
	if _, err := io.ReadFull(conn, answer); err != nil {
		t.Fatal(err)
	}

	sessions := waitSessions(t, tracker, 1)
	if sessions[0].User != "alice" || sessions[0].Inbound != "in" || sessions[0].Outbound != "" {
		t.Fatalf("unexpected session: %+v", sessions[0])
	}
	waitTraffic(t, tracker, map[string]int64{
		"user/alice/up":   int64(len(query)),
		"user/alice/down": int64(2 + len(answer)),
		"inbound/in/up":   int64(len(query)),
		"inbound/in/down": int64(2 + len(answer)),
	})

	if closed := tracker.CloseByUser("alice"); closed != 1 {
		t.Fatalf("expected 1 closed session, got %d", closed)
	}
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected the connection to be closed, got %v", err)
	}
}

// The UDP variant. The packet that sniffing has read is given to hijack-dns
// beside the connection, and hijack-dns counts it on its own: the first query
// of a connection is therefore the one at risk of being charged twice.
func TestHijackedDNSPacketsAreCountedOnce(t *testing.T) {
	tracker, port := startTrackedSocks(t)
	_, relayPort := socksRequest(t, port, 3, &net.TCPAddr{IP: net.IPv4zero})
	relay, err := net.Dial("udp", fmt.Sprint("127.0.0.1:", relayPort))
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	_ = relay.SetDeadline(time.Now().Add(10 * time.Second))

	// SOCKS5 UDP header: reserved, fragment, address type IPv4, address, port.
	header := append([]byte{0, 0, 0, 1}, hijackedAddress.IP.To4()...)
	header = binary.BigEndian.AppendUint16(header, uint16(hijackedAddress.Port))
	var down int64
	for i := 0; i < 3; i++ {
		if _, err = relay.Write(append(header, trackedQuery...)); err != nil {
			t.Fatal(err)
		}
		n, err := relay.Read(make([]byte, 1500))
		if err != nil {
			t.Fatalf("no answer from hijack-dns: %v", err)
		}
		down += int64(n - len(header))
	}

	waitTraffic(t, tracker, map[string]int64{
		"user/alice/up":   3 * int64(len(trackedQuery)),
		"user/alice/down": down,
	})
	if closed := tracker.CloseByUser("alice"); closed != 1 {
		t.Fatalf("expected 1 closed session, got %d", closed)
	}
}

// A connection that goes on to an outbound passes the tracker twice, first
// through the inbound's router and then as a routed connection. It must remain
// a single session and be charged a single time.
func TestRoutedConnectionIsCountedOnce(t *testing.T) {
	tracker, port := startTrackedSocks(t)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		peer, err := echo.Accept()
		if err != nil {
			return
		}
		defer peer.Close()
		_, _ = io.Copy(peer, peer)
	}()

	conn, _ := socksRequest(t, port, 1, echo.Addr().(*net.TCPAddr))
	payload := make([]byte, 4096)
	if _, err = conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(conn, payload); err != nil {
		t.Fatal(err)
	}

	sessions := waitSessions(t, tracker, 1)
	if sessions[0].User != "alice" || sessions[0].Inbound != "in" || sessions[0].Outbound != "direct" {
		t.Fatalf("unexpected session: %+v", sessions[0])
	}
	want := map[string]int64{}
	for _, key := range []string{"user/alice", "inbound/in", "outbound/direct"} {
		want[key+"/up"] = 4096
		want[key+"/down"] = 4096
	}
	waitTraffic(t, tracker, want)
	sessions = waitSessions(t, tracker, 1)
	if sessions[0].Upload != 4096 || sessions[0].Download != 4096 {
		t.Fatalf("expected 4096 bytes each way on the session, got %d up and %d down", sessions[0].Upload, sessions[0].Download)
	}

	conn.Close()
	waitSessions(t, tracker, 0)
}

// Only a connection with a user is entered.
func TestOnlyUserConnectionsAreEntered(t *testing.T) {
	tracker := NewSessionTracker()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	for _, metadata := range []adapter.InboundContext{
		{Inbound: "in"},
	} {
		if _, conn, _ := tracker.enterConnection(t.Context(), server, metadata); conn != server {
			t.Fatalf("connection was entered: %+v", metadata)
		}
	}
	if sessions := tracker.Sessions(); len(sessions) != 0 {
		t.Fatalf("expected no sessions, got %+v", sessions)
	}

	_, conn, _ := tracker.enterConnection(t.Context(), server, adapter.InboundContext{Inbound: "next", User: "alice"})
	if sessions := tracker.Sessions(); len(sessions) != 1 || sessions[0].Inbound != "next" {
		t.Fatalf("expected the session of the second inbound, got %+v", sessions)
	}
	conn.Close()
}
