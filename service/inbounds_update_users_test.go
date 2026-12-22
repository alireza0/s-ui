package service

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func testPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func listening(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprint("127.0.0.1:", port), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// socksAccepts logs in over SOCKS5 and tells whether the inbound let the
// username and password through.
func socksAccepts(t *testing.T, port int, user string, pass string) bool {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprint("127.0.0.1:", port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	reply := make([]byte, 2)
	conn.Write([]byte{5, 1, 2})
	if _, err = conn.Read(reply); err != nil || reply[1] != 2 {
		t.Fatalf("inbound on port %d does not ask for a password: %v %v", port, reply, err)
	}
	conn.Write([]byte(string([]byte{1, byte(len(user))}) + user + string([]byte{byte(len(pass))}) + pass))
	_, err = conn.Read(reply)
	return err == nil && reply[1] == 0
}

func setClientEnable(t *testing.T, name string, enable bool) {
	t.Helper()
	err := database.GetDB().Model(model.Client{}).Where("name = ?", name).Update("enable", enable).Error
	if err != nil {
		t.Fatal(err)
	}
}

// A naive or ShadowTLS v3 inbound cannot be created in the core with an empty
// user list. Once its only client was disabled, putting it back failed and the
// update stopped there, so the inbounds behind it went on accepting the
// disabled client, and the core could not be started again at all.
func TestDisabledClientLeavesEveryInbound(t *testing.T) {
	inbounds := map[string]string{
		"naive":     `{"type":"naive","tag":"only-alice","listen":"127.0.0.1","listen_port":%d,"network":"tcp"}`,
		"shadowtls": `{"type":"shadowtls","tag":"only-alice","listen":"127.0.0.1","listen_port":%d,"version":3,"handshake":{"server":"127.0.0.1","server_port":443}}`,
	}
	for inboundType, inboundData := range inbounds {
		t.Run(inboundType, func(t *testing.T) {
			s := enableTestService(t)
			db := database.GetDB()
			if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = corePtr.Stop() })

			for _, name := range []string{"alice", "bob"} {
				config := fmt.Sprintf(`{"naive":{"username":"%[1]s","password":"pw"},"shadowtls":{"name":"%[1]s","password":"pw"},"mixed":{"username":"%[1]s","password":"pw"}}`, name)
				err := db.Create(&model.Client{Name: name, Enable: true, Config: []byte(config), Inbounds: []byte("[]")}).Error
				if err != nil {
					t.Fatal(err)
				}
			}
			alonePort, mixedPort := testPort(t), testPort(t)
			alone := fmt.Sprintf(inboundData, alonePort)
			mixed := fmt.Sprintf(`{"type":"mixed","tag":"mixed","listen":"127.0.0.1","listen_port":%d}`, mixedPort)
			if err := s.Save(db, "new", []byte(alone), "1", "localhost"); err != nil {
				t.Fatal(err)
			}
			if err := s.Save(db, "new", []byte(mixed), "1,2", "localhost"); err != nil {
				t.Fatal(err)
			}
			if !listening(alonePort) || !socksAccepts(t, mixedPort, "alice", "pw") {
				t.Fatal("alice is not served before she is disabled")
			}

			setClientEnable(t, "alice", false)
			if err := s.UpdateInboundsUsers(db, []uint{1, 2}); err != nil {
				t.Fatalf("update users: %v", err)
			}
			if socksAccepts(t, mixedPort, "alice", "pw") {
				t.Fatal("alice is disabled and still accepted on the inbound after hers")
			}
			if !socksAccepts(t, mixedPort, "bob", "pw") {
				t.Fatal("bob lost the inbound he shares with alice")
			}
			if listening(alonePort) {
				t.Fatal("the inbound is up without a single enabled client")
			}

			configs, err := s.GetAllConfig(db, 0)
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(rawStrings(configs), ",")
			if strings.Contains(joined, `"tag":"only-alice"`) || !strings.Contains(joined, `"tag":"mixed"`) {
				t.Fatalf("the core would not start with this, or not serve bob: %s", joined)
			}

			// Editing it, or restarting it after a certificate change, has to work too
			if err := s.Save(db, "edit", []byte(`{"id":1,`+alone[1:]), "", "localhost"); err != nil {
				t.Fatalf("edit the inbound: %v", err)
			}
			if err := s.RestartInbounds(db, []uint{1, 2}); err != nil {
				t.Fatalf("restart inbounds: %v", err)
			}
			if listening(alonePort) || !socksAccepts(t, mixedPort, "bob", "pw") {
				t.Fatal("the inbound is up without a client, or bob lost his inbound")
			}

			setClientEnable(t, "alice", true)
			if err := s.UpdateInboundsUsers(db, []uint{1, 2}); err != nil {
				t.Fatalf("update users: %v", err)
			}
			if !listening(alonePort) || !socksAccepts(t, mixedPort, "alice", "pw") {
				t.Fatal("alice is enabled again and not served")
			}
		})
	}
}

// The same holds for an inbound that fails for any other reason: the ones
// after it still have to drop the disabled client.
func TestFailedInboundDoesNotKeepUsersOnTheOthers(t *testing.T) {
	s := enableTestService(t)
	db := database.GetDB()
	if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = corePtr.Stop() })

	for _, name := range []string{"alice", "bob"} {
		config := fmt.Sprintf(`{"mixed":{"username":"%s","password":"pw"}}`, name)
		err := db.Create(&model.Client{Name: name, Enable: true, Config: []byte(config), Inbounds: []byte("[]")}).Error
		if err != nil {
			t.Fatal(err)
		}
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := testPort(t)
	for i, tag := range []string{"first", "second"} {
		data := fmt.Sprintf(`{"type":"mixed","tag":"%s","listen":"127.0.0.1","listen_port":%d}`, tag, []int{testPort(t), port}[i])
		if err := s.Save(db, "new", []byte(data), "1,2", "localhost"); err != nil {
			t.Fatal(err)
		}
	}
	// Point the first inbound at a port this test holds, so that it cannot be added again
	options := fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, taken.Addr().(*net.TCPAddr).Port)
	if err := db.Model(model.Inbound{}).Where("tag = ?", "first").Update("options", []byte(options)).Error; err != nil {
		t.Fatal(err)
	}

	setClientEnable(t, "alice", false)
	err = s.UpdateInboundsUsers(db, []uint{1, 2})
	if err == nil || !strings.Contains(err.Error(), "first") {
		t.Fatalf("the inbound that failed is not reported: %v", err)
	}
	if socksAccepts(t, port, "alice", "pw") {
		t.Fatal("alice is disabled and still accepted on the inbound after the failed one")
	}
	if !socksAccepts(t, port, "bob", "pw") {
		t.Fatal("bob lost the inbound he shares with alice")
	}
}
