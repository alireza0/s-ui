package util

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"
)

// selfSignedPEM creates a self-signed certificate carrying the given number of
// empty subjectAltName URIs and returns it both as PEM text and as DER.
func selfSignedPEM(t *testing.T, emptyURIs int) (certPEM string, der []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	for i := 0; i < emptyURIs; i++ {
		tmpl.URIs = append(tmpl.URIs, &url.URL{})
	}
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), der
}

// A node of an external subscription brings the certificate its provider sent,
// as large as the answer allows. An empty subjectAltName URI is two bytes of
// DER but a whole url.URL after parsing, so megabytes of them used to cost
// hundreds of megabytes per Clash subscription request and killed the process.
// Parsing the one below allocates once per URI; hashing only decodes the PEM.
func TestCertSha256HexDoesNotParseTheCertificate(t *testing.T) {
	certPEM, der := selfSignedPEM(t, 40000)
	sum := sha256.Sum256(der)
	want := hex.EncodeToString(sum[:])

	// The way the Clash subscription gets it: out of a node's tls object.
	tls := map[string]interface{}{"enabled": true, "certificate": []interface{}{certPEM}}
	if fp := CertSha256Hex(CertPEMFromTLS(tls)); fp != want {
		t.Errorf("CertSha256Hex = %q, want %s", fp, want)
	}
	if allocs := testing.AllocsPerRun(5, func() { CertSha256Hex(certPEM) }); allocs > 100 {
		t.Errorf("CertSha256Hex made %.0f allocations for a certificate with 40000 URIs, want no more than 100", allocs)
	}
}

func TestCertFingerprints(t *testing.T) {
	certPEM, der := selfSignedPEM(t, 0)
	other, _ := selfSignedPEM(t, 0)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	fingerprint := hex.EncodeToString(sum[:])
	sum = sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	pin := base64.StdEncoding.EncodeToString(sum[:])

	// Only the first certificate matters, no matter what comes after it.
	for _, text := range []string{certPEM, certPEM + other} {
		if fp := CertSha256Hex(text); fp != fingerprint {
			t.Errorf("CertSha256Hex = %q, want %s", fp, fingerprint)
		}
		if got := CertPublicKeySha256(text); got != pin {
			t.Errorf("CertPublicKeySha256 = %q, want %s", got, pin)
		}
		if !CertIsSelfSigned(text) {
			t.Error("CertIsSelfSigned = false, want true")
		}
	}

	for _, text := range []string{"", "not a certificate", "-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"} {
		if fp := CertSha256Hex(text); fp != "" {
			t.Errorf("CertSha256Hex(%q) = %q, want none", text, fp)
		}
		if got := CertPublicKeySha256(text); got != "" {
			t.Errorf("CertPublicKeySha256(%q) = %q, want none", text, got)
		}
		if CertIsSelfSigned(text) {
			t.Errorf("CertIsSelfSigned(%q) = true, want false", text)
		}
	}
}
