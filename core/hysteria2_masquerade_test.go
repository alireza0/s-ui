package core

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/sagernet/quic-go/http3"
)

// Nobody has to authenticate to get an answer from the file masquerade. If its
// directory comes out empty -- blank field in the panel, unset $VAR, relative
// file: URL -- it must answer 404 and not publish the working directory.
func TestHysteria2FileMasqueradeEmptyDirectory(t *testing.T) {
	certPath, keyPath := writeTestCert(t)
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "index.html"), []byte("site"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "s-ui.db"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workDir)
	t.Setenv("SUI_TEST_UNSET_WWW", "")

	testCases := []struct {
		name       string
		masquerade any
		path       string
		wantStatus int
		wantBody   string
	}{
		{name: "directory set", masquerade: map[string]any{"type": "file", "directory": site},
			path: "/", wantStatus: http.StatusOK, wantBody: "site"},
		{name: "directory omitted", masquerade: map[string]any{"type": "file"},
			path: "/s-ui.db", wantStatus: http.StatusNotFound},
		{name: "directory empty", masquerade: map[string]any{"type": "file", "directory": ""},
			path: "/", wantStatus: http.StatusNotFound},
		{name: "unset variable", masquerade: map[string]any{"type": "file", "directory": "$SUI_TEST_UNSET_WWW"},
			path: "/s-ui.db", wantStatus: http.StatusNotFound},
		{name: "relative file URL", masquerade: "file:www/html",
			path: "/s-ui.db", wantStatus: http.StatusNotFound},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := packetConn.LocalAddr().(*net.UDPAddr).Port
			packetConn.Close()

			config, err := json.Marshal(map[string]any{
				"log": map[string]any{"level": "error"},
				"inbounds": []any{map[string]any{
					"type": "hysteria2", "tag": "hy2-in", "listen": "127.0.0.1", "listen_port": port,
					"tls": map[string]any{"enabled": true, "alpn": []string{"h3"},
						"certificate_path": certPath, "key_path": keyPath},
					"masquerade": testCase.masquerade,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			c := NewCore()
			t.Cleanup(func() { _ = c.Stop() })
			err = c.Start(config)
			skipIfFeatureMissing(t, err)
			if err != nil {
				t.Fatalf("start: %v", err)
			}

			transport := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			defer transport.Close()
			client := http.Client{Transport: transport}
			response, err := client.Get(fmt.Sprint("https://127.0.0.1:", port, testCase.path))
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			if response.StatusCode != testCase.wantStatus {
				t.Fatalf("status %d, want %d, body %q", response.StatusCode, testCase.wantStatus, body)
			}
			if testCase.wantBody != "" && string(body) != testCase.wantBody {
				t.Errorf("body %q, want %q", body, testCase.wantBody)
			}
		})
	}
}
