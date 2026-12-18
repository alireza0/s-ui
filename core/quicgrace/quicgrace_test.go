package quicgrace

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/quic-go"
	sbtls "github.com/sagernet/sing-box/common/tls"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing-quic/hysteria"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
)

func serverTLS(t *testing.T) *sbtls.STDServerConfig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "quicgrace"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"quicgrace"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	config, err := sbtls.NewSTDServer(context.Background(), log.NewNOPFactory().Logger(), option.InboundTLSOptions{
		Enabled:     true,
		ALPN:        badoption.Listable[string]{"quicgrace"},
		Certificate: badoption.Listable[string]{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))},
		Key:         badoption.Listable[string]{string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))},
	})
	if err != nil {
		t.Fatal(err)
	}
	return config.(*sbtls.STDServerConfig)
}

// connect listens through listen and connects one client. It returns the
// listener and the client once the server has accepted it.
func connect(t *testing.T, listen func(net.PacketConn) (qtls.Listener, error), idle time.Duration) (qtls.Listener, *quic.Conn) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := listen(pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan struct{}, 1)
	go func() {
		if _, err := listener.Accept(context.Background()); err == nil {
			accepted <- struct{}{}
		}
	}()
	client, err := quic.DialAddr(context.Background(), pc.LocalAddr().String(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"quicgrace"}},
		&quic.Config{MaxIdleTimeout: idle})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseWithError(0, "") })
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted")
	}
	return listener, client
}

// closedWithin reports how the client learned its session ended, or nil if it
// did not within wait.
func closedWithin(client *quic.Conn, wait time.Duration) error {
	select {
	case <-client.Context().Done():
		return context.Cause(client.Context())
	case <-time.After(wait):
		return nil
	}
}

func isRemoteClose(err error) bool {
	var appErr *quic.ApplicationError
	return errors.As(err, &appErr) && appErr.Remote
}

// Through Wrap, closing the listener reaches the client as a CONNECTION_CLOSE
// at once. Without it -- sing-quic's own listen -- the client hears nothing and
// is left to its idle timeout; that half is the reason the package exists and
// is checked too, so an upstream change that fixes it shows up here.
func TestClosingTellsTheClient(t *testing.T) {
	quicConfig := &quic.Config{}

	listener, client := connect(t, func(pc net.PacketConn) (qtls.Listener, error) {
		return Wrap(serverTLS(t), Options{StatelessReset: true}).(qtls.ServerConfig).Listen(pc, quicConfig)
	}, 12*time.Second)
	_ = listener.Close()
	if err := closedWithin(client, time.Second); !isRemoteClose(err) {
		t.Fatalf("wrapped: client got %v, want a remote application close at once", err)
	}

	listener, client = connect(t, func(pc net.PacketConn) (qtls.Listener, error) {
		return qtls.ListenWithOptions(pc, serverTLS(t), quicConfig, qtls.ListenOptions{StatelessReset: true})
	}, 12*time.Second)
	_ = listener.Close()
	if err := closedWithin(client, 2*time.Second); err != nil {
		t.Logf("upstream now tells the client too (%v); quicgrace may no longer be needed", err)
	}
}

// A session closer closes the session of the client that was found at its
// address, leaves the listener serving, and reports a miss so the registry
// can mute instead.
func TestSessionCloserClosesOneClient(t *testing.T) {
	sessions := NewSessions()
	_, client := connect(t, func(pc net.PacketConn) (qtls.Listener, error) {
		return Wrap(serverTLS(t), Options{Sessions: sessions}).(qtls.ServerConfig).Listen(pc, &quic.Config{})
	}, 12*time.Second)

	if _, _, found := sessions.Lookup(M.ParseSocksaddr("127.0.0.1:1")); found {
		t.Fatal("found a session at an unknown address")
	}
	if err := closedWithin(client, 200*time.Millisecond); err != nil {
		t.Fatalf("a miss must not touch other sessions, client got %v", err)
	}

	// The client is bound to an unspecified address; the server sees loopback.
	source := M.SocksaddrFrom(M.ParseAddr("127.0.0.1"), M.SocksaddrFromNet(client.LocalAddr()).Port)
	_, closer, found := sessions.Lookup(source)
	if !found {
		t.Fatal("no session at the client's address")
	}
	if !closer.(usersession.Session).Alive() {
		t.Fatal("the client's session is not reported alive")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("closer for the client's session: %v", err)
	}
	if err := closedWithin(client, time.Second); !isRemoteClose(err) {
		t.Fatalf("client got %v, want a remote application close at once", err)
	}
	// A closed session leaves Sessions a moment later, and only then may the
	// registry forget its address.
	for deadline := time.Now().Add(time.Second); closer.(usersession.Session).Alive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("session still reported alive a second after it was closed")
		}
	}
	for deadline := time.Now().Add(5 * time.Second); !errors.Is(closer.Close(), usersession.ErrNotClosed); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("closer for a session that is gone: want ErrNotClosed")
		}
	}
}

