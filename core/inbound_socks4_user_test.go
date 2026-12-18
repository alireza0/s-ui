package core

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// echoServer is the destination behind the proxy: it echoes what it is sent.
func echoServer(t *testing.T) *net.TCPAddr {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr)
}

// proxyExchange writes a proxy request and five bytes of payload to an inbound,
// then reads the replyLen bytes of the reply and the payload echoed back. By
// then the session is routed and carries traffic; the connection is left open.
func proxyExchange(t *testing.T, port int, request []byte, replyLen int) {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = conn.Write(append(request, "hello"...)); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, replyLen+5)
	if _, err = io.ReadFull(conn, reply); err != nil {
		t.Fatalf("proxy exchange: %v", err)
	}
	if string(reply[replyLen:]) != "hello" {
		t.Fatalf("unexpected echo %q", reply[replyLen:])
	}
}

// A SOCKS4 request carries a user ID the sender is free to make up. On an
// inbound without users nobody checks it, so it must not end up as the user of
// the session: traffic is booked to the client of that name, and whoever can
// reach such an inbound could use up the quota of a client of another inbound.
func TestSocks4UserIDIsNotAUser(t *testing.T) {
	target := echoServer(t)
	connect := append([]byte{4, 1, byte(target.Port >> 8), byte(target.Port), 127, 0, 0, 1}, "victim\x00"...)

	for _, inboundType := range []string{"mixed", "socks"} {
		t.Run(inboundType, func(t *testing.T) {
			c := NewCore()
			t.Cleanup(func() { _ = c.Stop() })
			open, closed := freePort(t), freePort(t)
			config := fmt.Sprintf(`{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}],"inbounds":[
				{"type":%[1]q,"tag":"open","listen":"127.0.0.1","listen_port":%[2]d},
				{"type":%[1]q,"tag":"closed","listen":"127.0.0.1","listen_port":%[3]d,"users":[{"username":"alice","password":""}]}]}`,
				inboundType, open, closed)
			if err := c.Start([]byte(config)); err != nil {
				t.Fatalf("start: %v", err)
			}
			tracker := c.GetInstance().SessionTracker()

			proxyExchange(t, open, connect, 8)
			sessions := tracker.Sessions()
			if len(sessions) != 1 || sessions[0].Inbound != "open" {
				t.Fatalf("expected one session on the inbound without users, got %+v", sessions)
			}
			if sessions[0].User != "" {
				t.Errorf("unverified SOCKS4 user ID became the session's user %q", sessions[0].User)
			}
			for _, stat := range *tracker.GetStats() {
				if stat.Resource == "user" {
					t.Errorf("traffic booked to user %q", stat.Tag)
				}
			}

			// An inbound with users does verify the ID (SOCKS4 has no password,
			// so against an empty one); that session must keep its user.
			connectAlice := append(append([]byte{}, connect[:8]...), "alice\x00"...)
			proxyExchange(t, closed, connectAlice, 8)
			users := map[string]string{}
			for _, session := range tracker.Sessions() {
				users[session.Inbound] = session.User
			}
			if users["closed"] != "alice" {
				t.Errorf("verified user lost: sessions by inbound %v", users)
			}
		})
	}
}
