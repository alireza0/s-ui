package core

import (
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/route"
	M "github.com/sagernet/sing/common/metadata"
)

var _ adapter.ConnectionManager = (*dialRecorder)(nil)

// dialedLinger is the time a connection is still remembered once the core has
// closed it. A client may send its request and reset its connection at once;
// the core then hangs up before the panel has started on the request, and a
// record that forgot on close would have nothing left to answer with.
const dialedLinger = 30 * time.Second

// connEnds identifies a TCP connection by its two ends, named from the side
// that dialed it.
type connEnds struct {
	local, remote netip.AddrPort
}

// dialed records the TCP connections the core dialed itself.
//
// Every proxy client is dialed for from this host. One who asks an inbound for
// 127.0.0.1:<panel port> therefore reaches the panel from loopback, the same
// as a reverse proxy on this host does, and the panel believed the
// X-Forwarded-For such a peer sent: a fresh address with each login attempt
// kept the login limiter below ten, and the operator's address locked the
// operator out. The address is the same for both kinds of peer, so the panel
// asks Dialed before it believes a forwarded header.
//
// The record belongs to the process, not to a Box: while a box is replaced its
// connections stay open and the next box is already starting.
var dialed = struct {
	access    sync.Mutex
	open      map[*dialedConn]struct{}
	closed    map[connEnds]time.Time
	lastSweep time.Time
}{
	open:   make(map[*dialedConn]struct{}),
	closed: make(map[connEnds]time.Time),
}

// Dialed reports whether the connection a listener on this host accepted from
// peer, at local (both "host:port"), is one the core dialed. The peer is then
// the core relaying for whichever client asked, and what the request claims
// about its origin is only that client's say-so.
func Dialed(peer, local string) bool {
	want := connEnds{local: parseEnd(peer), remote: parseEnd(local)}
	if !want.local.IsValid() || !want.remote.IsValid() {
		return false
	}
	// With tcp_fast_open the request can reach the listener before the dialer
	// has learnt its own address: the connection is made by its first write,
	// and the address is filled in once that write returns. While some
	// recorded connection still has none, it may be the one asked about, so
	// it is given a moment.
	for wait := 0; ; wait++ {
		found, unknown := dialedLookup(want)
		if found || !unknown || wait == dialedAddressWaits {
			return found
		}
		time.Sleep(dialedAddressPoll)
	}
}

const (
	dialedAddressWaits = 40
	dialedAddressPoll  = 5 * time.Millisecond
)

// dialedLookup reports whether want is a connection the core dialed, and
// whether an open one does not know its local address yet.
func dialedLookup(want connEnds) (found bool, unknown bool) {
	now := time.Now()
	dialed.access.Lock()
	defer dialed.access.Unlock()
	if closedAt, ok := dialed.closed[want]; ok && now.Sub(closedAt) <= dialedLinger {
		return true, false
	}
	// Ask each connection for its ends here rather than when it is recorded:
	// with tcp_fast_open it has none until its first write.
	for conn := range dialed.open {
		ends := conn.ends()
		if ends == want {
			return true, false
		}
		if !ends.local.IsValid() || ends.local.Port() == 0 {
			unknown = true
		}
	}
	return false, unknown
}

func parseEnd(address string) netip.AddrPort {
	end, err := netip.ParseAddrPort(address)
	if err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(end.Addr().Unmap().WithZone(""), end.Port())
}

func endOf(address net.Addr) netip.AddrPort {
	end := M.AddrPortFromNet(address)
	return netip.AddrPortFrom(end.Addr().Unmap(), end.Port())
}

// sweepDialedLocked removes the closed connections that are too old to be
// answered for, so that the record does not keep every connection the core
// has ever made.
func sweepDialedLocked(now time.Time) {
	if now.Sub(dialed.lastSweep) < dialedLinger {
		return
	}
	dialed.lastSweep = now
	for ends, closedAt := range dialed.closed {
		if now.Sub(closedAt) > dialedLinger {
			delete(dialed.closed, ends)
		}
	}
}

// dialRecorder is sing-box's connection manager that also records what comes
// through TrackConn: the core's dialers, of whichever outbound, hand the
// connections they open to it.
type dialRecorder struct {
	*route.ConnectionManager
}

func (m *dialRecorder) TrackConn(conn net.Conn) net.Conn {
	// Connected UDP sockets are handed over as well; the panel never asks about those.
	if _, isUDP := conn.LocalAddr().(*net.UDPAddr); !isUDP {
		recorded := &dialedConn{Conn: conn}
		dialed.access.Lock()
		dialed.open[recorded] = struct{}{}
		dialed.access.Unlock()
		conn = recorded
	}
	return m.ConnectionManager.TrackConn(conn)
}

type dialedConn struct {
	net.Conn
}

func (c *dialedConn) ends() connEnds {
	return connEnds{local: endOf(c.Conn.LocalAddr()), remote: endOf(c.Conn.RemoteAddr())}
}

func (c *dialedConn) Close() error {
	now := time.Now()
	dialed.access.Lock()
	if _, open := dialed.open[c]; open {
		delete(dialed.open, c)
		sweepDialedLocked(now)
		if ends := c.ends(); ends.local.IsValid() {
			dialed.closed[ends] = now
		}
	}
	dialed.access.Unlock()
	return c.Conn.Close()
}

func (c *dialedConn) Upstream() any {
	return c.Conn
}

func (c *dialedConn) ReaderReplaceable() bool {
	return true
}

func (c *dialedConn) WriterReplaceable() bool {
	return true
}
