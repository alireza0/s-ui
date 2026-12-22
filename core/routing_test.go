package core

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	"github.com/sagernet/sing-box/option"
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

// ReloadRouting prepares and applies a routing in one go.
func (c *Core) ReloadRouting(config []byte) error {
	prepared, err := c.PrepareRouting(config)
	if err != nil {
		return err
	}
	if !prepared.Apply() {
		return errBoxClosing
	}
	return nil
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
	if err := c.Start(routingConfig(port, `[]`, `{"servers": [{"type": "local", "tag": "a"}, {"type": "local", "tag": "z"}]}`)); err != nil {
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

// localDNS answers every A query with 127.0.0.1 and returns its port.
func localDNS(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &mDNS.Server{PacketConn: conn, Handler: mDNS.HandlerFunc(func(w mDNS.ResponseWriter, r *mDNS.Msg) {
		reply := new(mDNS.Msg)
		reply.SetReply(r)
		if r.Question[0].Qtype == mDNS.TypeA {
			reply.Answer = append(reply.Answer, &mDNS.A{
				Hdr: mDNS.RR_Header{Name: r.Question[0].Name, Rrtype: mDNS.TypeA, Class: mDNS.ClassINET, Ttl: 1},
				A:   net.IPv4(127, 0, 0, 1),
			})
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return conn.LocalAddr().(*net.UDPAddr).Port
}

// What outlives a generation must not be left with the parts of it: an outbound
// keeps the domain resolver it was made with, and a hijacked DNS stream the
// router that took it. Both have to work on once that generation is closed.
func TestReloadRoutingLeavesNothingBehind(t *testing.T) {
	prev := retireDelay
	retireDelay = 20 * time.Millisecond
	t.Cleanup(func() { retireDelay = prev })

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port, dnsPort := freePort(t), localDNS(t)
	config := func(reject int) []byte {
		return []byte(fmt.Sprintf(`{
			"log": {"level": "error"},
			"dns": {"servers": [{"type": "udp", "tag": "a", "server": "127.0.0.1", "server_port": %d}, {"type": "local", "tag": "l"}], "final": "a"},
			"inbounds": [{"type": "mixed", "tag": "in", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [{"type": "direct", "tag": "direct", "domain_resolver": "a"}],
			"route": {"rules": [{"port": [53], "action": "hijack-dns"}, {"port": [%d], "action": "reject"}]}
		}`, dnsPort, port, reject))
	}
	if err := c.Start(config(1)); err != nil {
		t.Fatalf("start: %v", err)
	}
	_, echoPort, _ := net.SplitHostPort(tcpEchoServer(t))
	stream, reader := tunnel(t, port, "203.0.113.53:53")
	defer stream.Close()
	_ = reader
	asks := func(name string) {
		t.Helper()
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
		query := new(mDNS.Msg)
		query.SetQuestion(name, mDNS.TypeA)
		conn := &mDNS.Conn{Conn: stream}
		if err := conn.WriteMsg(query); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		reply, err := conn.ReadMsg()
		if err != nil || len(reply.Answer) != 1 {
			t.Fatalf("%s: %v %v", name, reply, err)
		}
	}
	dials := func(name string) {
		t.Helper()
		conn, reader := tunnel(t, port, net.JoinHostPort(name, echoPort))
		defer conn.Close()
		echoes(t, conn, reader, name)
	}
	asks("one.test.")
	dials("one.site.test")

	box := c.GetInstance()
	for i := 2; i < 5; i++ {
		old := box.routing.current()
		if err := c.ReloadRouting(config(i)); err != nil {
			t.Fatalf("reload: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for old.scopes[partDNSTransport].Context().Err() == nil {
			if time.Now().After(deadline) {
				t.Fatal("the replaced generation was never closed")
			}
			time.Sleep(5 * time.Millisecond)
		}
		asks(fmt.Sprintf("s%d.test.", i))
		dials(fmt.Sprintf("d%d.site.test", i))
	}
}

// A DNS server that registers with an endpoint cannot be built twice, and a TUN
// inbound keeps its rule-sets: such a config is checked and left to a restart.
func TestReloadRoutingAsksForARestart(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	if err := c.Start(routingConfig(port, `[]`, `{}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	generation := c.GetInstance().routing.current()
	bound := `{"servers": [{"type": "tailscale", "tag": "r", "endpoint": "ts"}]}`
	if err := c.ReloadRouting(routingConfig(port, `[]`, bound)); !errors.Is(err, ErrRestartNeeded) {
		t.Errorf("a bound DNS server: %v", err)
	}
	if err := c.ReloadRouting(routingConfig(port, `[{"outbound": "missing"}]`, bound)); err == nil || errors.Is(err, ErrRestartNeeded) {
		t.Errorf("a config that cannot be built was left to a restart: %v", err)
	}
	if c.GetInstance().routing.current() != generation {
		t.Error("the generation was replaced")
	}
	for config, want := range map[string]bool{
		`{"inbounds": [{"type": "tun", "tag": "t", "address": "172.19.0.1/30"}]}`:                                        false,
		`{"inbounds": [{"type": "tun", "tag": "t", "address": "172.19.0.1/30", "route_address_set": ["geo"]}]}`:          true,
		`{"route": {"rules": [{"type": "logical", "mode": "or", "rules": [{"wifi_ssid": ["x"]}], "action": "reject"}]}}`: true,
		`{"dns": {"servers": [{"type": "udp", "tag": "u", "server": "1.1.1.1"}]}}`:                                       false,
	} {
		var options option.Options
		if err := options.UnmarshalJSONContext(c.ctx, []byte(config)); err != nil {
			t.Fatal(err)
		}
		if got := boundToBox(options); got != want {
			t.Errorf("%s: got %v", config, got)
		}
	}
}
