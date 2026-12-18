package util

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/op/go-logging"
)

func TestGetExternalSubLimitsOutbounds(t *testing.T) {
	logger.InitLogger(logging.ERROR)

	// Nothing stops a provider from listing more outbounds than a client could
	// ever use: each short line and each small JSON object counts as one.
	const served = maxExternalOutbounds + 500
	var links strings.Builder
	outbounds := make([]map[string]interface{}, 0, served+2)
	for i := 0; i < served; i++ {
		fmt.Fprintf(&links, "http://192.0.2.1:%d#node-%d\r\n", 1+i%65535, i)
		// Types that are dropped in any case must not eat into the limit.
		if i == 1 {
			outbounds = append(outbounds, map[string]interface{}{"type": "direct", "tag": "direct"}, map[string]interface{}{"type": "selector", "tag": "proxy"})
		}
		outbounds = append(outbounds, map[string]interface{}{"type": "http", "tag": fmt.Sprintf("node-%d", i), "server": "192.0.2.1", "server_port": 1 + i%65535})
	}
	config, err := json.Marshal(map[string]interface{}{"outbounds": outbounds})
	if err != nil {
		t.Fatal(err)
	}

	for _, body := range []struct {
		name, content string
	}{
		{name: "links", content: links.String()},
		{name: "json", content: string(config)},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body.content))
		}))
		for _, mode := range []struct {
			name  string
			parse func(string) ([]map[string]interface{}, error)
		}{
			{name: "ordinary", parse: GetExternalSub},
			{name: "clash", parse: GetExternalSubForClash},
		} {
			got, err := mode.parse(server.URL)
			if err != nil {
				t.Fatalf("%s/%s: %v", body.name, mode.name, err)
			}
			if len(got) != maxExternalOutbounds {
				t.Fatalf("%s/%s: got %d outbounds, want the first %d of %d", body.name, mode.name, len(got), maxExternalOutbounds, served)
			}
			if first, last := got[0]["tag"], got[len(got)-1]["tag"]; first != "node-0" || last != fmt.Sprintf("node-%d", maxExternalOutbounds-1) {
				t.Fatalf("%s/%s: kept %v..%v, want the first %d in order", body.name, mode.name, first, last, maxExternalOutbounds)
			}
		}
		server.Close()
	}
}

// Limiting the body is not enough: a provider may put its bytes into the
// response header instead, and that answer has to be turned away too.
func TestExternalLinkRefusesOversizedHeader(t *testing.T) {
	logger.InitLogger(logging.ERROR) // GetExternalLink logs when it refuses
	for name, test := range map[string]struct {
		padding int
		want    string
	}{
		"ordinary":  {4 << 10, "links"},
		"oversized": {2 * maxExternalHeader, ""},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Padding", strings.Repeat("a", test.padding))
				_, _ = w.Write([]byte("links"))
			}))
			defer server.Close()
			if got := GetExternalLink(server.URL); got != test.want {
				t.Fatalf("got %d bytes, want %q", len(got), test.want)
			}
		})
	}
}

// Regression: the external subscription of a client is downloaded in the middle
// of answering that client's subscription. When the provider redirected to the
// same subscription, s-ui asked itself, which asked the provider once more, and
// a single GET grew into a chain of fetches that ran until memory was gone. A
// request that comes in through a fetch has to join it, not start the next one.
func TestGetExternalLinkDoesNotFetchThroughItself(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	timeout := externalClient.Timeout
	externalClient.Timeout = 500 * time.Millisecond
	defer func() { externalClient.Timeout = timeout }()

	var fetches atomic.Int32
	var provider *httptest.Server
	// Plays the subscription server: it cannot answer without asking the provider.
	subscription := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, GetExternalLink(provider.URL))
	}))
	defer subscription.Close()
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Without the guard this stops the loop, and the body gives it away.
		if fetches.Add(1) > 3 {
			_, _ = io.WriteString(w, "vless://looped")
			return
		}
		http.Redirect(w, r, subscription.URL, http.StatusFound)
	}))
	defer provider.Close()

	if data := GetExternalLink(provider.URL); data != "" {
		t.Errorf("the fetch went through its own subscription and returned %q", data)
	}
	if n := fetches.Load(); n != 1 {
		t.Errorf("provider fetched %d times for one request", n)
	}
}

// A cert in plugin_opts is a path sing-box opens when the outbound is created,
// that is, a file of the host that imports the subscription. Neither a JSON
// subscription nor a list of links may hand it on.
func TestExternalSubDropsPluginCert(t *testing.T) {
	const node = `{"outbounds":[{"type":"shadowsocks","tag":"node","server":"192.0.2.1","server_port":443,"method":"aes-128-gcm","password":"p","plugin":"v2ray-plugin",`
	for name, tc := range map[string]struct{ body, key string }{
		"json": {node + `"plugin_opts":"tls;cert=/dev/zero;host=cdn.example;c\\ert=/dev/ptmx"}]}`, "plugin_opts"},
		// sing-box ignores case when it matches a node's field names
		"json, key in another case": {node + `"Plugin_Opts":"tls;cert=/dev/zero;host=cdn.example"}]}`, "Plugin_Opts"},
		"links":                     {"ss://YWVzLTEyOC1nY206cA==@192.0.2.1:443?plugin=v2ray-plugin%3Btls%3Bcert%3D/dev/zero%3Bhost%3Dcdn.example%3Bc%5Cert%3D/dev/ptmx#node", "plugin_opts"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			outbounds, err := GetExternalSub(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			if len(outbounds) != 1 || outbounds[0]["plugin"] != "v2ray-plugin" || outbounds[0][tc.key] != "tls;host=cdn.example" {
				t.Fatalf("got %v", outbounds)
			}
		})
	}
}
