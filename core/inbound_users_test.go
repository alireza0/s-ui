package core

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-snell/snellv6"
)

const snellTestPSK = "0123456789abcdefghijklmnopqrstuv"

// heldConn passes the snell UDP request on and stops the first datagram until
// release is closed. The client sends the request, waits for the server's
// reply and writes the datagram after that, so once held is closed the server
// has authenticated the request.
type heldConn struct {
	net.Conn
	writes  int
	held    chan struct{}
	release chan struct{}
}

func (c *heldConn) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == 2 {
		close(c.held)
		<-c.release
	}
	return c.Conn.Write(p)
}

// holdSnellRequest opens a UDP request with userKey and stops short of its
// first datagram. Calling the returned function lets the datagram go and tells
// whether the echo came back.
func holdSnellRequest(t *testing.T, port int, userKey string, echo net.Addr) func() bool {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	client, err := snellv6.NewClient(snellv6.ClientOptions{PSK: []byte(snellTestPSK), UserKey: []byte(userKey)})
	if err != nil {
		t.Fatal(err)
	}
	held := &heldConn{Conn: conn, held: make(chan struct{}), release: make(chan struct{})}
	tunnel, err := client.DialPacketConn(held)
	if err != nil {
		t.Fatal(err)
	}
	echoed := make(chan bool, 1)
	go func() {
		_, err := tunnel.WriteTo([]byte("ping"), echo)
		if err == nil {
			_, _, err = tunnel.ReadFrom(make([]byte, 16))
		}
		echoed <- err == nil
	}()
	select {
	case <-held.held:
	case served := <-echoed:
		t.Fatalf("request with %s was not held, echoed: %v", userKey, served)
	}
	return func() bool {
		close(held.release)
		return <-echoed
	}
}

func snellSessionUsers(c *Core) []string {
	users := []string{}
	for _, session := range c.GetInstance().SessionTracker().Sessions() {
		users = append(users, session.User)
	}
	return users
}

// The snell service authenticates a UDP request when it arrives but hands it
// over for routing only with the first datagram, and the client decides when
// that is. The inbound used to know the user as an index into the user list and
// resolved it at routing time, so a request held across a removal was served as
// whichever user had moved to that index, on that user's account. A held
// request has to remain the user it authenticated as, and be refused when that
// user is no longer on the inbound.
func TestSnellHeldRequestKeepsItsUser(t *testing.T) {
	echo, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	go func() {
		packet := make([]byte, 1500)
		for {
			n, addr, err := echo.ReadFrom(packet)
			if err != nil {
				return
			}
			_, _ = echo.WriteTo(packet[:n], addr)
		}
	}()

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	port := freePort(t)
	inbound := func(users string) []byte {
		return []byte(fmt.Sprintf(`{"type":"snell","tag":"snell-in","listen":"127.0.0.1","listen_port":%d,"version":6,"psk":"%s","users":[%s]}`,
			port, snellTestPSK, users))
	}
	const (
		alice = `{"name":"alice","userkey":"key-of-alice"}`
		bob   = `{"name":"bob","userkey":"key-of-bob"}`
		carol = `{"name":"carol","userkey":"key-of-carol"}`
	)
	if err := c.AddInbound(inbound(alice + "," + bob + "," + carol)); err != nil {
		t.Fatalf("add inbound: %v", err)
	}

	releaseAlice := holdSnellRequest(t, port, "key-of-alice", echo.LocalAddr())
	releaseBob := holdSnellRequest(t, port, "key-of-bob", echo.LocalAddr())

	// Without alice, bob takes over her index and carol takes over bob's.
	handled, err := c.UpdateInboundUsers(inbound(bob + "," + carol))
	if err != nil || !handled {
		t.Fatalf("update users: handled %v, %v", handled, err)
	}

	if releaseAlice() {
		t.Error("the held request of a removed user was served")
	}
	if users := snellSessionUsers(c); len(users) != 0 {
		t.Errorf("the held request of a removed user was routed as %v", users)
	}
	if !releaseBob() {
		t.Error("the held request of a user who is still enabled was refused")
	}
	if users := snellSessionUsers(c); len(users) != 1 || users[0] != "bob" {
		t.Errorf("sessions belong to %v, want [bob]", users)
	}
}
