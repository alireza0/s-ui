package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestDomainValidator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		domain, host string
		code         int
	}{
		{"panel.example", "panel.example", http.StatusOK},
		{"panel.example", "panel.example:2095", http.StatusOK},
		{"Panel.Example", "panel.example:2095", http.StatusOK},
		{"panel.example", "other.example:2095", http.StatusForbidden},
		{"192.0.2.1", "192.0.2.1:2095", http.StatusOK},
		{"2001:db8::1", "[2001:db8::1]:2095", http.StatusOK},
		// On the default port the IPv6 host has no port, only brackets.
		{"2001:db8::1", "[2001:db8::1]", http.StatusOK},
		{"2001:db8::1", "[2001:db8::2]", http.StatusForbidden},
		// A domain saved with brackets is the same address.
		{"[2001:db8::1]", "[2001:db8::1]:2095", http.StatusOK},
		{"[2001:db8::1]", "[2001:db8::1]", http.StatusOK},
		// An address matches in any spelling, as the TLS check does.
		{"2001:DB8:0::1", "[2001:db8::1]:2095", http.StatusOK},
		{"192.0.2.1", "192.0.2.10:2095", http.StatusForbidden},
		{"192.0.2.1", "panel.example", http.StatusForbidden},
	} {
		engine := gin.New()
		engine.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = tc.host
		w := httptest.NewRecorder()
		DomainValidator(tc.domain, engine).ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Errorf("domain %q, Host %q: got %d, want %d", tc.domain, tc.host, w.Code, tc.code)
		}
	}
}

// gin sends its trailing-slash redirect without running any middleware, so
// a request for another host has to be refused before the router sees it: a
// 301 where everything else gets 403 tells a scanner that the path exists.
// The redirect itself stays for the right host.
func TestDomainValidatorTrailingSlash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/app/:action", func(c *gin.Context) { c.Status(http.StatusOK) })
	handler := DomainValidator("panel.example", engine)
	for _, tc := range []struct {
		host string
		code int
	}{
		{"203.0.113.7", http.StatusForbidden},
		{"panel.example", http.StatusMovedPermanently},
	} {
		req := httptest.NewRequest(http.MethodGet, "/app/x/", nil)
		req.Host = tc.host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Errorf("Host %q: got %d, want %d", tc.host, w.Code, tc.code)
		}
	}
}
