package usersession

import (
	"net"
	"testing"
)

// grpcConn behaves like a gRPC transport connection on the server: Close is a
// no-op, and the request is only over once the close handler has been called.
type grpcConn struct {
	net.Conn
}

func (c *grpcConn) Close() error {
	return nil
}

// Removing a user closes the connection that was tracked for it. When that
// connection came from a transport, the transport's request must end with it.
func TestTransportConnCloseEndsRequest(t *testing.T) {
	ended := 0
	conn, onClose := TransportConn(&grpcConn{}, func(error) { ended++ })

	registry := NewRegistry()
	registry.Track("10.0.0.1:1000", conn)
	registry.Bind("alice", "10.0.0.1:1000")
	if cut := registry.CloseUsers(map[string]struct{}{}); cut != 1 {
		t.Fatalf("expected 1 session cut, got %d", cut)
	}
	if ended != 1 {
		t.Fatalf("expected the request to end once, ended %d times", ended)
	}

	// The router calls the handler too when the connection is finished, and
	// Close is called more than once on the ordinary path.
	onClose(nil)
	_ = conn.Close()
	if ended != 1 {
		t.Fatalf("expected the close handler to run once, ran %d times", ended)
	}
}

// Without a handler there is nothing to tie: the transport's connection ends
// when it is closed and must come back unwrapped.
func TestTransportConnWithoutHandler(t *testing.T) {
	raw := &grpcConn{}
	conn, onClose := TransportConn(raw, nil)
	if conn != net.Conn(raw) || onClose != nil {
		t.Fatal("expected the connection to be passed on as it is")
	}
}
