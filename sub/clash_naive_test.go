package sub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util"

	"gopkg.in/yaml.v3"
)

func clashProxies(t *testing.T, result string) []map[string]interface{} {
	t.Helper()
	var config struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(result), &config); err != nil {
		t.Fatal(err)
	}
	return config.Proxies
}

// Naive nodes were silently left out of the Clash subscription. #1393
func TestClashNaive(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	const base = `"type": "naive", "tag": "n", "server": "192.0.2.1", "server_port": 443, "username": "u", "password": "p"`
	const tls = `"tls": {"enabled": true, "server_name": "a.example", "insecure": true, "alpn": ["h2"], "utls": {"enabled": true, "fingerprint": "chrome"}}`
	for _, test := range []struct {
		name, options string
		want          map[string]interface{} // nil: no node
	}{
		{"https", tls, map[string]interface{}{}},
		{"quic", tls + `, "quic": true, "quic_congestion_control": "bbr"`, map[string]interface{}{"protocol": "quic"}},
		{"uot bool", tls + `, "udp_over_tcp": true`, map[string]interface{}{"udp": true, "udp-over-tcp": true}},
		{"uot object", tls + `, "udp_over_tcp": {"enabled": true, "version": 2}`, map[string]interface{}{"udp": true, "udp-over-tcp": true}},
		{"uot off", tls + `, "udp_over_tcp": {"enabled": false}`, map[string]interface{}{}},
		{"concurrency", tls + `, "insecure_concurrency": 2`, map[string]interface{}{"insecure-concurrency": 2}},
		{"bad concurrency", tls + `, "insecure_concurrency": -1`, map[string]interface{}{}},
		{"no tls", `"quic": false`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var outbound map[string]interface{}
			if err := json.Unmarshal([]byte("{"+base+", "+test.options+"}"), &outbound); err != nil {
				t.Fatal(err)
			}
			result, err := (&ClashService{}).ConvertToClashMeta(&[]map[string]interface{}{outbound}, "mode: rule\n")
			if err != nil {
				t.Fatal(err)
			}
			proxies := clashProxies(t, result)
			if test.want == nil {
				if len(proxies) != 0 {
					t.Fatalf("proxies = %v, want none", proxies)
				}
				return
			}
			if len(proxies) != 1 {
				t.Fatalf("proxies = %v, want one", proxies)
			}
			want := map[string]interface{}{"name": "n", "type": "naive", "server": "192.0.2.1", "port": 443,
				"username": "u", "password": "p", "tls": true, "sni": "a.example"}
			for key, value := range test.want {
				want[key] = value
			}
			for key, value := range want {
				if proxies[0][key] != value {
					t.Errorf("%s = %v, want %v", key, proxies[0][key], value)
				}
			}
			if len(proxies[0]) != len(want) {
				t.Errorf("proxy = %v, want only %v", proxies[0], want)
			}
		})
	}
}

// Mihomo's naive trusts a self-signed server only through ca. The file the
// certificate is read from may hold the key too, which must never go out.
func TestClashNaiveSelfSignedCertificate(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	selfSigned := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "vpn.example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"vpn.example"},
	}
	issued := *selfSigned
	issued.SerialNumber = big.NewInt(2)
	issuer := *selfSigned
	issuer.Subject = pkix.Name{CommonName: "some CA"}
	issuerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))

	for _, test := range []struct {
		name     string
		template *x509.Certificate
		parent   *x509.Certificate
		signer   *ecdsa.PrivateKey
		wantCA   bool
	}{
		{"self-signed", selfSigned, selfSigned, key, true},
		// Mihomo does not trust a lone issued leaf, so ca would only do harm.
		{"issued", &issued, &issuer, issuerKey, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			der, err := x509.CreateCertificate(rand.Reader, test.template, test.parent, &key.PublicKey, test.signer)
			if err != nil {
				t.Fatal(err)
			}
			certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
			server, _ := json.Marshal(map[string]interface{}{
				"enabled": true, "server_name": "vpn.example", "certificate": strings.Split(keyPEM+certPEM, "\n"),
			})
			clientTLS := map[string]interface{}{}
			if test.wantCA {
				clientTLS["certificate_public_key_sha256"] = []string{util.CertPublicKeySha256(certPEM)}
			}
			client, _ := json.Marshal(clientTLS)
			inbound := model.Inbound{
				Type: "naive", Tag: "n", TlsId: 1, Tls: &model.Tls{Server: server, Client: client},
				Options: json.RawMessage(`{"listen_port": 443}`), OutJson: json.RawMessage(`{}`), Addrs: json.RawMessage(`[]`),
			}
			if err := util.FillOutJson(&inbound, "192.0.2.1"); err != nil {
				t.Fatal(err)
			}
			inbounds := []*model.Inbound{&inbound}
			restorePinnedCertificates(inbounds)
			outbounds, _, err := (&JsonService{}).getOutbounds(json.RawMessage(`{"naive": {"username": "u", "password": "p"}}`), inbounds, "")
			if err != nil {
				t.Fatal(err)
			}
			result, err := (&ClashService{}).ConvertToClashMeta(outbounds, "mode: rule\n")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(result, "PRIVATE KEY") {
				t.Fatal("the private key was served")
			}
			proxies := clashProxies(t, result)
			if len(proxies) != 1 || proxies[0]["username"] != "u" {
				t.Fatalf("proxies = %v, want the naive inbound", proxies)
			}
			want := interface{}(nil)
			if test.wantCA {
				want = certPEM
			}
			if proxies[0]["ca"] != want {
				t.Fatalf("ca = %v, want %v", proxies[0]["ca"], want)
			}
		})
	}
}
