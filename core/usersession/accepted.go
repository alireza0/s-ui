package usersession

import (
	"io"
	"net"
	"sync"

	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
)

// Accepted holds the connections an inbound has accepted and not finished
// with, so that taking the inbound down ends them as well.
//
// Removing an inbound closes its listener and nothing else. What it had
// already accepted stayed with the discarded inbound object, which went on
// authenticating requests against the user list it was built with and routing
// them: a keep-alive HTTP proxy connection, a naive HTTP/2 connection, a
// multiplex carrier. A client that was disabled or deleted, whose inbound was
// rebuilt to drop it, therefore kept its access on any connection it had open.
// The session tracker cannot reach those, because it only sees the routed
// streams inside them.
//
// An inbound taken out to be replaced is retired instead: its connections
// outlive it until CloseAll, so that a save which changed nothing a client
// logged in with does not disconnect anybody.
//
// The zero value is ready to use.
type Accepted struct {
	access  sync.Mutex
	conns   map[*acceptedConn]struct{}
	closed  bool
	retired bool
}

// AcceptedHolder is implemented by the inbounds that keep an Accepted.
type AcceptedHolder interface {
	AcceptedConns() *Accepted
}

// Track registers a connection the inbound has just accepted. The returned
// connection and handler replace the originals: either one ending the
// connection takes it off the list, and the handler runs onClose only once.
// It returns ok false, having closed the connection, if the inbound is already
// down.
func (a *Accepted) Track(conn net.Conn, onClose N.CloseHandlerFunc) (net.Conn, N.CloseHandlerFunc, bool) {
	tracked := &acceptedConn{ExtendedConn: bufio.NewExtendedConn(conn), set: a}
	a.access.Lock()
	if a.closed {
		a.access.Unlock()
		Reject(conn, onClose)
		return nil, nil, false
	}
	if a.conns == nil {
		a.conns = make(map[*acceptedConn]struct{})
	}
	a.conns[tracked] = struct{}{}
	a.access.Unlock()
	return tracked, N.OnceClose(func(err error) {
		a.remove(tracked)
		if onClose != nil {
			onClose(err)
		}
	}), true
}

// Listener wraps an inbound's listener for an inbound that hands it to a
// server of its own, an HTTP server for instance, instead of taking each
// connection itself.
func (a *Accepted) Listener(listener net.Listener) net.Listener {
	return &acceptedListener{Listener: listener, set: a}
}

func (a *Accepted) remove(conn *acceptedConn) {
	a.access.Lock()
	delete(a.conns, conn)
	a.access.Unlock()
}

// Retire makes the next Close leave the connections open. It is for an
// inbound about to be removed and replaced; CloseAll ends what it still holds.
func (a *Accepted) Retire() {
	a.access.Lock()
	a.retired = true
	a.access.Unlock()
}

// Empty reports whether no connection is left on the list.
func (a *Accepted) Empty() bool {
	a.access.Lock()
	defer a.access.Unlock()
	return len(a.conns) == 0
}

// Close refuses the connections accepted from now on, and ends every one still
// on the list unless the inbound was retired. It is meant for the inbound's
// scope.
func (a *Accepted) Close() error {
	a.access.Lock()
	a.closed = true
	retired := a.retired
	a.access.Unlock()
	if !retired {
		a.CloseAll()
	}
	return nil
}

// CloseAll ends every connection still on the list. A connection whose peer
// has stopped reading is not waited for.
func (a *Accepted) CloseAll() {
	a.access.Lock()
	a.closed = true
	closers := make([]io.Closer, 0, len(a.conns))
	for conn := range a.conns {
		closers = append(closers, conn.ExtendedConn)
	}
	a.conns = nil
	a.access.Unlock()
	CloseAll(closers, nil)
}

type acceptedConn struct {
	N.ExtendedConn
	set *Accepted
}

func (c *acceptedConn) Close() error {
	c.set.remove(c)
	return c.ExtendedConn.Close()
}

func (c *acceptedConn) Upstream() any {
	return c.ExtendedConn
}

func (c *acceptedConn) ReaderReplaceable() bool {
	return true
}

func (c *acceptedConn) WriterReplaceable() bool {
	return true
}

type acceptedListener struct {
	net.Listener
	set *Accepted
}

func (l *acceptedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tracked, _, ok := l.set.Track(conn, nil)
		if ok {
			return tracked, nil
		}
	}
}
