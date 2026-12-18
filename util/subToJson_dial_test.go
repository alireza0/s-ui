package util

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/logger"
	"github.com/op/go-logging"
)

// The panel fetches an external subscription on behalf of anyone who requests
// the client's subscription and returns the body to them. Its provider must
// therefore not be able to steer that fetch to a service that only the panel's
// own host or network can reach.
func TestExternalFetchStaysOffInsideAddresses(t *testing.T) {
	logger.InitLogger(logging.ERROR) // a refused fetch writes a warning
	const secret = "internal only: secret"
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(secret))
	}))
	defer inside.Close()

	redirectTo := ""
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectTo != "" && r.URL.Path == "/sub" {
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("trojan://password@node.example.com:443#node"))
	}))
	defer provider.Close()

	// An address the operator typed is their decision, even a loopback one.
	if got := GetExternalLink(provider.URL + "/sub"); !strings.HasPrefix(got, "trojan://") {
		t.Fatalf("subscription at the address the operator named was not fetched: %q", got)
	}
	// The same holds for a redirect that does not leave that host and port.
	redirectTo = provider.URL + "/moved"
	if got := GetExternalLink(provider.URL + "/sub"); !strings.HasPrefix(got, "trojan://") {
		t.Fatalf("redirect within the named host was not followed: %q", got)
	}
	// A redirect to a different inside address is decided by the provider. It
	// must be refused even right after the operator's own subscription at that
	// address was fetched, when a connection to it could still be around.
	if got := GetExternalLink(inside.URL); got != secret {
		t.Fatalf("address the operator named was not fetched: %q", got)
	}
	redirectTo = inside.URL
	if got := GetExternalLink(provider.URL + "/sub"); got != "" {
		t.Fatalf("redirect to an inside address was followed: %q", got)
	}
	if _, err := GetExternalSub(provider.URL + "/sub"); err == nil {
		t.Fatal("redirect to an inside address was followed by GetExternalSub")
	}

	// What a name resolves to is up to the owner of its DNS, so a dial to an
	// inside address that the operator did not name fails in the dialer.
	address := strings.TrimPrefix(inside.URL, "http://")
	conn, err := dialExternal(context.Background(), "tcp", address)
	if err == nil {
		conn.Close()
		t.Fatal("dial to loopback that the operator did not name was allowed")
	}
	conn, err = dialExternal(context.WithValue(context.Background(), operatorAddress{}, address), "tcp", address)
	if err != nil {
		t.Fatalf("dial to the address the operator named was refused: %v", err)
	}
	conn.Close()
}

func TestIsPublicAddr(t *testing.T) {
	for address, want := range map[string]bool{
		"1.1.1.1":              true,
		"198.51.100.7":         true,
		"2606:4700:4700::1111": true,
		"127.0.0.1":            false,
		"127.8.8.8":            false,
		"0.0.0.0":              false,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.1.1":          false,
		"169.254.169.254":      false,
		"100.100.100.200":      false,
		"224.0.0.1":            false,
		"255.255.255.255":      false,
		"::":                   false,
		"::1":                  false,
		"::ffff:127.0.0.1":     false,
		"::ffff:10.0.0.1":      false,
		"::ffff:1.1.1.1":       true,
		"fe80::1%eth0":         false,
		"fd00::1":              false,
		"ff02::1":              false,
	} {
		if got := isPublicAddr(netip.MustParseAddr(address)); got != want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", address, got, want)
		}
	}
}
