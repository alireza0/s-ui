package util

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/alireza0/s-ui/util/common"
	utls "github.com/refraction-networking/utls"
)

func CertPEMFromTLS(tlsConfig map[string]interface{}) string {
	if tlsConfig == nil {
		return ""
	}
	switch c := tlsConfig["certificate"].(type) {
	case string:
		if c != "" {
			return c
		}
	case []interface{}:
		lines := make([]string, 0, len(c))
		for _, l := range c {
			if s, ok := l.(string); ok {
				lines = append(lines, s)
			}
		}
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
	}
	if path, ok := tlsConfig["certificate_path"].(string); ok && path != "" {
		if data, err := ReadPEMFile(path); err == nil {
			return string(data)
		}
	}
	return ""
}

// maxPEMFileSize is the most a certificate or key file may hold. A whole chain
// together with its key comes to a few kilobytes.
const maxPEMFileSize = 1 << 20 // 1 MiB

// ReadPEMFile reads a certificate or key file whose path is nothing more than
// a stored string: an external subscription, an imported database or a TLS
// template supplies it just as an admin's typing does. os.ReadFile follows
// such a path to the end of whatever it names, and /dev/zero never ends, so a
// single subscription refresh or restored backup used to grow the process
// until it died. The path is checked before it is opened (opening a FIFO
// blocks): it has to be a regular file, not an empty one (procfs reports its
// streams that way) and no larger than the cap. The read is capped as well,
// since the size is only what stat claimed.
func ReadPEMFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxPEMFileSize {
		return nil, common.NewErrorf("%s is not a certificate or key file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, maxPEMFileSize))
}

// LoadX509KeyPair does what tls.LoadX509KeyPair does, with both files read
// through ReadPEMFile.
func LoadX509KeyPair(certFile, keyFile string) (tls.Certificate, error) {
	certPEM, err := ReadPEMFile(certFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM, err := ReadPEMFile(keyFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

// leafCertDER returns the DER bytes of the first certificate found in pemData,
// exactly as encoded and without parsing them.
func leafCertDER(pemData string) []byte {
	rest := []byte(pemData)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil
		}
		if block.Type == "CERTIFICATE" {
			return block.Bytes
		}
	}
}

func parseLeafCert(pemData string) *x509.Certificate {
	cert, err := x509.ParseCertificate(leafCertDER(pemData))
	if err != nil {
		return nil
	}
	return cert
}

// CertIsSelfSigned reports whether the leaf certificate in pemData is
// self-signed, i.e. its signature verifies against its own public key. Only
// self-signed certificates should be pinned via certificate_public_key_sha256;
// CA-signed certificates are validated normally.
func CertIsSelfSigned(pemData string) bool {
	cert := parseLeafCert(pemData)
	if cert == nil {
		return false
	}
	return cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// maxSelfSignedCertSize is the largest certificate SelfSignedCertPEM parses.
// See CertSha256Hex for what parsing an oversized one costs.
const maxSelfSignedCertSize = 16 << 10

// SelfSignedCertPEM returns the leaf certificate in pemData when it is
// self-signed, or "". The certificate is encoded anew instead of handing back
// pemData, which may be a file that holds the private key as well.
func SelfSignedCertPEM(pemData string) string {
	der := leafCertDER(pemData)
	if len(der) == 0 || len(der) > maxSelfSignedCertSize {
		return ""
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	if !CertIsSelfSigned(certPEM) {
		return ""
	}
	return certPEM
}

// CertPublicKeySha256 returns the base64-encoded SHA256 of the certificate's
// SubjectPublicKeyInfo (sing-box `certificate_public_key_sha256` / link pinSHA256).
func CertPublicKeySha256(pemData string) string {
	cert := parseLeafCert(pemData)
	if cert == nil {
		return ""
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// CertSha256Hex returns the lowercase hex SHA256 of the whole certificate (DER),
// matching `openssl x509 -fingerprint -sha256` and Clash/mihomo's `fingerprint`.
//
// The encoded bytes are hashed as they are and never parsed here. A node of an
// external subscription carries whatever certificate its provider chose, and
// parsing one stuffed with megabytes of empty subjectAltName URIs (two bytes
// of DER each, a url.URL each once parsed) used to cost hundreds of megabytes
// per Clash subscription request; a few at once took the whole process down.
func CertSha256Hex(pemData string) string {
	der := leafCertDER(pemData)
	if len(der) == 0 {
		return ""
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// tlsPingTimeout bounds each of the connect and the handshake of GetTlsPing.
var tlsPingTimeout = 10 * time.Second

func GetTlsPing(domain string, port string) (any, error) {
	if domain == "" {
		return "", common.NewError("domain is empty")
	}
	if port == "" {
		port = "443"
	}

	d := net.Dialer{Timeout: tlsPingTimeout}
	tcpConn, err := d.Dial("tcp", net.JoinHostPort(domain, port))
	if err != nil {
		return "", common.NewErrorf("Failed to dial tcp: %s", err)
	}
	// Closed on every path. This is reachable from an admin form, so a domain
	// that handshakes but serves no usable certificate used to leak a socket
	// per attempt.
	defer tcpConn.Close()
	// The dial timeout ends with the connect. A server that accepts and then
	// says nothing held the handshake, the socket and the request for as long
	// as it kept silent.
	_ = tcpConn.SetDeadline(time.Now().Add(tlsPingTimeout))

	tlsConn := utls.UClient(tcpConn, &utls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	}, utls.HelloChrome_Auto)
	err = tlsConn.Handshake()
	if err != nil {
		return "", common.NewErrorf("Failed to handshake: %s", err)
	}
	var leaf *x509.Certificate
	for _, cert := range tlsConn.ConnectionState().PeerCertificates {
		if len(cert.DNSNames) != 0 {
			leaf = cert
			break
		}
	}
	// A server that presents only certificates without a SAN leaves leaf nil,
	// and reading through it took the whole panel down from an admin form.
	if leaf == nil {
		return "", common.NewErrorf("%s presented no certificate with a subject alternative name", domain)
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	leafObj := map[string]string{
		"leafHash": base64.StdEncoding.EncodeToString(sum[:]),
	}

	return leafObj, nil

}
