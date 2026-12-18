package core

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// dialedProbe stands for the panel: a listener on this host that answers every
// request with what Dialed says of the connection it arrived on, followed by
// the two ends of that connection.
type dialedProbe struct {
	*httptest.Server
}

func newDialedProbe(t *testing.T) *dialedProbe {
	t.Helper()
	probe := &dialedProbe{httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local := r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
		fmt.Fprintln(w, Dialed(r.RemoteAddr, local), r.RemoteAddr, local)
	}))}
	t.Cleanup(probe.Close)
	return probe
}

// ask sends a single request, by way of the proxy if one is given.
func (p *dialedProbe) ask(t *testing.T, proxy *url.URL) (dialed bool, peer, local string) {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	if proxy != nil {
		transport.Proxy = http.ProxyURL(proxy)
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Get(p.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := fmt.Fscan(resp.Body, &dialed, &peer, &local); err != nil {
		t.Fatal(err)
	}
	return
}

func startCoreWithMixedInbound(t *testing.T, outbounds string) *url.URL {
	t.Helper()
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	config := fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}],"outbounds":[%s]}`, port, outbounds)
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start: %v", err)
	}
	return &url.URL{Scheme: "socks5", Host: fmt.Sprint("127.0.0.1:", port)}
}

// A proxy client who asks an inbound for an address of this host arrives at
// the listener there from this host, as everything else running on it does.
// The panel took such a peer for its reverse proxy and believed the
// X-Forwarded-For it sent. Dialed lets a listener tell the core from the rest.
func TestDialedTellsTheCoreFromOtherLocalPeers(t *testing.T) {
	testCases := []struct {
		name      string
		outbounds string
	}{
		{"the implicit direct outbound", ``},
		{"a direct outbound", `{"type":"direct","tag":"direct"}`},
		// TrackConn gets this connection before it has an address: it is
		// only made with the first write.
		{"tcp_fast_open", `{"type":"direct","tag":"direct","tcp_fast_open":true}`},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := startCoreWithMixedInbound(t, tc.outbounds)
			probe := newDialedProbe(t)

			if dialed, _, _ := probe.ask(t, inbound); !dialed {
				t.Error("a connection through the inbound is not taken for the core's")
			}
			if dialed, _, _ := probe.ask(t, nil); dialed {
				t.Error("a connection that did not come from the core is taken for the core's")
			}
		})
	}
}

// A client may be gone, and the core's connection with it, before the listener
// gets to the request: sending and resetting at once made the panel believe
// every forged address again. So a closed connection is remembered for a
// while, but not for ever.
func TestDialedRemembersAClosedConnection(t *testing.T) {
	inbound := startCoreWithMixedInbound(t, ``)
	probe := newDialedProbe(t)
	_, peer, local := probe.ask(t, inbound)

	want := connEnds{local: parseEnd(peer), remote: parseEnd(local)}
	open := func() bool {
		dialed.access.Lock()
		defer dialed.access.Unlock()
		for conn := range dialed.open {
			if conn.ends() == want {
				return true
			}
		}
		return false
	}
	for deadline := time.Now().Add(5 * time.Second); open(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the core did not close the connection it dialed")
		}
	}
	if !Dialed(peer, local) {
		t.Fatal("the connection was forgotten as soon as the core closed it")
	}
	// With the ends exchanged it would be a different connection.
	if Dialed(local, peer) {
		t.Error("a connection to the core's end is taken for the core's")
	}

	dialed.access.Lock()
	dialed.closed[want] = time.Now().Add(-2 * dialedLinger)
	dialed.access.Unlock()
	if Dialed(peer, local) {
		t.Error("a connection closed long ago is still taken for the core's")
	}

	dialed.access.Lock()
	dialed.lastSweep = time.Time{}
	sweepDialedLocked(time.Now())
	_, left := dialed.closed[want]
	dialed.access.Unlock()
	if left {
		t.Error("a connection closed long ago is still in the record after a sweep")
	}
}

func TestDialedRejectsWhatIsNotAnAddress(t *testing.T) {
	for _, address := range []string{"", "127.0.0.1", "localhost:80", "@", "/run/panel.sock"} {
		if Dialed(address, "127.0.0.1:2095") || Dialed("127.0.0.1:40000", address) {
			t.Errorf("Dialed is true for %q", address)
		}
	}
}
