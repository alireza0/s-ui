package core

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// When the Trojan login fails, the connection is the fallback server's. Route
// rules may still say how it travels there, but a peer without a password must
// not pick the rule by what it sends: under the sniff and hijack-dns rules a
// new installation ships, a DNS query in place of the login got its answer from
// the core's own resolver and the fallback server never saw it.
func TestTrojanFallbackIsNotSniffed(t *testing.T) {
	site, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = site.Close() })
	received := make(chan []byte, 1)
	go func() {
		conn, err := site.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		request := make([]byte, 512)
		n, _ := conn.Read(request)
		received <- request[:n]
		_, _ = conn.Write([]byte("site"))
	}()

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	config := fmt.Sprintf(`{"log":{"level":"error"},
		"dns":{"servers":[{"type":"hosts","tag":"hosts","predefined":{"db.office.internal":"10.20.30.40"}}]},
		"inbounds":[{"type":"trojan","tag":"trojan","listen":"127.0.0.1","listen_port":%d,
			"users":[{"name":"alice","password":"secret"}],
			"fallback":{"server":"127.0.0.1","server_port":%d}}],
		"outbounds":[{"type":"direct","tag":"direct"}],
		"route":{"rules":[{"action":"sniff"},{"protocol":["dns"],"action":"hijack-dns"}]}}`,
		port, site.Addr().(*net.TCPAddr).Port)
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start: %v", err)
	}

	// DNS over TCP: an A query for db.office.internal
	query := []byte{0, 36, 0x12, 0x34, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, "\x02db\x06office\x08internal\x00\x00\x01\x00\x01"...)
	conn, err := net.DialTimeout("tcp", fmt.Sprint("127.0.0.1:", port), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	answer := make([]byte, 512)
	n, _ := io.ReadAtLeast(conn, answer, 4)
	if bytes.Contains(answer[:n], []byte{10, 20, 30, 40}) {
		t.Fatalf("the core's resolver answered a peer that has not logged in: %x", answer[:n])
	}
	select {
	case request := <-received:
		if !bytes.Equal(request, query) {
			t.Fatalf("the fallback server received %x", request)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the query did not reach the fallback server")
	}
	if string(answer[:n]) != "site" {
		t.Fatalf("expected the fallback server's answer, got %x", answer[:n])
	}
}
