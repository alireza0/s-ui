package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

// A client save hands the running inbounds their new users one by one, and an
// inbound can refuse after others have already taken theirs. The refusal rolls
// the database back, and the core has to follow: an inbound that kept the
// users of the refused save would serve a client the panel does not list on
// it, and deleting that client later would never reach that inbound.
func TestRefusedClientSaveGivesTheCoreItsUsersBack(t *testing.T) {
	if testing.Short() {
		t.Skip("swaps the users of a live Trojan inbound, which sing-box does without a lock; -race reports it")
	}
	s := lifecycleService(t)
	t.Cleanup(func() { _ = s.StopCore() })
	if err := s.SettingService.SetConfig(`{"log":{"level":"error"}}`); err != nil {
		t.Fatal(err)
	}

	site, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { site.Close() })
	go func() {
		for {
			conn, err := site.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("page"))
			conn.Close()
		}
	}()
	freePort := func() int {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return listener.Addr().(*net.TCPAddr).Port
	}
	// A Trojan login and a request for the site; true if its page comes back
	served := func(port int, password string) bool {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", itoa(uint(port))), 5*time.Second)
		if err != nil {
			t.Fatalf("inbound on port %d: %v", port, err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		key := sha256.Sum224([]byte(password))
		addr := site.Addr().(*net.TCPAddr)
		request := append([]byte(hex.EncodeToString(key[:])+"\r\n\x01\x01"), addr.IP.To4()...)
		request = append(request, byte(addr.Port>>8), byte(addr.Port), '\r', '\n')
		if _, err = conn.Write(request); err != nil {
			return false
		}
		page, _ := io.ReadAll(conn)
		return string(page) == "page"
	}
	save := func(obj string, act string, data any) error {
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Save(obj, act, raw, "", "admin", "localhost", "")
		return err
	}

	basic, premium := freePort(), freePort()
	// No core is running yet: the first of these saves starts it
	for _, inbound := range []map[string]any{
		{"type": "trojan", "tag": "basic", "listen": "127.0.0.1", "listen_port": basic},
		{"type": "trojan", "tag": "premium", "listen": "127.0.0.1", "listen_port": premium},
		// Single-user only with this method: the core cannot build it with users
		{"type": "shadowsocks", "tag": "single", "listen": "127.0.0.1", "listen_port": freePort(),
			"method": "2022-blake3-chacha20-poly1305", "password": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="},
	} {
		if err := save("inbounds", "new", inbound); err != nil {
			t.Fatalf("new inbound %v: %v", inbound["tag"], err)
		}
	}
	box := corePtr.GetInstance()
	if box == nil {
		t.Fatal("the core did not start")
	}
	client := func(id uint, name string, inbounds ...uint) map[string]any {
		return map[string]any{"id": id, "enable": true, "name": name, "inbounds": inbounds, "links": []any{},
			"config": map[string]any{
				"trojan":      map[string]string{"name": name, "password": name + "-key"},
				"shadowsocks": map[string]string{"name": name, "password": "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="},
			}}
	}
	if err := save("clients", "new", client(0, "alice", 1)); err != nil {
		t.Fatal(err)
	}
	if err := save("clients", "new", client(0, "carol", 1, 2)); err != nil {
		t.Fatal(err)
	}
	if !served(basic, "alice-key") || served(premium, "alice-key") || !served(premium, "carol-key") {
		t.Fatal("the inbounds do not serve exactly their own clients")
	}

	if err := save("clients", "edit", client(1, "alice", 1, 2, 3)); err == nil {
		t.Fatal("a client was saved onto an inbound that cannot be built with users")
	}
	if served(premium, "alice-key") {
		t.Error("premium serves alice although the save that added alice to it was refused")
	}
	if !served(basic, "alice-key") || !served(premium, "carol-key") {
		t.Error("the refused save took clients off their inbounds")
	}
	// The refused rebuild had taken this inbound out of the core
	if _, running := box.Inbound().Get("single"); !running {
		t.Error("single: not in the core after the refused save")
	}

	if err := save("clients", "del", 1); err != nil {
		t.Fatal(err)
	}
	if served(basic, "alice-key") || served(premium, "alice-key") {
		t.Error("alice is still served after being deleted")
	}
}
