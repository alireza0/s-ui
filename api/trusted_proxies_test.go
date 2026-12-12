package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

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
