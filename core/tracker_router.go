package core

import (
	"context"
	"net"
	"sync/atomic"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
)

// sessionRouter is the router handed to the inbounds. sing-box only calls its
// connection trackers for a connection that is about to go to an outbound, so
// one that a rule answers on its own (hijack-dns) was neither charged to its
// user nor closed together with them. Here the connection enters the tracker
// before routing starts, whatever the router decides afterwards.
type sessionRouter struct {
	adapter.Router
	tracker *SessionTracker
}

// enteredSessionKey is the context key under which the entered connection
// reaches RoutedConnection and RoutedPacketConnection, so that they complete
// its session and do not open another.
type enteredSessionKey struct{}

func (r *sessionRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	ctx, conn, letIn := r.tracker.enterConnection(ctx, conn, metadata)
	if !letIn {
		conn.Close()
		return usersession.ErrRemoved
	}
	return r.Router.RouteConnection(ctx, conn, metadata)
}

func (r *sessionRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	ctx, conn, letIn := r.tracker.enterPacketConnection(ctx, conn, metadata)
	if !letIn {
		conn.Close()
		return usersession.ErrRemoved
	}
	return r.Router.RoutePacketConnection(ctx, conn, metadata)
}

func (r *sessionRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx, conn, letIn := r.tracker.enterConnection(ctx, conn, metadata)
	if !letIn {
		usersession.Reject(conn, onClose)
		return
	}
	r.Router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (r *sessionRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx, conn, letIn := r.tracker.enterPacketConnection(ctx, conn, metadata)
	if !letIn {
		usersession.Reject(conn, onClose)
		return
	}
	r.Router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

// entersBeforeRouting keeps this to connections that have a user: those are
// what a quota is charged for and what is cut when the user goes. The rest
// stays with the router's trackers as it was. A connection with a detour is
// entered too: the inbound it is passed to may have no user of its own, or a
// shared one, and the client of the first inbound would then be neither
// charged nor cut. enteredFor keeps it from being charged twice.
func entersBeforeRouting(metadata adapter.InboundContext) bool {
	return metadata.User != ""
}

// enteredFor reports whether the connection ctx belongs to came out of an
// inbound where the same user is already charged for it.
func enteredFor(ctx context.Context, user string) bool {
	switch outer := ctx.Value(enteredSessionKey{}).(type) {
	case *sessionConn:
		return outer.session.User == user
	case *sessionPacketConn:
		return outer.session.User == user
	}
	return false
}

// withoutUserCounter drops the user's aggregate, which newSession appends
// last, for a connection an outer inbound already charges to the same user.
func withoutUserCounter(ctx context.Context, user string, readCounter, writeCounter []*atomic.Int64) ([]*atomic.Int64, []*atomic.Int64) {
	if enteredFor(ctx, user) {
		return readCounter[:len(readCounter)-1], writeCounter[:len(writeCounter)-1]
	}
	return readCounter, writeCounter
}

// enterConnection returns letIn false, having entered nothing, for a user the
// inbound no longer lets in. The connection is then the caller's to refuse.
func (t *SessionTracker) enterConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) (context.Context, net.Conn, bool) {
	if !entersBeforeRouting(metadata) {
		return ctx, conn, true
	}
	session, readCounter, writeCounter := t.newSession(metadata, nil, nil, N.NetworkTCP)
	readCounter, writeCounter = withoutUserCounter(ctx, metadata.User, readCounter, writeCounter)
	tracked := &sessionConn{
		ExtendedConn: bufio.NewInt64CounterConn(conn, readCounter, writeCounter),
		tracker:      t,
		session:      session,
	}
	if !t.enter(session, tracked) {
		return ctx, conn, false
	}
	return context.WithValue(ctx, enteredSessionKey{}, tracked), tracked, true
}

func (t *SessionTracker) enterPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) (context.Context, N.PacketConn, bool) {
	if !entersBeforeRouting(metadata) {
		return ctx, conn, true
	}
	session, readCounter, writeCounter := t.newSession(metadata, nil, nil, N.NetworkUDP)
	readCounter, writeCounter = withoutUserCounter(ctx, metadata.User, readCounter, writeCounter)
	tracked := &sessionPacketConn{
		PacketConn: bufio.NewInt64CounterPacketConn(conn, readCounter, nil, writeCounter, nil),
		tracker:    t,
		session:    session,
	}
	tracked.unrouted.Store(true)
	if !t.enter(session, tracked) {
		return ctx, conn, false
	}
	return context.WithValue(ctx, enteredSessionKey{}, tracked), tracked, true
}
