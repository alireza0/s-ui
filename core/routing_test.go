package core

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// routingConfig is a core with a mixed inbound on port, the given route rules
// and the given DNS section.
func routingConfig(port int, rules string, dns string) []byte {
	return []byte(fmt.Sprintf(`{
		"log": {"level": "error"},
		"dns": %s,
		"inbounds": [{"type": "mixed", "tag": "in", "listen": "127.0.0.1", "listen_port": %d}],
		"outbounds": [{"type": "direct", "tag": "direct"}],
		"route": {"rules": %s}
	}`, dns, port, rules))
}

// tunnel opens a CONNECT tunnel through the mixed inbound to target.
func tunnel(t *testing.T, port int, target string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprint("127.0.0.1:", port), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(status, "200") {
		conn.Close()
		t.Fatalf("CONNECT %s: %q %v", target, status, err)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, reader
}

func tcpEchoServer(t *testing.T) string {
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
	return l.Addr().String()
}

func echoes(t *testing.T, conn net.Conn, reader *bufio.Reader, text string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(text + "\n")); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	line, err := reader.ReadString('\n')
	if err != nil || line != text+"\n" {
		t.Fatalf("read through the tunnel: %q %v", line, err)
	}
}

// A reload changes the rules new connections are routed by, keeps the box and
// the connections it carries, and leaves the rules alone when the new ones
// cannot be built.
func TestReloadRoutingSwapsRules(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(target.Close)
	targetPort := target.Listener.Addr().(*net.TCPAddr).Port
	proxy, _ := url.Parse(fmt.Sprint("http://127.0.0.1:", port))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 5 * time.Second}
	reaches := func() bool {
		resp, err := client.Get(target.URL)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}

	if err := c.Start(routingConfig(port, `[]`, `{}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	box := c.GetInstance()
	if !reaches() {
		t.Fatal("the target is not reached before any rule")
	}
	echo := tcpEchoServer(t)
	conn, reader := tunnel(t, port, echo)
	defer conn.Close()
	echoes(t, conn, reader, "before")

	reject := fmt.Sprintf(`[{"port": [%d], "action": "reject"}]`, targetPort)
	if err := c.ReloadRouting(routingConfig(port, reject, `{}`)); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if c.GetInstance() != box {
		t.Fatal("the reload replaced the box")
	}
	if reaches() {
		t.Error("the new rule is not applied")
	}
	echoes(t, conn, reader, "after")

	missing := `[{"domain": ["a.example"], "outbound": "missing"}]`
	if err := c.ReloadRouting(routingConfig(port, missing, `{}`)); err == nil {
		t.Fatal("a rule naming an outbound that does not exist was loaded")
	}
	if reaches() {
		t.Error("a refused reload took the rules in use away")
	}

	if err := c.ReloadRouting(routingConfig(port, `[]`, `{}`)); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reaches() {
		t.Error("the rule is still applied after it was removed")
	}
	echoes(t, conn, reader, "again")
}

// The DNS servers come from the reloaded config, and the generation they
// replace is closed once it had time to finish what it was doing.
func TestReloadRoutingReplacesDNS(t *testing.T) {
	prev := retireDelay
	retireDelay = 50 * time.Millisecond
	t.Cleanup(func() { retireDelay = prev })

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	if err := c.Start(routingConfig(port, `[]`, `{"servers": [{"type": "local", "tag": "a"}]}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	box := c.GetInstance()
	first := box.routing.current()

	dns := `{"servers": [{"type": "local", "tag": "a"}, {"type": "udp", "tag": "b", "server": "127.0.0.1"}], "final": "b",
		"rules": [{"domain": ["a.example"], "action": "route", "server": "a"}]}`
	rules := `[{"action": "resolve", "server": "b"}]`
	if err := c.ReloadRouting(routingConfig(port, rules, dns)); err != nil {
		t.Fatalf("reload: %v", err)
	}
	current := box.routing.current()
	if current == first {
		t.Fatal("the reload kept the generation")
	}
	if _, ok := current.transport.Transport("b"); !ok {
		t.Error("the new DNS server is not there")
	}
	if current.transport.Default().Tag() != "b" {
		t.Errorf("the final DNS server is %s", current.transport.Default().Tag())
	}
	if len(current.router.Rules()) != 1 {
		t.Errorf("the router has %d rules", len(current.router.Rules()))
	}
	if box.router.Rules()[0] != current.router.Rules()[0] {
		t.Error("the router the box hands out does not lead to the new rules")
	}

	deadline := time.Now().Add(5 * time.Second)
	for first.scopes[partRouter].Context().Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the replaced generation was never closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if current.scopes[partRouter].Context().Err() != nil {
		t.Fatal("the generation in use was closed")
	}

	// A DNS rule naming a server that is not there is refused.
	bad := `{"servers": [{"type": "local", "tag": "a"}], "rules": [{"domain": ["a.example"], "action": "route", "server": "gone"}]}`
	if err := c.ReloadRouting(routingConfig(port, `[]`, bad)); err == nil {
		t.Error("a DNS rule naming a missing server was loaded")
	}
	if box.routing.current() != current {
		t.Error("a refused reload changed the generation")
	}
}

// Stopping the core closes a generation still waiting to be closed, and a
// stopped core takes no reload.
func TestReloadRoutingThenStop(t *testing.T) {
	c := NewCore()
	port := freePort(t)
	if err := c.Start(routingConfig(port, `[]`, `{}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	box := c.GetInstance()
	first := box.routing.current()
	if err := c.ReloadRouting(routingConfig(port, `[{"action": "sniff"}]`, `{}`)); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if first.scopes[partRouter].Context().Err() == nil || box.routing.current().scopes[partRouter].Context().Err() == nil {
		t.Error("a generation outlived the box")
	}
	if portBound(port) {
		t.Error("the inbound outlived the box")
	}
	if err := c.ReloadRouting(routingConfig(port, `[]`, `{}`)); err == nil {
		t.Error("a stopped core took a reload")
	}
}