// hopConn is a client socket that can be swapped for another while a session
// is live on it, as happens with hysteria2 port hopping or a NAT rebinding.
type hopConn struct {
	net.PacketConn
	access sync.Mutex
}

func (c *hopConn) current() net.PacketConn {
	c.access.Lock()
	defer c.access.Unlock()
	return c.PacketConn
}

func (c *hopConn) hop(t *testing.T) {
	t.Helper()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.access.Lock()
	old := c.PacketConn
	c.PacketConn = socket
	c.access.Unlock()
	_ = old.Close()
}

func (c *hopConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		socket := c.current()
		n, addr, err := socket.ReadFrom(p)
		if err == nil || socket == c.current() {
			return n, addr, err
		}
	}
}

func (c *hopConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.current().WriteTo(p, addr) }
func (c *hopConn) LocalAddr() net.Addr                          { return c.current().LocalAddr() }
func (c *hopConn) Close() error                                 { return c.current().Close() }

// serve listens with the options sing-quic's services use and accepts every
// connection that comes in.
func serve(t *testing.T, sessions *Sessions) net.Addr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := Wrap(serverTLS(t), Options{Sessions: sessions}).(qtls.ServerConfig).Listen(pc, &quic.Config{DisablePathManager: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			if _, err := listener.Accept(context.Background()); err != nil {
				return
			}
		}
	}()
	return pc.LocalAddr()
}

func dialFrom(t *testing.T, socket net.PacketConn, server net.Addr) *quic.Conn {
	t.Helper()
	transport := &quic.Transport{Conn: socket}
	t.Cleanup(func() { _ = transport.Close() })
	return dialThrough(t, transport, server)
}

func dialThrough(t *testing.T, transport *quic.Transport, server net.Addr) *quic.Conn {
	t.Helper()
	client, err := transport.Dial(context.Background(), server,
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"quicgrace"}}, &quic.Config{MaxIdleTimeout: 12 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseWithError(0, "") })
	return client
}

// lookup waits for the server to have exactly one session at the socket's
// address, which is what the inbound sees when a stream arrives from there.
func lookup(t *testing.T, sessions *Sessions, socket net.PacketConn) (string, io.Closer) {
	t.Helper()
	source := M.SocksaddrFromNet(socket.LocalAddr()).Unwrap()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if key, closer, found := sessions.Lookup(source); found {
			return key, closer
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never had one session at %s", source)
		}
	}
}

// move puts the client on a new port and has it send a packet from there, as
// a keepalive would.
func move(t *testing.T, socket *hopConn, client *quic.Conn) {
	t.Helper()
	socket.hop(t)
	stream, err := client.OpenUniStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Write([]byte("moved")); err != nil {
		t.Fatal(err)
	}
}

// A session keeps its key and its closer when the client moves to another
// address, and a second session arriving at the address it left gets a key of
// its own. The inbound looks the session up when a stream is opened and runs
// the closer when the user is removed. Both used to go by the address, so a
// session that had moved between the two was never closed.
func TestSessionKeyAndCloserFollowTheClient(t *testing.T) {
	sessions := NewSessions()
	server := serve(t, sessions)

	first, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	left := first.LocalAddr().(*net.UDPAddr)
	socket := &hopConn{PacketConn: first}
	client := dialFrom(t, socket, server)
	key, closer := lookup(t, sessions, socket)

	move(t, socket, client)
	if moved, _ := lookup(t, sessions, socket); moved != key {
		t.Fatalf("the session is %q at its new address, was %q", moved, key)
	}

	// Another session from the address the first one has left.
	second, err := net.ListenPacket("udp", left.String())
	if err != nil {
		t.Fatal(err)
	}
	other := dialFrom(t, second, server)
	otherKey, _ := lookup(t, sessions, second)
	if otherKey == key {
		t.Fatalf("two sessions share the key %q", key)
	}

	if err := closer.Close(); err != nil {
		t.Fatalf("closer for a session that has moved: %v", err)
	}
	if err := closedWithin(client, time.Second); !isRemoteClose(err) {
		t.Fatalf("client got %v, want a remote application close at once", err)
	}
	if err := closedWithin(other, 200*time.Millisecond); err != nil {
		t.Fatalf("the session now at the old address must not be touched, its client got %v", err)
	}
}

