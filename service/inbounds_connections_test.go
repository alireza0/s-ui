package service

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	relayMethod = "2022-blake3-aes-128-gcm"
	relayKey    = "cmVsYXlyZWxheXJlbGF5cg=="
	aliceKey    = "YWxpY2VhbGljZWFsaWNlYQ=="
	bobKey      = "Ym9iYm9iYm9iYm9iYm9iYg=="
)

func relayInbound(id uint, port int, nextHop net.Addr, users map[string]string) string {
	destinations := ""
	for _, name := range []string{"alice", "bob"} {
		key, ok := users[name]
		if !ok {
			continue
		}
		if destinations != "" {
			destinations += ","
		}
		destinations += fmt.Sprintf(`{"name":%q,"password":%q,"server":"127.0.0.1","server_port":%d}`,
			name, key, nextHop.(*net.TCPAddr).Port)
	}
	return fmt.Sprintf(`{"id":%d,"type":"shadowsocks","tag":"relay","listen":"127.0.0.1","listen_port":%d,"method":%q,"password":%q,"destinations":[%s]}`,
		id, port, relayMethod, relayKey, destinations)
}

// stillOpen reports whether the relay kept its side of a next hop connection
// up for the whole wait. A connection the inbound closes shows at the next
// hop as the relay hanging up.
func stillOpen(conn net.Conn, wait time.Duration) bool {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	_, err := io.Copy(io.Discard, conn)
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// The users of a shadowsocks relay are options of the inbound, so the only
// way to drop one or to replace a key is to save the inbound. That save
// swapped the listener and did nothing about the connections already let in:
// a destination taken off the list went on relaying over the connection it
// held, and the connections of a deleted inbound went on as well.
func TestSaveInboundClosesAcceptedConnections(t *testing.T) {
	s := enableTestService(t)
	if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = corePtr.Stop() })

	nextHop, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nextHop.Close() })
	relayed := make(chan net.Conn)
	go func() {
		for {
			conn, err := nextHop.Accept()
			if err != nil {
				return
			}
			relayed <- conn
		}
	}()

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	// connect goes through the relay with the key of one destination and
	// hands back the other end of that connection, the one the next hop
	// accepted.
	connect := func(key string) net.Conn {
		t.Helper()
		method, err := shadowaead_2022.NewWithPassword(relayMethod, relayKey+":"+key, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", port))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if _, err = method.DialEarlyConn(conn, M.ParseSocksaddr("example.org:80")).Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		select {
		case hop := <-relayed:
			t.Cleanup(func() { hop.Close() })
			// The core records a connection before it dials the next hop,
			// but only a byte read from the relay lets the race detector
			// see that a save following connect comes after the recording.
			if _, err = io.ReadFull(hop, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			return hop
		case <-time.After(5 * time.Second):
			t.Fatal("the relay did not pass the connection on")
			return nil
		}
	}

	both := relayInbound(0, port, nextHop.Addr(), map[string]string{"alice": aliceKey, "bob": bobKey})
	saveInbound(t, s, "new", both)
	var id uint
	database.GetDB().Model(model.Inbound{}).Select("id").Where("tag = ?", "relay").Scan(&id)
	both = relayInbound(id, port, nextHop.Addr(), map[string]string{"alice": aliceKey, "bob": bobKey})

	// Saving without touching a credential must not disconnect anybody
	alice := connect(aliceKey)
	saveInbound(t, s, "edit", strings.Replace(both, `"method"`, `"udp_timeout":"1m","method"`, 1))
	if !stillOpen(alice, 300*time.Millisecond) {
		t.Fatal("an edit that changed no credentials closed an open connection")
	}

	saveInbound(t, s, "edit", relayInbound(id, port, nextHop.Addr(), map[string]string{"bob": bobKey}))
	if stillOpen(alice, 2*time.Second) {
		t.Error("a destination removed from the relay kept its open connection")
	}

	bob := connect(bobKey)
	saveInbound(t, s, "del", `"relay"`)
	if stillOpen(bob, 2*time.Second) {
		t.Error("a connection of a deleted inbound stayed open")
	}
}

