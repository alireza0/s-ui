package middleware

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The host is only a part of an origin: https://panel and http://panel carry
// the same one. Once the panel is known to be reached over HTTPS, a page on
// the http:// twin must not pass as the panel's own.
func TestSameOriginComparesTheSchemeOverHTTPS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/", SameOrigin(), func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, tc := range []struct {
		name    string
		tls     bool
		host    string
		headers map[string]string
		code    int
	}{
		{"https page, panel's own TLS", true, "panel.example",
			map[string]string{"Origin": "https://panel.example"}, http.StatusOK},
		{"http page, panel's own TLS", true, "panel.example",
			map[string]string{"Origin": "http://panel.example"}, http.StatusForbidden},
		{"http page via referer, panel's own TLS", true, "panel.example",
			map[string]string{"Referer": "http://panel.example/app/"}, http.StatusForbidden},
		// With an explicit port both schemes give the very same host:port.
		{"https page, panel's own TLS, other port", true, "panel.example:2095",
			map[string]string{"Origin": "https://panel.example:2095"}, http.StatusOK},
		{"http page, panel's own TLS, other port", true, "panel.example:2095",
			map[string]string{"Origin": "http://panel.example:2095"}, http.StatusForbidden},

		{"https page, proxy's TLS", false, "panel.example",
			map[string]string{"Origin": "https://panel.example", "X-Forwarded-Proto": "https"}, http.StatusOK},
		{"http page, proxy's TLS", false, "panel.example",
			map[string]string{"Origin": "http://panel.example", "X-Forwarded-Proto": "https"}, http.StatusForbidden},

		// No sign of HTTPS at all. A plain-HTTP panel, and one behind a proxy
		// that does not forward the scheme, have to go on accepting these.
		{"http page, plain panel", false, "panel.example:2095",
			map[string]string{"Origin": "http://panel.example:2095"}, http.StatusOK},
		{"http page, proxy reporting http", false, "panel.example",
			map[string]string{"Origin": "http://panel.example", "X-Forwarded-Proto": "http"}, http.StatusOK},
		{"https page, proxy's TLS not forwarded", false, "panel.example",
			map[string]string{"Origin": "https://panel.example"}, http.StatusOK},

		// Sec-Fetch-Site, for the browsers that send it.
		{"browser says same-origin", false, "panel.example",
			map[string]string{"Origin": "https://panel.example", "Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		{"browser says none", false, "panel.example",
			map[string]string{"Origin": "https://panel.example", "Sec-Fetch-Site": "none"}, http.StatusOK},
		{"browser says same-site, proxy's TLS not forwarded", false, "panel.example",
			map[string]string{"Origin": "http://panel.example", "Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		{"browser says cross-site, proxy's TLS not forwarded", false, "panel.example",
			map[string]string{"Origin": "http://panel.example", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"browser says same-site, xhr marker only", false, "panel.example",
			map[string]string{"X-Requested-With": "XMLHttpRequest", "Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Host = tc.host
		if tc.tls {
			req.TLS = &tls.ConnectionState{}
		}
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Errorf("%s: got %d, want %d", tc.name, w.Code, tc.code)
		}
	}
}
