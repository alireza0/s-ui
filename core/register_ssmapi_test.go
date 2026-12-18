package core

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A user that an SSM API service has added to its inbound must not outlive
// the service. Removing the service, which every edit of it starts with, used
// to leave the user on the inbound: new connections and an open multiplex
// session kept being proxied, although the service that took its place listed
// nobody, and although after a deletion there was no API at all to delete the
// user with. Now the inbound serves the users of its own configuration again,
// as it does after a restart of the core. The user only comes back, and is
// listed, when the new service has the cache file of the removed one.
func TestRemovedSSMAPIServiceTakesItsUsersAlong(t *testing.T) {
	// Skipped in the race job, which runs with -short. Real Shadowsocks
	// connections that are cut and refused make the detector report inside
	// sing-shadowsocks and sing-mux (serverConn.Close, the user maps,
	// h2MuxClientSession.Close) every few runs, and the test adds no
	// concurrency of its own to look at.
	if testing.Short() {
		t.Skip("proxies through sing-shadowsocks and sing-mux, which -race reports on; covered without -short")
	}
	const (
		method    = "2022-blake3-aes-128-gcm"
		serverKey = "MTIzNDU2Nzg5MGFiY2RlZg=="
		aliceKey  = "YWxpY2VhbGljZWFsaWNlMQ=="
		bobKey    = "ZmVkY2JhMDk4NzY1NDMyMQ=="
		carolKey  = "Y2Fyb2xjYXJvbGNhcm9sMQ=="
	)
	cases := []struct {
		name      string
		inbound   string
		multiplex bool
		// alice is among the inbound's own users
		alice bool
		// alice is made one in the running core, like a client saved in the panel
		aliceAdded bool
		// the service is given a cache_path
		cache bool
	}{
		{"managed", `"managed":true`, false, false, false, false},
		{"managed, multiplex session", `"managed":true`, true, false, false, false},
		{"managed, cache file", `"managed":true`, false, false, false, true},
		{"own users", `"users":[{"name":"alice","password":"` + aliceKey + `"}]`, false, true, false, false},
		{"own users, changed in the panel", `"users":[{"name":"carol","password":"` + carolKey + `"}]`, false, true, true, false},
	}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proxied")
	}))
	t.Cleanup(web.Close)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCore()
			t.Cleanup(func() { _ = c.Stop() })
			port, apiPort, alicePort, bobPort := freePort(t), freePort(t), freePort(t), freePort(t)
			cache := ""
			if tc.cache {
				cache = filepath.Join(t.TempDir(), "ssm.json")
			}
			serviceOn := func(port int) string {
				return fmt.Sprintf(`{"type":"ssm-api","tag":"ssm","listen":"127.0.0.1","listen_port":%d,"servers":{"/":"ss"},"cache_path":%q}`, port, cache)
			}
			service := serviceOn(apiPort)
			multiplex := fmt.Sprintf(`"multiplex":{"enabled":%t}`, tc.multiplex)
			outbound := func(tag string, key string) string {
				return fmt.Sprintf(`{"type":"shadowsocks","tag":"%s","server":"127.0.0.1","server_port":%d,"method":"%s","password":"%s:%s",%s}`,
					tag, port, method, serverKey, key, multiplex)
			}
			config := fmt.Sprintf(`{"log":{"level":"error"},
				"inbounds":[
					{"type":"shadowsocks","tag":"ss","listen":"127.0.0.1","listen_port":%d,"method":"%s","password":"%s",%s,%s},
					{"type":"mixed","tag":"as-alice","listen":"127.0.0.1","listen_port":%d},
					{"type":"mixed","tag":"as-bob","listen":"127.0.0.1","listen_port":%d}],
				"outbounds":[{"type":"direct","tag":"direct"},%s,%s],
				"services":[%s],
				"route":{"rules":[{"inbound":"as-alice","outbound":"alice"},{"inbound":"as-bob","outbound":"bob"}],"final":"direct"}}`,
				port, method, serverKey, multiplex, tc.inbound, alicePort, bobPort,
				outbound("alice", aliceKey), outbound("bob", bobKey), service)
			if err := c.Start([]byte(config)); err != nil {
				skipIfFeatureMissing(t, err)
				t.Fatalf("start: %v", err)
			}

			fetcher := func(clientPort int) func() bool {
				proxy, _ := url.Parse(fmt.Sprint("http://127.0.0.1:", clientPort))
				client := &http.Client{
					Timeout:   5 * time.Second,
					Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true},
				}
				return func() bool {
					response, err := client.Get(web.URL)
					if err != nil {
						return false
					}
					defer response.Body.Close()
					body, _ := io.ReadAll(response.Body)
					return response.StatusCode == http.StatusOK && string(body) == "proxied"
				}
			}
			alice, bob := fetcher(alicePort), fetcher(bobPort)
			api := fmt.Sprint("http://127.0.0.1:", apiPort, "/server/v1/users")

			if tc.aliceAdded {
				users := `"users":[{"name":"alice","password":"` + aliceKey + `"}]`
				inbound := fmt.Sprintf(`{"type":"shadowsocks","tag":"ss","listen":"127.0.0.1","listen_port":%d,"method":"%s","password":"%s",%s}`,
					port, method, serverKey, users)
				if handled, err := c.UpdateInboundUsers([]byte(inbound)); err != nil || !handled {
					t.Fatalf("update users in place: handled %v, %v", handled, err)
				}
			}

			if alice() != tc.alice {
				t.Fatalf("alice served before the API has changed anything: %v, want %v", !tc.alice, tc.alice)
			}
			response, err := http.Post(api, "application/json", strings.NewReader(`{"username":"bob","uPSK":"`+bobKey+`"}`))
			if err != nil {
				t.Fatalf("add bob: %v", err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusCreated {
				t.Fatalf("add bob: %s", response.Status)
			}
			if !bob() {
				t.Fatal("bob is not served after the API added him")
			}

			if err = c.RemoveService("ssm"); err != nil {
				t.Fatalf("remove service: %v", err)
			}
			if bob() {
				t.Error("bob is still served after the service that added him was removed")
			}
			if alice() != tc.alice {
				t.Errorf("alice served after the service was removed: %v, want %v", !tc.alice, tc.alice)
			}

			// An edit goes on to add the service again. The new one starts
			// without users, unless the cache file gives it those of the old.
			if err = c.AddService([]byte(service)); err != nil {
				t.Fatalf("add service: %v", err)
			}
			response, err = http.Get(api)
			if err != nil {
				t.Fatalf("list users: %v", err)
			}
			users, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if listed := strings.Contains(string(users), "bob"); listed != tc.cache {
				t.Fatalf("the new service lists bob: %v, want %v: %s", listed, tc.cache, users)
			}
			if bob() != tc.cache {
				t.Errorf("bob served after the service was replaced: %v, want %v", !tc.cache, tc.cache)
			}
			if !tc.cache {
				return
			}

			// An edit that moves the service to a port somebody else holds.
			// The cache file is loaded before the new service notices, and a
			// service that did not start is never added.
			if err = c.RemoveService("ssm"); err != nil {
				t.Fatalf("remove service: %v", err)
			}
			taken, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer taken.Close()
			if err = c.AddService([]byte(serviceOn(taken.Addr().(*net.TCPAddr).Port))); err == nil {
				t.Fatal("a service was added on a port that is taken")
			}
			if bob() {
				t.Error("bob is served after the service that loaded him from the cache file failed to start")
			}
		})
	}
}
