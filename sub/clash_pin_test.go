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

// Links and the JSON subscription pin the certificate of a self-signed inbound.
// Clash stopped getting its fingerprint once a pinned out_json no longer held
// the certificate, so skip-cert-verify went out with nothing to verify against.
func TestClashPinsSelfSignedCertificate(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "vpn.example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"vpn.example"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))

	// Both halves as TlsService.Save stores them: the pin is in the client one.
	server, _ := json.Marshal(map[string]interface{}{
		"enabled": true, "server_name": "vpn.example", "certificate": strings.Split(certPEM, "\n"),
	})
	client, _ := json.Marshal(map[string]interface{}{
		"insecure": true, "certificate_public_key_sha256": []string{util.CertPublicKeySha256(certPEM)},
	})
	tls := model.Tls{Name: "self-signed", Server: server, Client: client}
	if err := db.Create(&tls).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{
		Type: "trojan", Tag: "trojan-tls", Enable: true, TlsId: tls.Id, Tls: &tls,
		Options: json.RawMessage(`{"listen_port": 443}`),
		OutJson: json.RawMessage(`{}`),
		Addrs:   json.RawMessage(`[]`),
	}
	if err := util.FillOutJson(&inbound, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Client{
		Name: "alice", Enable: true,
		Config:   json.RawMessage(`{"trojan": {"name": "alice", "password": "p"}}`),
		Inbounds: json.RawMessage(`[1]`),
		Links:    json.RawMessage(`[]`),
	}).Error; err != nil {
		t.Fatal(err)
	}

	result, _, err := (&ClashService{}).GetClash("alice")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(*result), &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Proxies) != 1 {
		t.Fatalf("proxies = %v, want the trojan inbound", config.Proxies)
	}
	proxy := config.Proxies[0]
	if proxy["skip-cert-verify"] != true || proxy["fingerprint"] != util.CertSha256Hex(certPEM) {
		t.Fatalf("skip-cert-verify = %v, fingerprint = %v, want the certificate pinned as %s",
			proxy["skip-cert-verify"], proxy["fingerprint"], util.CertSha256Hex(certPEM))
	}

	// A certificate beside the pin is an error to sing-box: none may show up here.
	result, _, err = (&JsonService{}).GetJson("alice", "")
	if err != nil {
		t.Fatal(err)
	}
	var singbox struct {
		Outbounds []map[string]interface{} `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(*result), &singbox); err != nil {
		t.Fatal(err)
	}
	for _, outbound := range singbox.Outbounds {
		if outbound["type"] != "trojan" {
			continue
		}
		outTls, _ := outbound["tls"].(map[string]interface{})
		if outTls["certificate_public_key_sha256"] == nil || outTls["certificate"] != nil {
			t.Fatalf("sing-box tls = %v, want the public key pin and no certificate", outTls)
		}
	}
}
