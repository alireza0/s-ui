package core

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-shadowsocks/shadowaead"
	M "github.com/sagernet/sing/common/metadata"
)

const shadowsocksTestMethod = "aes-128-gcm"

// users are name and password pairs, in the order the inbound gets them.
func shadowsocksTestInbound(port int, users ...[2]string) []byte {
	list := make([]map[string]string, 0, len(users))
	for _, user := range users {
		list = append(list, map[string]string{"name": user[0], "password": user[1]})
	}
	config, _ := json.Marshal(map[string]any{
		"type": "shadowsocks", "tag": "ss", "listen": "127.0.0.1", "listen_port": port,
		"method": shadowsocksTestMethod, "users": list,
	})
	return config
}

// The shadowaead service clears its user map and fills it again in place, and
// every packet and connection ranges over that same map. Changing the users of
// a running inbound used to end in "fatal error: concurrent map iteration and
// map write" whenever somebody, with or without a password, was sending to the
// port at that moment. No recover catches that: the whole panel died with it,
// and so does this test binary if an update writes to the service in use.
func TestShadowsocksUsersUpdateUnderTraffic(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	// With logging on, each datagram below would be reported as an error.
	if err := c.Start([]byte(`{"log":{"disabled":true}}`)); err != nil {
		t.Fatalf("start: %v", err)
	}

	port := freePort(t)
	users := make([][2]string, 200)
	for i := range users {
		users[i] = [2]string{fmt.Sprint("user", i), fmt.Sprint("password", i)}
	}
	if err := c.AddInbound(shadowsocksTestInbound(port, users...)); err != nil {
		t.Fatalf("add: %v", err)
	}

	peer, err := net.Dial("udp", fmt.Sprint("127.0.0.1:", port))
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		garbage := make([]byte, 200)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = rand.Read(garbage)
			_, _ = peer.Write(garbage)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
		peer.Close()
	})

	for i := 0; i < 200; i++ {
		users[0][1] = fmt.Sprint("password", -i)
		handled, err := c.UpdateInboundUsers(shadowsocksTestInbound(port, users...))
		if err != nil || !handled {
			t.Fatalf("update %d: handled=%v err=%v", i, handled, err)
		}
	}
}

// Because the service in use is left alone, a connection is authenticated by
// the service that accepted it, and the client decides how long that takes. A
// connection opened before an update must not get in afterwards as a user who
// was removed, or with a password that was replaced, in the meantime.
func TestShadowsocksHandshakeAcrossUsersUpdate(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { target.Close() })
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	port := freePort(t)
	err = c.AddInbound(shadowsocksTestInbound(port, [2]string{"removed", "removed-1"}, [2]string{"changed", "changed-1"}, [2]string{"kept", "kept-1"}))
	if err != nil {
		t.Fatalf("add: %v", err)
	}

	open := func() net.Conn {
		conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", port))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	// echoed completes the handshake with the password and reports whether the
	// inbound relayed to the target.
	echoed := func(conn net.Conn, password string) bool {
		method, err := shadowaead.New(shadowsocksTestMethod, nil, password)
		if err != nil {
			t.Fatal(err)
		}
		client, err := method.DialConn(conn, M.SocksaddrFromNet(target.Addr()))
		if err != nil {
			return false
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err = client.Write([]byte("ping")); err != nil {
			return false
		}
		answer := make([]byte, 4)
		_, err = io.ReadFull(client, answer)
		return err == nil && string(answer) == "ping"
	}

	kept, removed, changed := open(), open(), open()
	// Give the inbound time to accept all three before the users change.
	time.Sleep(200 * time.Millisecond)
	handled, err := c.UpdateInboundUsers(shadowsocksTestInbound(port, [2]string{"changed", "changed-2"}, [2]string{"kept", "kept-1"}))
	if err != nil || !handled {
		t.Fatalf("update: handled=%v err=%v", handled, err)
	}

	if !echoed(kept, "kept-1") {
		t.Error("a user who is still on the list was refused on a connection opened before the update")
	}
	if echoed(removed, "removed-1") {
		t.Error("a removed user got in on a connection opened before the update")
	}
	if echoed(changed, "changed-1") {
		t.Error("a replaced password got in on a connection opened before the update")
	}
	if !echoed(open(), "changed-2") {
		t.Error("the new password was refused after the update")
	}
	if echoed(open(), "removed-1") {
		t.Error("a removed user got in after the update")
	}
}
