package snell

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-snell/snellv6"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const testPSK = "0123456789abcdef"

// testRouter passes each routed connection to the test and dials nothing.
type testRouter struct {
	adapter.Router
	routed chan routedConn
}

type routedConn struct {
	net.Conn
	user string
}

func (r *testRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.routed <- routedConn{conn, metadata.User}
}

// openRequest starts an inbound, connects to it as the user with userKey and
// returns both ends of a request that was already answered, which makes its
// connection one the server reuses. The inbound is removed by closing the scope.
func openRequest(t *testing.T, userKey string) (*Inbound, *adapter.Scope, net.Conn, routedConn) {
	t.Helper()
	router := &testRouter{routed: make(chan routedConn, 1)}
	logger := log.NewNOPFactory().Logger()
	listen := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	created, err := NewInbound(t.Context(), router, logger, "snell-in", option.SnellInboundOptions{
		Version: 6,
		AbstractSnellInboundOptions: option.AbstractSnellInboundOptions{
			ListenOptions: option.ListenOptions{Listen: &listen},
			PSK:           testPSK,
			Users: []option.SnellUser{
				{Name: "alice", UserKey: "alice-key"},
				{Name: "bob", UserKey: "bob-key"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	inbound := created.(*Inbound)
	scope := adapter.NewScope(t.Context(), logger)
	t.Cleanup(func() { scope.Close() })
	if err = inbound.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatal(err)
	}

	client, err := snellv6.NewClient(snellv6.ClientOptions{
		PSK:     []byte(testPSK),
		UserKey: []byte(userKey),
		Dialer:  N.SystemDialer,
		Server:  M.SocksaddrFromNet(inbound.listener.TCPListener().Addr()),
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := client.DialContext(t.Context(), M.ParseSocksaddr("example.com:80"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	var routed routedConn
	select {
	case routed = <-router.routed:
	case <-time.After(5 * time.Second):
		t.Fatal("request was not routed")
	}
	buffer := make([]byte, 4)
	if _, err = io.ReadFull(routed, buffer); err != nil {
		t.Fatal(err)
	}
	if _, err = routed.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(conn, buffer); err != nil {
		t.Fatal(err)
	}
	return inbound, scope, conn, routed
}

// uploads reports whether bytes the client writes still arrive at the server.
func uploads(t *testing.T, conn net.Conn, routed routedConn) bool {
	t.Helper()
	_, _ = conn.Write([]byte("more"))
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(routed, make([]byte, 4))
		read <- err
	}()
	select {
	case err := <-read:
		return err == nil
	case <-time.After(5 * time.Second):
		t.Fatal("upload neither arrived nor failed")
		return false
	}
}

// The session tracker can do no more than close the routed connection, and on
// a reused connection that ends the response only. It takes the inbound to cut
// the upload.
func TestCloseUserSessionsCutsUpload(t *testing.T) {
	inbound, _, conn, routed := openRequest(t, "alice-key")
	if routed.user != "alice" {
		t.Fatalf("expected the request to be alice's, got %q", routed.user)
	}
	if cut := inbound.CloseUserSessions(map[string]struct{}{"alice": {}, "bob": {}}); cut != 0 {
		t.Fatalf("expected no connection cut while alice is enabled, got %d", cut)
	}
	if !uploads(t, conn, routed) {
		t.Fatal("expected an enabled user to keep uploading")
	}

	routed.Close()
	if !uploads(t, conn, routed) {
		t.Fatal("expected closing the routed connection to leave the upload running")
	}
	if cut := inbound.CloseUserSessions(map[string]struct{}{"bob": {}}); cut != 1 {
		t.Fatalf("expected 1 connection cut, got %d", cut)
	}
	if uploads(t, conn, routed) {
		t.Fatal("expected alice's upload to stop")
	}
}

func TestKickUserSessionsCutsUpload(t *testing.T) {
	inbound, _, conn, routed := openRequest(t, "alice-key")
	if kicked := inbound.KickUserSessions("bob"); kicked != 0 {
		t.Fatalf("expected nothing of bob's to kick, got %d", kicked)
	}
	if kicked := inbound.KickUserSessions(""); kicked != 0 {
		t.Fatalf("expected nothing to kick without a user, got %d", kicked)
	}
	if !uploads(t, conn, routed) {
		t.Fatal("expected alice to keep uploading when bob is kicked")
	}

	routed.Close()
	if kicked := inbound.KickUserSessions("alice"); kicked != 1 {
		t.Fatalf("expected 1 connection kicked, got %d", kicked)
	}
	if uploads(t, conn, routed) {
		t.Fatal("expected alice's upload to stop")
	}
}

// An inbound that was removed must stop serving the connections it still holds.
// The same path cuts a user when the inbound is rebuilt rather than updated.
func TestRemovedInboundCutsUpload(t *testing.T) {
	_, scope, conn, routed := openRequest(t, "alice-key")
	routed.Close()
	if !uploads(t, conn, routed) {
		t.Fatal("expected closing the routed connection to leave the upload running")
	}
	if err := scope.Close(); err != nil {
		t.Fatal(err)
	}
	if uploads(t, conn, routed) {
		t.Fatal("expected the upload to stop with the inbound")
	}
}
