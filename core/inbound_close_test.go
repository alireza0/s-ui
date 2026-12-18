package core

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// Closing an inbound closes its listener and leaves what it accepted open. A
// connection to an HTTP proxy stays open between requests and is never routed
// itself, so the session tracker cannot close it: the closed inbound kept
// authenticating each new request against the users it was created with, and
// served it. Such an inbound loses a client by being replaced, so a disabled
// client stayed connected over it, and across a restart of the core too.
func TestClosedInboundServesNoKeptConnection(t *testing.T) {
	closers := map[string]func(c *Core) error{
		// What the panel does when an inbound loses a client this way.
		"remove": func(c *Core) error {
			box := c.GetInstance()
			err := c.RemoveInbound("in")
			box.SessionTracker().CloseByInbound("in")
			return err
		},
		"stop": func(c *Core) error { return c.Stop() },
	}
	for _, inboundType := range []string{"mixed", "http"} {
		for name, closeInbound := range closers {
			t.Run(inboundType+"/"+name, func(t *testing.T) {
				web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, "proxied")
				}))
				t.Cleanup(web.Close)

				c := NewCore()
				t.Cleanup(func() { _ = c.Stop() })
				port := freePort(t)
				config := fmt.Sprintf(`{"log":{"level":"error"},
					"inbounds":[{"type":%q,"tag":"in","listen":"127.0.0.1","listen_port":%d,
						"users":[{"username":"alice","password":"secret"}]}],
					"outbounds":[{"type":"direct","tag":"direct"}]}`, inboundType, port)
				if err := c.Start([]byte(config)); err != nil {
					t.Fatalf("start: %v", err)
				}

				proxy, _ := url.Parse(fmt.Sprint("http://alice:secret@127.0.0.1:", port))
				transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
				t.Cleanup(transport.CloseIdleConnections)
				client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
				// All requests share one connection to the proxy, and each asks
				// the proxy to keep it open, the way a browser does.
				fetch := func() bool {
					request, _ := http.NewRequest(http.MethodGet, web.URL, nil)
					request.Header.Set("Proxy-Connection", "keep-alive")
					response, err := client.Do(request)
					if err != nil {
						return false
					}
					defer response.Body.Close()
					body, _ := io.ReadAll(response.Body)
					return response.StatusCode == http.StatusOK && string(body) == "proxied"
				}
				if !fetch() || !fetch() {
					t.Fatal("no service before the inbound was closed")
				}
				if err := closeInbound(c); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if fetch() {
					t.Fatal("a connection kept open to a closed inbound is still served")
				}
			})
		}
	}
}

// The connections are closed, not left open and refused: a client that keeps
// a connection whose requests all fail does not always open a new one, and a
// user who is still enabled would lose service until it did. Removing alone
// leaves them open, for a save that changed no credentials; CloseByInbound,
// which the panel calls for every other change, ends them.
func TestRemovedInboundClosesAcceptedConnections(t *testing.T) {
	certPath, keyPath := writeTestCert(t)
	preface := append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), 0, 0, 0, 4, 0, 0, 0, 0, 0)
	inbounds := map[string]struct {
		config string
		hello  []byte
		tls    bool
	}{
		// Accepted, not yet authenticated.
		"socks": {`{"type":"socks","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[{"username":"alice","password":"secret"}]}`, []byte{5, 1, 2}, false},
		// An HTTP/2 connection without TLS, the way naive serves h2c. The
		// HTTP server lets go of it once HTTP/2 takes it over.
		"naive": {`{"type":"naive","tag":"in","listen":"127.0.0.1","listen_port":%d,"network":"tcp","users":[{"username":"alice","password":"secret"}]}`, preface, false},
		// What a naive client really uses: HTTP/2 over TLS.
		"naive/tls": {`{"type":"naive","tag":"in","listen":"127.0.0.1","listen_port":%d,"network":"tcp","users":[{"username":"alice","password":"secret"}],` +
			fmt.Sprintf(`"tls":{"enabled":true,"certificate_path":%q,"key_path":%q}}`, certPath, keyPath), preface, true},
	}
	for name, inbound := range inbounds {
		t.Run(name, func(t *testing.T) {
			c := NewCore()
			t.Cleanup(func() { _ = c.Stop() })
			if err := c.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
				t.Fatalf("start: %v", err)
			}
			port := freePort(t)
			if err := c.AddInbound([]byte(fmt.Sprintf(inbound.config, port))); err != nil {
				t.Fatalf("add inbound: %v", err)
			}
			var conn net.Conn
			var err error
			if inbound.tls {
				conn, err = tls.Dial("tcp", fmt.Sprint("127.0.0.1:", port), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
			} else {
				conn, err = net.Dial("tcp", fmt.Sprint("127.0.0.1:", port))
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err = conn.Write(inbound.hello); err != nil {
				t.Fatal(err)
			}
			// The server's first answer shows the connection was taken.
			if _, err = conn.Read(make([]byte, 64)); err != nil {
				t.Fatalf("no answer: %v", err)
			}

			box := c.GetInstance()
			if err = c.RemoveInbound("in"); err != nil {
				t.Fatalf("remove: %v", err)
			}
			box.SessionTracker().CloseByInbound("in")
			buffer := make([]byte, 1024)
			for {
				if _, err = conn.Read(buffer); err != nil {
					break
				}
			}
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatal("the connection to the removed inbound is still open")
			}
		})
	}
}
