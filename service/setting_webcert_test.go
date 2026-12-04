package service

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
)

// writeCert writes a self-signed certificate for key into dir/name.
func writeCert(t *testing.T, dir, name string, key *ecdsa.PrivateKey) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeKey(t *testing.T, dir, name string) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return key, path
}

// The CLI is what an admin reaches for when the panel is down, so it must not
// store a pair the web server refuses to start on: half a pair, a missing file
// or a key that does not match the certificate.
func TestSetWebCertKeepsThePairUsable(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	s := SettingService{}
	dir := t.TempDir()
	keyA, keyAPath := writeKey(t, dir, "a.key")
	certA := writeCert(t, dir, "a.crt", keyA)
	certA2 := writeCert(t, dir, "a2.crt", keyA)
	_, keyBPath := writeKey(t, dir, "b.key")

	stored := func() (string, string) {
		cert, err := s.GetCertFile()
		if err != nil {
			t.Fatal(err)
		}
		key, err := s.GetKeyFile()
		if err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	expect := func(step, wantCert, wantKey string) {
		t.Helper()
		if cert, key := stored(); cert != wantCert || key != wantKey {
			t.Fatalf("%s: stored (%q, %q), want (%q, %q)", step, cert, key, wantCert, wantKey)
		}
	}

	if err := s.SetWebCert(certA, ""); err == nil {
		t.Fatal("a certificate without a key was accepted")
	}
	expect("half pair", "", "")

	if err := s.SetWebCert(certA, filepath.Join(dir, "missing.key")); err == nil {
		t.Fatal("a missing key file was accepted")
	}
	expect("missing file", "", "")

	if err := s.SetWebCert(certA, keyBPath); err == nil {
		t.Fatal("a key that does not match the certificate was accepted")
	}
	expect("mismatched pair", "", "")

	if err := s.SetWebCert(certA, keyAPath); err != nil {
		t.Fatalf("a matching pair: %v", err)
	}
	expect("matching pair", certA, keyAPath)

	// Renewing only the certificate keeps the stored key.
	if err := s.SetWebCert(certA2, ""); err != nil {
		t.Fatalf("certificate alone, key already stored: %v", err)
	}
	expect("certificate alone", certA2, keyAPath)

	// Swapping in a key the stored certificate does not match is refused.
	if err := s.SetWebCert("", keyBPath); err == nil {
		t.Fatal("a key that does not match the stored certificate was accepted")
	}
	expect("key alone, mismatched", certA2, keyAPath)

	if err := s.ClearWebCert(); err != nil {
		t.Fatal(err)
	}
	expect("cleared", "", "")
}