func TestOwnCredentialsChanged(t *testing.T) {
	const (
		relay       = `{"type":"shadowsocks","tag":"relay","listen":"::","listen_port":8388,"method":"2022-blake3-aes-128-gcm","password":"cmVsYXlyZWxheXJlbGF5cg==","destinations":[{"name":"alice","password":"YWxpY2VhbGljZWFsaWNlYQ==","server":"10.0.0.1","server_port":8388},{"name":"bob","password":"Ym9iYm9iYm9iYm9iYm9iYg==","server":"10.0.0.1","server_port":8388}]}`
		shadowsocks = `{"type":"shadowsocks","tag":"in","listen":"::","listen_port":8388,"method":"aes-128-gcm","password":"first"}`
		vless       = `{"type":"vless","tag":"in","tls_id":1,"listen":"::","listen_port":443}`
	)
	tests := []struct {
		name    string
		old     string
		edited  string
		changed bool
	}{
		{"same options", relay, relay, false},
		{
			"other options",
			shadowsocks,
			`{"type":"shadowsocks","tag":"in","listen":"127.0.0.1","listen_port":8389,"method":"aes-128-gcm","password":"first","udp_timeout":"3m","addrs":[{"server":"example.org"}]}`,
			false,
		},
		{
			"no credentials of its own",
			vless,
			`{"type":"vless","tag":"in","tls_id":1,"listen":"::","listen_port":8443}`,
			false,
		},
		{
			"destination removed",
			relay,
			`{"type":"shadowsocks","tag":"relay","listen":"::","listen_port":8388,"method":"2022-blake3-aes-128-gcm","password":"cmVsYXlyZWxheXJlbGF5cg==","destinations":[{"name":"bob","password":"Ym9iYm9iYm9iYm9iYm9iYg==","server":"10.0.0.1","server_port":8388}]}`,
			true,
		},
		{
			"destination re-keyed",
			relay,
			`{"type":"shadowsocks","tag":"relay","listen":"::","listen_port":8388,"method":"2022-blake3-aes-128-gcm","password":"cmVsYXlyZWxheXJlbGF5cg==","destinations":[{"name":"alice","password":"bmV3a2V5bmV3a2V5bmV3a2V5bg==","server":"10.0.0.1","server_port":8388},{"name":"bob","password":"Ym9iYm9iYm9iYm9iYm9iYg==","server":"10.0.0.1","server_port":8388}]}`,
			true,
		},
		{
			"password",
			shadowsocks,
			`{"type":"shadowsocks","tag":"in","listen":"::","listen_port":8388,"method":"aes-128-gcm","password":"second"}`,
			true,
		},
		{
			"method",
			shadowsocks,
			`{"type":"shadowsocks","tag":"in","listen":"::","listen_port":8388,"method":"aes-256-gcm","password":"first"}`,
			true,
		},
		{
			"psk",
			`{"type":"snell","tag":"in","listen":"::","listen_port":443,"version":5,"psk":"firstfirstfirst"}`,
			`{"type":"snell","tag":"in","listen":"::","listen_port":443,"version":5,"psk":"secondsecondsecond"}`,
			true,
		},
		{
			"version",
			`{"type":"shadowtls","tag":"in","listen":"::","listen_port":443,"version":2,"password":"first"}`,
			`{"type":"shadowtls","tag":"in","listen":"::","listen_port":443,"version":3,"password":"first"}`,
			true,
		},
		{
			"tls profile",
			vless,
			`{"type":"vless","tag":"in","tls_id":2,"listen":"::","listen_port":443}`,
			true,
		},
		{
			"type",
			`{"type":"mixed","tag":"in","listen":"::","listen_port":1080}`,
			`{"type":"socks","tag":"in","listen":"::","listen_port":1080}`,
			true,
		},
	}
	for _, tt := range tests {
		var old, edited model.Inbound
		if err := old.UnmarshalJSON([]byte(tt.old)); err != nil {
			t.Fatal(err)
		}
		if err := edited.UnmarshalJSON([]byte(tt.edited)); err != nil {
			t.Fatal(err)
		}
		if got := ownCredentialsChanged(&old, &edited); got != tt.changed {
			t.Errorf("%s: changed = %v, want %v", tt.name, got, tt.changed)
		}
	}
}
