package util

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
