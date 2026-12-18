package usersession

import (
	"net"

	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
)

// TransportConn joins a connection that a v2ray transport handed to an inbound
// with the close handler that was passed next to it, so that Close on the
// connection really ends it.
//
// A transport that passes a handler (gRPC, HTTP/2) holds its request open until
// that handler runs, and on the server side of gRPC Close does nothing at all.
// The session tracker and the Registry keep only the connection, never the
// handler, so a removed user's gRPC connections and multiplex sessions went on
// being served after they had been "closed".
//
// Callers must use the returned handler in place of onClose: the connection and
// the router may both run it, and it runs the original only once.
func TransportConn(conn net.Conn, onClose N.CloseHandlerFunc) (net.Conn, N.CloseHandlerFunc) {
	if onClose == nil {
		return conn, nil
	}
	onClose = N.OnceClose(onClose)
	return &transportConn{bufio.NewExtendedConn(conn), onClose}, onClose
}

type transportConn struct {
	N.ExtendedConn
	onClose N.CloseHandlerFunc
}

func (c *transportConn) Close() error {
	err := c.ExtendedConn.Close()
	c.onClose(nil)
	return err
}

func (c *transportConn) Upstream() any {
	return c.ExtendedConn
}
