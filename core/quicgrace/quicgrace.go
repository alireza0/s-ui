// Package quicgrace gives the panel a handle on the QUIC sessions of an
// inbound, which sing-quic otherwise keeps to itself.
//
// sing-quic's services listen through a single-use quic-go Transport, and
// closing it "abruptly terminates all existing connections, without sending a
// CONNECTION_CLOSE to the peers" (quic-go's own words). Each listener also has
// a fresh random stateless-reset key, so the listener that replaces it cannot
// reset the old connections either. A client therefore learns that the server
// is gone only from its idle timeout -- 30 seconds for hysteria -- every time
// the inbound is rebuilt or the core restarts (#1278).
//
// The same missing handle is why a QUIC session could only be muted, never
// closed, when its user was disconnected or removed (#1271).
//
// sing-quic hands listening to the TLS config when it implements its exported
// ServerConfig interface. Wrap returns such a config: it listens exactly as
// sing-quic would and keeps the connections it accepts. Closing the listener
// sends each of them a CONNECTION_CLOSE first, so clients reconnect at once,
// and Sessions closes one client's session on demand. No upstream code is
// copied or reached into.
package quicgrace

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"sync"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
	qtls "github.com/sagernet/sing-quic"
	M "github.com/sagernet/sing/common/metadata"
	aTLS "github.com/sagernet/sing/common/tls"
)

// Options mirror the sing-quic ListenOptions a service would have passed; the
// ServerConfig hook does not carry them, so the inbound states them here.
// Obfuscation (hysteria2 salamander/gecko, hysteria xplus) and realm's packet
// filter are not here: sing-quic's services apply both as PacketConn wrappers
// before the hook is called, so the conn Listen receives is already wrapped
// and nothing is lost. Before sing-box 1.14.7 they were transport options the
// hook had to mirror, or an obfs inbound spoke plain QUIC (#1372).
type Options struct {
	DisableVersionNegotiationPackets bool
	StatelessReset                   bool
	// Sessions, when set, records every accepted connection so the session
	// of a single client can be closed.
	Sessions *Sessions
}

// Wrap returns config with QUIC listening taken over. Everything else is
// config's own.
func Wrap(config aTLS.ServerConfig, options Options) aTLS.ServerConfig {
	if config == nil {
		return nil
	}
	return &serverConfig{ServerConfig: config, options: options}
}

type serverConfig struct {
	aTLS.ServerConfig
	options Options
}

var _ qtls.ServerConfig = (*serverConfig)(nil)

func (c *serverConfig) ConfigureHTTP3() {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		inner.ConfigureHTTP3()
		return
	}
	if std, err := c.STDConfig(); err == nil {
		http3.ConfigureTLSConfig(std)
	}
}

func (c *serverConfig) Listen(conn net.PacketConn, config *quic.Config) (qtls.Listener, error) {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		listener, err := inner.Listen(conn, config)
		if err != nil {
			return nil, err
		}
		return c.track(listener), nil
	}
	transport, std, err := c.transport(conn)
	if err != nil {
		return nil, err
	}
	listener, err := transport.Listen(std, config)
	if err != nil {
		return nil, qtls.WrapError(err)
	}
	return c.track(listener), nil
}

func (c *serverConfig) ListenEarly(conn net.PacketConn, config *quic.Config) (qtls.EarlyListener, error) {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		listener, err := inner.ListenEarly(conn, config)
		if err != nil {
			return nil, err
		}
		return c.track(listener), nil
	}
	transport, std, err := c.transport(conn)
	if err != nil {
		return nil, err
	}
	listener, err := transport.ListenEarly(std, config)
	if err != nil {
		return nil, qtls.WrapError(err)
	}
	return c.track(listener), nil
}

// transport is the one sing-quic's ListenWithOptions builds.
func (c *serverConfig) transport(conn net.PacketConn) (*quic.Transport, *tls.Config, error) {
	std, err := c.STDConfig()
	if err != nil {
		return nil, nil, err
	}
	transport := &quic.Transport{
		Conn:                             conn,
		DisableVersionNegotiationPackets: c.options.DisableVersionNegotiationPackets,
	}
	transport.SetSingleUse(true)
	if c.options.StatelessReset {
		var key quic.StatelessResetKey
		if _, err := rand.Read(key[:]); err != nil {
			return nil, nil, err
		}
		transport.StatelessResetKey = &key
	}
	return transport, std, nil
}

