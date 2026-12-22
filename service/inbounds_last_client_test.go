package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
)

func saveClient(t *testing.T, s *InboundService, act string, data string) {
	t.Helper()
	tx := database.GetDB().Begin()
	inboundIds, err := s.ClientService.Save(tx, act, json.RawMessage(data), "localhost")
	if err == nil && len(inboundIds) > 0 {
		err = s.UpdateInboundsUsers(tx, inboundIds)
	}
	if err != nil {
		tx.Rollback()
		t.Fatalf("%s client: %v", act, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

// The user names are left empty: setConfigIdentity puts the client's name in
func lastClientJSON(id uint, name string, enable bool, inbounds string) string {
	config := `{"mixed":{"username":"","password":"p"},"socks":{"username":"","password":"p"},` +
		`"http":{"username":"","password":"p"},"shadowsocks16":{"name":"","password":"YWJjZGVmZ2hpamtsbW5vcA=="},` +
		`"shadowsocks":{"name":"","password":"YWJjZGVmZ2hpamtsbW5vcGFiY2RlZmdoaWprbG1ub3A="},` +
		`"snell":{"name":"","userkey":"k"},"vless":{"name":"","uuid":"b831381d-6324-4d53-ad4f-8cda48b30811"}}`
	return fmt.Sprintf(`{"id":%d,"enable":%t,"name":"%s","config":%s,"inbounds":%s,"links":[]}`,
		id, enable, name, config, inbounds)
}

// With an empty user list the core serves a mixed, socks or http inbound to
// anyone, and a shadowsocks 2022 or snell inbound to whoever has the inbound's
// own key. An inbound whose last client is deleted or unassigned must not be
// left running in that state, so it is disabled. The core is down here: the
// flag has to be in the database for the next start to leave the inbound out.
func TestInboundIsDisabledWithItsLastClient(t *testing.T) {
	s := enableTestService(t)

	saveInbound(t, s, "new", `{"type":"mixed","tag":"mixed-del","listen":"::","listen_port":1080}`)
	saveInbound(t, s, "new", `{"type":"socks","tag":"socks-unassign","listen":"::","listen_port":1081}`)
	saveInbound(t, s, "new", `{"type":"http","tag":"http-bulk","listen":"::","listen_port":1082}`)
	saveInbound(t, s, "new", `{"type":"shadowsocks","tag":"ss-del","listen":"::","listen_port":1083,"method":"2022-blake3-aes-128-gcm","password":"MTIzNDU2Nzg5MDEyMzQ1Ng=="}`)
	saveInbound(t, s, "new", `{"type":"snell","tag":"snell-del","listen":"::","listen_port":1084,"version":5,"psk":"psk"}`)
	saveInbound(t, s, "new", `{"type":"mixed","tag":"mixed-shared","listen":"::","listen_port":1085}`)
	saveInbound(t, s, "new", `{"type":"mixed","tag":"mixed-open","listen":"::","listen_port":1086}`)
	saveInbound(t, s, "new", `{"type":"vless","tag":"vless-del","listen":"::","listen_port":1087}`)
	saveInbound(t, s, "new", `{"type":"shadowsocks","tag":"ss-legacy","listen":"::","listen_port":1088,"method":"aes-128-gcm","password":"inbound"}`)

	saveClient(t, s, "new", lastClientJSON(0, "alice", true, `[1,4,5,6,8,9]`))
	saveClient(t, s, "new", lastClientJSON(0, "bob", true, `[2,6]`))
	saveClient(t, s, "new", lastClientJSON(0, "carol", true, `[3]`))
	saveClient(t, s, "new", lastClientJSON(0, "dave", true, `[3]`))
	all := []string{"mixed-del", "socks-unassign", "http-bulk", "ss-del", "snell-del", "mixed-shared", "mixed-open", "vless-del", "ss-legacy"}
	for _, tag := range all {
		if !inboundEnabled(t, tag) {
			t.Fatalf("%s: disabled by assigning clients", tag)
		}
	}

	saveClient(t, s, "del", `1`)
	saveClient(t, s, "edit", lastClientJSON(2, "bob", true, `[6]`))
	saveClient(t, s, "delbulk", `[3,4]`)

	for _, tag := range all[:5] {
		if inboundEnabled(t, tag) {
			t.Errorf("%s: still enabled after its last client went", tag)
		}
	}
	// The rest stay on: one still has a client, one never had any, and the
	// last two give their clients nothing that works on an empty user list
	for _, tag := range all[5:] {
		if !inboundEnabled(t, tag) {
			t.Errorf("%s: disabled", tag)
		}
	}
}

func proxyStatus(port int, user *url.Userinfo, target string) int {
	proxy := &url.URL{Scheme: "http", Host: fmt.Sprint("127.0.0.1:", port), User: user}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true},
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get(target)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A client that is disabled, expired or out of quota remains assigned, so the
// inbound is not disabled, yet no enabled client is left for its user list.
// The inbound must then turn everybody away rather than let everybody in, and
// take its client back as soon as the client is enabled again. Deleting the
// client closes the port.
func TestInboundWithoutEnabledClientRefusesEverybody(t *testing.T) {
	s := enableTestService(t)
	c := corePtr
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(page.Close)

	freePort := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	// The panel's order: the client exists first, the inbound starts with it
	saveWithClient := func(inbound string) {
		t.Helper()
		tx := database.GetDB().Begin()
		if err := s.Save(tx, "new", json.RawMessage(inbound), "1", "localhost"); err != nil {
			tx.Rollback()
			t.Fatalf("save inbound: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
	}
	port := freePort()
	saveClient(t, s, "new", lastClientJSON(0, "alice", true, `[]`))
	saveWithClient(fmt.Sprintf(`{"type":"mixed","tag":"mixed","listen":"127.0.0.1","listen_port":%d}`, port))
	saveWithClient(`{"type":"shadowsocks","tag":"ss","listen":"127.0.0.1","method":"2022-blake3-aes-128-gcm","password":"MTIzNDU2Nzg5MDEyMzQ1Ng=="}`)
	saveWithClient(`{"type":"shadowsocks","tag":"ss256","listen":"127.0.0.1","method":"2022-blake3-aes-256-gcm","password":"MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI="}`)
	saveWithClient(`{"type":"snell","tag":"snell","listen":"127.0.0.1","version":5,"psk":"psk"}`)

	alice := url.UserPassword("alice", "p")
	check := func(when string, wantAlice int, wantNobody int) {
		t.Helper()
		if got := proxyStatus(port, alice, page.URL); got != wantAlice {
			t.Errorf("%s: the client got %d, want %d", when, got, wantAlice)
		}
		if got := proxyStatus(port, nil, page.URL); got != wantNobody {
			t.Errorf("%s: a request without credentials got %d, want %d", when, got, wantNobody)
		}
	}
	check("enabled", http.StatusOK, http.StatusProxyAuthRequired)

	saveClient(t, s, "edit", lastClientJSON(1, "alice", false, `[1,2,3,4]`))
	check("disabled", http.StatusProxyAuthRequired, http.StatusProxyAuthRequired)
	// A new inbound whose only client is the disabled one must not start open
	latePort := freePort()
	saveWithClient(fmt.Sprintf(`{"type":"mixed","tag":"mixed-late","listen":"127.0.0.1","listen_port":%d}`, latePort))
	if got := proxyStatus(latePort, nil, page.URL); got != http.StatusProxyAuthRequired {
		t.Errorf("new inbound: a request without credentials got %d, want %d", got, http.StatusProxyAuthRequired)
	}
	// The config the core would be started with
	configs, err := s.GetAllConfig(database.GetDB(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range configs {
		var inbound struct {
			Tag   string              `json:"tag"`
			Users []map[string]string `json:"users"`
		}
		if err := json.Unmarshal(config, &inbound); err != nil {
			t.Fatal(err)
		}
		if len(inbound.Users) != 1 {
			t.Errorf("%s: %d users in the config, want the locked one", inbound.Tag, len(inbound.Users))
		}
		for _, user := range inbound.Users {
			if user["username"] == "alice" || user["name"] == "alice" {
				t.Errorf("%s: the disabled client is still in the config: %s", inbound.Tag, config)
			}
		}
	}

	saveClient(t, s, "edit", lastClientJSON(1, "alice", true, `[1,2,3,4,5]`))
	check("enabled again", http.StatusOK, http.StatusProxyAuthRequired)

	saveClient(t, s, "del", `1`)
	check("deleted", 0, 0)
	for _, tag := range []string{"mixed", "mixed-late", "ss", "ss256", "snell"} {
		if inboundEnabled(t, tag) {
			t.Errorf("%s: still enabled after its last client went", tag)
		}
	}
}
