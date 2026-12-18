package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

func trustProxies(t *testing.T, engine *gin.Engine, value string) {
	t.Helper()
	nets, err := service.ParseTrustedProxies(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetTrustedProxies(engine, nets); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { trustedProxyNets.Store(nil) })
}

func postLogin(t *testing.T, engine *gin.Engine, remoteAddr, xff, pass string) Msg {
	t.Helper()
	form := url.Values{"user": {"admin"}, "pass": {pass}}
	req := httptest.NewRequest(http.MethodPost, "http://panel.test/api/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://panel.test")
	req.RemoteAddr = remoteAddr
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	var msg Msg
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("login answer %q: %v", rec.Body.String(), err)
	}
	return msg
}

// A peer on a private address used to be believed about X-Forwarded-For, so a
// new address in every attempt kept the login limiter from ever locking it out.
func TestLoginLockoutHoldsAgainstForwardedForFromUntrustedPeer(t *testing.T) {
	engine := loginEngine(t)
	trustProxies(t, engine, service.DefaultTrustedProxies)

	for i := 1; i <= 10; i++ {
		msg := postLogin(t, engine, "10.77.0.3:40000", fmt.Sprintf("203.0.113.%d", i), "wrong")
		if msg.Success {
			t.Fatal("a wrong password logged in")
		}
		if !strings.Contains(msg.Msg, "10.77.0.3") {
			t.Fatalf("attempt %d was counted against %q, not the peer", i, msg.Msg)
		}
	}
	msg := postLogin(t, engine, "10.77.0.3:40000", "203.0.113.99", "admin")
	if msg.Success || !strings.Contains(msg.Msg, "too many failed attempts") {
		t.Fatalf("the correct password got through after 10 failures: %+v", msg)
	}
}

// A proxy the operator named is still believed, so each client behind it is
// counted on its own and one cannot lock the others out.
func TestNamedProxyForwardsTheClientAddress(t *testing.T) {
	engine := loginEngine(t)
	trustProxies(t, engine, "127.0.0.1, 10.78.0.0/16")

	for i := 0; i < 10; i++ {
		postLogin(t, engine, "10.78.0.5:40000", "198.51.100.7", "wrong")
	}
	msg := postLogin(t, engine, "10.78.0.5:40000", "198.51.100.8", "admin")
	if !msg.Success {
		t.Fatalf("a client behind the proxy was locked out by another one: %+v", msg)
	}

	msg = postLogin(t, engine, "10.78.0.5:40000", "198.51.100.7", "admin")
	if msg.Success || !strings.Contains(msg.Msg, "too many failed attempts") {
		t.Fatalf("the failing client behind the proxy was not locked out: %+v", msg)
	}
}

func TestEmptyTrustedProxiesBelievesNoOne(t *testing.T) {
	engine := gin.New()
	trustProxies(t, engine, "")
	var got string
	engine.GET("/", func(c *gin.Context) { got = getRemoteIp(c) })

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	engine.ServeHTTP(httptest.NewRecorder(), req)
	if got != "127.0.0.1" {
		t.Errorf("client address = %q, want the peer", got)
	}
}

// A proxy client who asks an inbound for 127.0.0.1:<panel port> makes the core
// connect to the panel from this host. The panel took that peer for a reverse
// proxy on loopback and believed its X-Forwarded-For, which let the client pick
// the address the login limiter counted against: a new one with every guess,
// or the operator's, to lock them out. A real proxy on loopback is still
// believed.
func TestForwardedForIsNotBelievedFromTheCore(t *testing.T) {
	engine := loginEngine(t)
	trustProxies(t, engine, service.DefaultTrustedProxies)
	panel := httptest.NewServer(engine)
	defer panel.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inbound := l.Addr().String()
	l.Close()
	_, port, _ := net.SplitHostPort(inbound)
	c := core.NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	config := `{"log":{"level":"error"},"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":` + port + `}]}`
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}

	// The limiter lives longer than a test: begin with a clean count and leave one behind.
	const forged = "198.51.100.66"
	forget := func() {
		service.NoteLoginSuccess(forged)
		service.NoteLoginSuccess("127.0.0.1")
	}
	forget()
	t.Cleanup(forget)
	login := func(transport *http.Transport) string {
		t.Helper()
		form := url.Values{"user": {"admin"}, "pass": {"wrong"}}
		req, err := http.NewRequest(http.MethodPost, panel.URL+"/api/login", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("X-Forwarded-For", forged)
		resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var msg Msg
		if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
			t.Fatal(err)
		}
		return msg.Msg
	}

	throughInbound := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: inbound})}
	if msg := login(throughInbound); strings.Contains(msg, forged) || !strings.Contains(msg, "127.0.0.1") {
		t.Errorf("a login through the inbound was counted against %q, not the peer", msg)
	}
	if msg := login(&http.Transport{}); !strings.Contains(msg, forged) {
		t.Errorf("a login through a proxy on loopback was counted against %q, not the forwarded address", msg)
	}
}
