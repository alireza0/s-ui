package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// Turning on "V2Ray API" in the panel stores the block with stats disabled, so
// sing-box builds no stats service. NewBox still gave that absent service to
// the router as a connection tracker, and the first connection routed through
// any inbound ended the process. A request must pass with stats off and on.
func TestV2RayAPIRoutesConnections(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(destination.Close)

	for _, stats := range []bool{false, true} {
		t.Run(fmt.Sprint("stats=", stats), func(t *testing.T) {
			c := NewCore()
			t.Cleanup(func() { _ = c.Stop() })
			port := freePort(t)
			config := fmt.Sprintf(`{"log":{"level":"error"},
				"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}],
				"outbounds":[{"type":"direct","tag":"direct"}],
				"experimental":{"v2ray_api":{"listen":"127.0.0.1:%d","stats":{"enabled":%t,"inbounds":["in"]}}}}`,
				port, freePort(t), stats)
			if err := c.Start([]byte(config)); err != nil {
				t.Fatalf("start: %v", err)
			}

			proxy, _ := url.Parse(fmt.Sprint("http://127.0.0.1:", port))
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}}
			resp, err := client.Get(destination.URL)
			if err != nil {
				t.Fatalf("proxied request: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("proxied request: status %d", resp.StatusCode)
			}
		})
	}
}
