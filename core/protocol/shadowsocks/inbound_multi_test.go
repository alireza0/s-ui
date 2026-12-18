package shadowsocks

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const testMethod = "2022-blake3-aes-128-gcm"

func testKey() string {
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	return base64.StdEncoding.EncodeToString(key)
}

// testRouter stands in for the router behind the inbound. Like the real one it
// holds on until its connection is closed; the user is then sent on left.
type testRouter struct {
	adapter.Router
	routed chan struct{}
	left   chan string
}

func (r *testRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	r.routed <- struct{}{}
	_, err := io.Copy(io.Discard, conn)
	r.left <- metadata.User
	return err
}

func (r *testRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	r.routed <- struct{}{}
	for {
		buffer := buf.NewPacket()
		_, err := conn.ReadPacket(buffer)
		buffer.Release()
		if err != nil {
			r.left <- metadata.User
			return err
		}
	}
}

func newTestMultiInbound(t *testing.T, serverKey string, managed bool) (*MultiInbound, *testRouter) {
	t.Helper()
	router := &testRouter{routed: make(chan struct{}, 16), left: make(chan string, 16)}
	created, err := NewInbound(context.Background(), router, log.NewNOPFactory().NewLogger("test"), "ss",
		option.ShadowsocksInboundOptions{Method: testMethod, Password: serverKey, Managed: managed})
	if err != nil {
		t.Fatal(err)
	}
	return created.(*MultiInbound), router
}

// ended reports whether the inbound lets go of a connection before wait is over.
func ended(done chan struct{}, wait time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(wait):
		return false
	}
}