func (c *serverConfig) track(inner acceptor) *listener {
	return &listener{acceptor: inner, sessions: c.options.Sessions, conns: make(map[*quic.Conn]struct{})}
}

type acceptor interface {
	Accept(ctx context.Context) (*quic.Conn, error)
	Close() error
	Addr() net.Addr
}

// listener remembers what it accepted until it is closed or the connection
// ends on its own.
type listener struct {
	acceptor
	sessions *Sessions
	mu       sync.Mutex
	conns    map[*quic.Conn]struct{}
	closed   bool
}

func (l *listener) Accept(ctx context.Context) (*quic.Conn, error) {
	conn, err := l.acceptor.Accept(ctx)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = conn.CloseWithError(0, "")
		return nil, quic.ErrServerClosed
	}
	l.conns[conn] = struct{}{}
	l.mu.Unlock()
	key := l.sessions.add(conn)
	go func() {
		<-conn.Context().Done()
		l.mu.Lock()
		delete(l.conns, conn)
		l.mu.Unlock()
		l.sessions.remove(key)
	}()
	return conn, nil
}

// Close sends every accepted connection a CONNECTION_CLOSE (application error
// 0, no reason: nothing for a prober to read), then closes the listener and,
// with it, the transport.
func (l *listener) Close() error {
	l.mu.Lock()
	l.closed = true
	conns := make([]*quic.Conn, 0, len(l.conns))
	for conn := range l.conns {
		conns = append(conns, conn)
	}
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Go(func() { _ = conn.CloseWithError(0, "") })
	}
	wg.Wait()
	return l.acceptor.Close()
}

// Sessions holds the live QUIC connections of one inbound, across every
// listener it opens. Every connection gets a key that no other one of the
// inbound ever has.
type Sessions struct {
	mu    sync.Mutex
	last  uint64
	conns map[string]*quic.Conn
}

func NewSessions() *Sessions {
	return &Sessions{conns: make(map[string]*quic.Conn)}
}

func (s *Sessions) add(conn *quic.Conn) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	key := strconv.FormatUint(s.last, 10)
	s.conns[key] = conn
	return key
}

func (s *Sessions) remove(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.conns, key)
	s.mu.Unlock()
}

// Lookup resolves source, the client address sing-quic hands the inbound with
// each stream, to the session that is there right now. It returns the key the
// session goes by in the inbound's usersession.Registry and a closer for it.
// Key and closer belong to the connection, not to the address, because the
// address does not last: the server takes a client's new address from any
// packet it can decrypt, and a hysteria2 client with port hopping changes
// port every few seconds. The registry used to go by the address, and only
// heard of a new one with the next stream. A session that had moved since its
// last stream was therefore missed when its user was removed, and kept being
// served from its new port.
//
// found is false when there is no session at source, or more than one. Such a
// stream cannot be attributed to a session that could be cut later, so the
// inbound must refuse it.
func (s *Sessions) Lookup(source M.Socksaddr) (key string, closer io.Closer, found bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, conn := range s.conns {
		if M.SocksaddrFromNet(conn.RemoteAddr()).Unwrap() != source {
			continue
		}
		if found {
			return "", nil, false
		}
		key, found = id, true
	}
	if !found {
		return "", nil, false
	}
	return key, &sessionCloser{sessions: s, key: key}, true
}

// sessionCloser closes a single session by its key, whatever address its
// client has reached meanwhile. It reports usersession.ErrNotClosed when the
// session has already ended.
type sessionCloser struct {
	sessions *Sessions
	key      string
}

var _ usersession.Session = (*sessionCloser)(nil)

func (c *sessionCloser) find() *quic.Conn {
	c.sessions.mu.Lock()
	defer c.sessions.mu.Unlock()
	return c.sessions.conns[c.key]
}

func (c *sessionCloser) Close() error {
	conn := c.find()
	if conn == nil {
		return usersession.ErrNotClosed
	}
	return conn.CloseWithError(0, "")
}

// Alive reports whether the session is still connected. A QUIC session ends
// without the inbound hearing of it, so nothing untracks its key; the registry
// asks here instead, and keeps the key while the answer is yes, whenever the
// session last opened a connection.
func (c *sessionCloser) Alive() bool {
	return c.find() != nil
}
