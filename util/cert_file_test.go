package util

import (
	"os"
	"path/filepath"
	"testing"
)

// A certificate path is only a stored string: an external subscription, an
// imported database or a TLS template can supply it. Read to the end of
// whatever it named, /dev/zero ran the process out of memory, so nothing but a
// regular file of a plausible size is read.
func TestReadPEMFileReadsOnlyPlausibleFiles(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	pemData := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	if err := os.WriteFile(certPath, []byte(pemData), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A sparse file, one byte past the cap, so no megabyte has to be written.
	hugePath := filepath.Join(dir, "huge.pem")
	if err := os.WriteFile(hugePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(hugePath, maxPEMFileSize+1); err != nil {
		t.Fatal(err)
	}

	data, err := ReadPEMFile(certPath)
	if err != nil || string(data) != pemData {
		t.Fatalf("ReadPEMFile(%s) = %q, %v", certPath, data, err)
	}
	if got := CertPEMFromTLS(map[string]interface{}{"certificate_path": certPath}); got != pemData {
		t.Errorf("CertPEMFromTLS with a certificate file = %q, want its content", got)
	}

	for name, path := range map[string]string{
		"device":    "/dev/zero",
		"directory": dir,
		"empty":     emptyPath,
		"oversized": hugePath,
		"missing":   filepath.Join(dir, "missing.pem"),
	} {
		t.Run(name, func(t *testing.T) {
			if data, err := ReadPEMFile(path); err == nil {
				t.Errorf("ReadPEMFile(%s) returned %d bytes, want an error", path, len(data))
			}
			if _, err := LoadX509KeyPair(path, path); err == nil {
				t.Errorf("LoadX509KeyPair(%s) must fail", path)
			}
			if got := CertPEMFromTLS(map[string]interface{}{"certificate_path": path}); got != "" {
				t.Errorf("CertPEMFromTLS read %d bytes from %s", len(got), path)
			}
		})
	}
}