// UpdateUsers is all an SSM API service calls when it changes the users of a
// managed inbound. The call itself must therefore close whatever a user has
// open once they are deleted or given another key. A plain connection and a
// multiplex carrier are the same thing at this level: one TCP connection.
func TestManagedUpdateUsersCutsRemoved(t *testing.T) {
	serverKey, aliceKey, bobKey, carolKey := testKey(), testKey(), testKey(), testKey()
	inbound, router := newTestMultiInbound(t, serverKey, true)
	update := func(users []string, keys []string) {
		t.Helper()
		if err := inbound.UpdateUsers(users, keys); err != nil {
			t.Fatal(err)
		}
	}
	// connect opens a connection authenticated with key. The channel it
	// returns is closed when the inbound has finished with that connection.
	connect := func(key string) chan struct{} {
		t.Helper()
		serverConn, clientConn := net.Pipe()
		t.Cleanup(func() { clientConn.Close() })
		done := make(chan struct{})
		go func() {
			inbound.NewConnection(context.Background(), serverConn, adapter.InboundContext{Source: M.ParseSocksaddr("192.0.2.1:1000")}, nil)
			close(done)
		}()
		client, err := shadowaead_2022.NewWithPassword(testMethod, serverKey+":"+key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = client.DialConn(clientConn, M.ParseSocksaddr("example.org:443")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-router.routed:
		case <-time.After(5 * time.Second):
			t.Fatal("connection not routed")
		}
		return done
	}

	update([]string{"alice", "bob", "carol"}, []string{aliceKey, bobKey, carolKey})
	alice, bob, carol := connect(aliceKey), connect(bobKey), connect(carolKey)

	// The next list drops alice, re-keys carol and adds dave; bob and carol
	// also move to another position in it.
	newCarolKey := testKey()
	update([]string{"bob", "carol", "dave"}, []string{bobKey, newCarolKey, testKey()})
	if !ended(alice, 5*time.Second) {
		t.Fatal("the connection of a deleted user stays open")
	}
	if !ended(carol, 5*time.Second) {
		t.Fatal("a connection made with a replaced key stays open")
	}
	if ended(bob, 300*time.Millisecond) {
		t.Fatal("the connection of a user who was not changed was closed")
	}

	carol = connect(newCarolKey)
	update([]string{"bob", "carol"}, []string{bobKey, newCarolKey})
	if ended(carol, 300*time.Millisecond) || ended(bob, 0) {
		t.Fatal("removing one user closed the connection of another")
	}
}

// UDP needs the same. Packets from a deleted user are refused anyway, but the
// association would stay open and keep passing the remote's replies to them.
func TestManagedUpdateUsersCutsRemovedPackets(t *testing.T) {
	serverKey, aliceKey, bobKey := testKey(), testKey(), testKey()
	inbound, router := newTestMultiInbound(t, serverKey, true)
	if err := inbound.UpdateUsers([]string{"alice", "bob"}, []string{aliceKey, bobKey}); err != nil {
		t.Fatal(err)
	}
	// send lets a client with that key encrypt a single packet and feeds the
	// result to the inbound as if it had arrived from source.
	send := func(key string, source string) {
		t.Helper()
		client, err := shadowaead_2022.NewWithPassword(testMethod, serverKey+":"+key, nil)
		if err != nil {
			t.Fatal(err)
		}
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		go client.DialPacketConn(clientConn).WriteTo([]byte("ping"), M.ParseSocksaddr("192.0.2.2:443").UDPAddr())
		packet := make([]byte, 1500)
		n, err := serverConn.Read(packet)
		if err != nil {
			t.Fatal(err)
		}
		inbound.NewPacket(buf.As(packet[:n]), M.ParseSocksaddr(source))
		select {
		case <-router.routed:
		case <-time.After(5 * time.Second):
			t.Fatal("packet connection not routed")
		}
	}
	send(aliceKey, "192.0.2.1:1000")
	send(bobKey, "192.0.2.1:1001")

	if err := inbound.UpdateUsers([]string{"bob"}, []string{bobKey}); err != nil {
		t.Fatal(err)
	}
	select {
	case user := <-router.left:
		if user != "alice" {
			t.Fatalf("the packet connection of %s was closed, who was not changed", user)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the packet connection of a deleted user stays open")
	}
	select {
	case user := <-router.left:
		t.Fatalf("the packet connection of %s was closed, who was not changed", user)
	case <-time.After(300 * time.Millisecond):
	}
}

// The service identifies the user from the start of the request header and
// reads the remainder afterwards. If the user is deleted between the two, the
// login must fail once the remainder is there.
func TestManagedUpdateUsersDuringHandshake(t *testing.T) {
	serverKey, aliceKey, bobKey := testKey(), testKey(), testKey()
	inbound, router := newTestMultiInbound(t, serverKey, true)
	if err := inbound.UpdateUsers([]string{"alice", "bob"}, []string{aliceKey, bobKey}); err != nil {
		t.Fatal(err)
	}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	held := &heldConn{Conn: serverConn, holding: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		inbound.NewConnection(context.Background(), held, adapter.InboundContext{Source: M.ParseSocksaddr("192.0.2.1:1000")}, nil)
		close(done)
	}()
	client, err := shadowaead_2022.NewWithPassword(testMethod, serverKey+":"+aliceKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	// On a pipe DialConn blocks until the entire request header is consumed.
	go client.DialConn(clientConn, M.ParseSocksaddr("example.org:443"))
	select {
	case <-held.holding:
	case <-time.After(5 * time.Second):
		t.Fatal("the request header was not read in two parts")
	}
	if err = inbound.UpdateUsers([]string{"bob"}, []string{bobKey}); err != nil {
		t.Fatal(err)
	}
	close(held.release)
	select {
	case <-done:
	case <-router.routed:
		t.Fatal("a user deleted during the handshake was let in")
	case <-time.After(5 * time.Second):
		t.Fatal("connection neither routed nor closed")
	}
}

// heldConn stops the service at its second read, which is the one that follows
// the header part identifying the user, and keeps it there until released.
type heldConn struct {
	net.Conn
	reads   int
	holding chan struct{}
	release chan struct{}
}

func (c *heldConn) Read(p []byte) (int, error) {
	c.reads++
	if c.reads == 2 {
		close(c.holding)
		<-c.release
	}
	return c.Conn.Read(p)
}