// The address a stream comes with cannot tell two sessions at that address
// apart, so Lookup finds neither of them.
func TestLookupRefusesSharedAddress(t *testing.T) {
	sessions := NewSessions()
	server := serve(t, sessions)

	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	transport := &quic.Transport{Conn: socket}
	t.Cleanup(func() { _ = transport.Close() })
	first := dialThrough(t, transport, server)
	lookup(t, sessions, socket)
	dialThrough(t, transport, server)

	source := M.SocksaddrFromNet(socket.LocalAddr()).Unwrap()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, _, found := sessions.Lookup(source); !found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("found one session at an address that two share")
		}
	}

	// Once it is alone again, the remaining session is found.
	_ = first.CloseWithError(0, "")
	lookup(t, sessions, socket)
}

// Obfuscation must survive Wrap. Before sing-box 1.14.7 sing-quic applied it as
// a transport option that a ServerConfig listening itself never saw, so an obfs
// inbound spoke plain QUIC (#1372); now the services wrap the PacketConn before
// the hook. Each case starts the real service through Wrap, as the inbounds do,
// and checks that only a client using the same obfuscation gets a handshake.
func TestServicesKeepObfuscationThroughWrap(t *testing.T) {
	password := []byte("quicgrace-obfs")
	cases := []struct {
		name  string
		start func(t *testing.T, pc net.PacketConn) (func() error, error)
		obfs  func(net.PacketConn) net.PacketConn
	}{
		{
			name: "hysteria2 salamander",
			start: func(t *testing.T, pc net.PacketConn) (func() error, error) {
				service, err := hysteria2.NewService[string](hysteria2.ServiceOptions{
					Context:            context.Background(),
					Logger:             log.NewNOPFactory().Logger(),
					SalamanderPassword: string(password),
					TLSConfig:          Wrap(serverTLS(t), Options{DisableVersionNegotiationPackets: true}),
				})
				if err != nil {
					return nil, err
				}
				return service.Close, service.Start(pc)
			},
			obfs: func(conn net.PacketConn) net.PacketConn { return hysteria2.NewSalamanderConn(conn, password) },
		},
		{
			name: "hysteria2 gecko",
			start: func(t *testing.T, pc net.PacketConn) (func() error, error) {
				service, err := hysteria2.NewService[string](hysteria2.ServiceOptions{
					Context:            context.Background(),
					Logger:             log.NewNOPFactory().Logger(),
					GeckoPassword:      string(password),
					GeckoMinPacketSize: 512,
					GeckoMaxPacketSize: 1200,
					TLSConfig:          Wrap(serverTLS(t), Options{DisableVersionNegotiationPackets: true}),
				})
				if err != nil {
					return nil, err
				}
				return service.Close, service.Start(pc)
			},
			obfs: func(conn net.PacketConn) net.PacketConn { return hysteria2.NewGeckoConn(conn, password, 512, 1200) },
		},
		{
			name: "hysteria xplus",
			start: func(t *testing.T, pc net.PacketConn) (func() error, error) {
				service, err := hysteria.NewService[string](hysteria.ServiceOptions{
					Context:       context.Background(),
					Logger:        log.NewNOPFactory().Logger(),
					SendBPS:       1 << 20,
					ReceiveBPS:    1 << 20,
					XPlusPassword: string(password),
					TLSConfig:     Wrap(serverTLS(t), Options{}),
				})
				if err != nil {
					return nil, err
				}
				return service.Close, service.Start(pc)
			},
			obfs: func(conn net.PacketConn) net.PacketConn { return hysteria.NewXPlusPacketConn(conn, password) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			closeService, err := tc.start(t, pc)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeService() })

			dial := func(obfs func(net.PacketConn) net.PacketConn) error {
				clientConn, err := net.ListenPacket("udp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				var conn net.PacketConn = clientConn
				if obfs != nil {
					conn = obfs(clientConn)
				}
				transport := &quic.Transport{Conn: conn}
				defer transport.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				client, err := transport.Dial(ctx, pc.LocalAddr(),
					&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3", "hysteria", "quicgrace"}}, &quic.Config{})
				if err == nil {
					_ = client.CloseWithError(0, "")
				}
				return err
			}
			if err := dial(tc.obfs); err != nil {
				t.Fatalf("client with the obfs password: %v", err)
			}
			if err := dial(nil); err == nil {
				t.Fatal("plain QUIC client got a handshake: the obfuscation was not applied")
			}
		})
	}
}
