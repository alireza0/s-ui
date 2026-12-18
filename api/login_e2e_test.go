package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/middleware"

	"net/http/httptest"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

const testSecret = "test-secret-not-used-anywhere-else"

// loginEngine wires the same pieces web.go does: the cookie session store with
// the shared options, and the cookie-authenticated api group behind the
// same-origin check.
func loginEngine(t *testing.T) *gin.Engine {
	t.Helper()
	return loginEngineWithSessionAge(t, 0)
}

func loginEngineWithSessionAge(t *testing.T, maxAgeMinutes int) *gin.Engine {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		}
	})

	engine := gin.New()
	engine.Use(sessions.Sessions("s-ui", NewSessionStore([]byte(testSecret), maxAgeMinutes)))

	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	return engine
}

func findSessionCookie(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == "s-ui" {
			return c
		}
	}
	t.Fatalf("no s-ui cookie in the login response (status %d, cookies %v)", resp.StatusCode, resp.Cookies())
	return nil
}

// The panel has to work on plain HTTP and on HTTPS, so the login path is walked
// in both. InitDB seeds admin/admin.
func TestLoginIssuesAUsableCookieInBothModes(t *testing.T) {
	testCases := []struct {
		name       string
		serve      func(http.Handler) *httptest.Server
		wantSecure bool
	}{
		{"http", httptest.NewServer, false},
		{"https", httptest.NewTLSServer, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.serve(loginEngine(t))
			defer srv.Close()

			jar, _ := cookiejar.New(nil)
			client := srv.Client()
			client.Jar = jar
			if transport, ok := client.Transport.(*http.Transport); ok && transport.TLSClientConfig != nil {
				transport.TLSClientConfig.InsecureSkipVerify = true
			} else {
				client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			}

			form := url.Values{"user": {"admin"}, "pass": {"admin"}}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", srv.URL)

			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("login request: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("login status = %d, want 200", resp.StatusCode)
			}

			c := findSessionCookie(t, resp)
			if !c.HttpOnly {
				t.Error("the session cookie is readable by script")
			}
			if c.SameSite != http.SameSiteStrictMode {
				t.Errorf("SameSite = %v, want Strict", c.SameSite)
			}
			if c.Secure != tc.wantSecure {
				t.Errorf("Secure = %v, want %v -- on %s a wrong value means the browser never sends the cookie back",
					c.Secure, tc.wantSecure, tc.name)
			}

			// The cookie has to actually authenticate the next request, which
			// is what a Secure flag set in HTTP mode would silently break.
			follow, err := http.NewRequest(http.MethodGet, srv.URL+"/api/settings", nil)
			if err != nil {
				t.Fatal(err)
			}
			follow.Header.Set("X-Requested-With", "XMLHttpRequest")
			resp2, err := client.Do(follow)
			if err != nil {
				t.Fatalf("follow-up request: %v", err)
			}
			defer resp2.Body.Close()

			body := make([]byte, 256)
			n, _ := resp2.Body.Read(body)
			if strings.Contains(string(body[:n]), "Invalid login") {
				t.Errorf("the session did not carry over to the next request: %s", body[:n])
			}
		})
	}
}

// backdate signs a session cookie again with a login time that lies age in the
// past. A cookie value is base64("timestamp|payload|mac"), and the mac is an
// HMAC-SHA256 over "name|timestamp|payload". The shortest lifetime that can be
// configured is a minute, too long for a test to sit through.
func backdate(t *testing.T, c *http.Cookie, age time.Duration) *http.Cookie {
	t.Helper()
	raw, err := base64.URLEncoding.DecodeString(c.Value)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(raw), "|", 3)
	if len(parts) != 3 {
		t.Fatalf("unexpected session cookie layout: %q", raw)
	}
	signed := strconv.FormatInt(time.Now().Add(-age).Unix(), 10) + "|" + parts[1]
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(c.Name + "|" + signed))
	value := append([]byte(signed+"|"), mac.Sum(nil)...)
	return &http.Cookie{Name: c.Name, Value: base64.URLEncoding.EncodeToString(value)}
}

// The session age the operator sets must bind the server too, not just be the
// Max-Age handed to the browser. Whoever holds a copy of the cookie -- out of
// a proxy log or a backed-up browser profile -- does not lose it when the
// browser expires its own, and the panel went on accepting that copy for 30
// days regardless of the setting.
func TestSessionAgeIsEnforcedByTheServer(t *testing.T) {
	const day = 24 * time.Hour

	testCases := []struct {
		name          string
		maxAgeMinutes int
		cookieAge     time.Duration
		want          int
	}{
		{"within the configured age", 10, 9 * time.Minute, http.StatusOK},
		{"past the configured age", 10, 11 * time.Minute, http.StatusUnauthorized},
		// 50000 minutes come to just short of 35 days.
		{"within an age above 30 days", 50000, 34 * day, http.StatusOK},
		{"past an age above 30 days", 50000, 35 * day, http.StatusUnauthorized},
		// Without a configured age the cookie lives in the browser until it
		// is closed, and the library's 30 days remain the server's limit.
		{"no age set, within 30 days", 0, 29 * day, http.StatusOK},
		{"no age set, past 30 days", 0, 31 * day, http.StatusUnauthorized},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(loginEngineWithSessionAge(t, tc.maxAgeMinutes))
			defer srv.Close()

			form := url.Values{"user": {"admin"}, "pass": {"admin"}}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", srv.URL)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("login request: %v", err)
			}
			defer resp.Body.Close()

			replay, err := http.NewRequest(http.MethodGet, srv.URL+"/api/users", nil)
			if err != nil {
				t.Fatal(err)
			}
			replay.Header.Set("X-Requested-With", "XMLHttpRequest")
			replay.AddCookie(backdate(t, findSessionCookie(t, resp), tc.cookieAge))
			resp2, err := srv.Client().Do(replay)
			if err != nil {
				t.Fatalf("replayed request: %v", err)
			}
			defer resp2.Body.Close()
			if resp2.StatusCode != tc.want {
				t.Errorf("a session cookie %v old got status %d, want %d", tc.cookieAge, resp2.StatusCode, tc.want)
			}
		})
	}
}

// A cross-site page can make the browser post with the session cookie attached.
// What it cannot do is forge the Origin, or set a custom header without the
// panel answering a CORS preflight it never answers.
func TestSameOriginGuardsStateChangingRequests(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")

	testCases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"same origin", map[string]string{"Origin": srv.URL}, http.StatusOK},
		{"same origin via referer", map[string]string{"Referer": srv.URL + "/app/"}, http.StatusOK},
		{"no headers but the xhr marker", map[string]string{"X-Requested-With": "XMLHttpRequest"}, http.StatusOK},
		{"foreign origin", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"foreign referer", map[string]string{"Referer": "https://evil.example/x"}, http.StatusForbidden},
		{"nothing at all", nil, http.StatusForbidden},
		{"origin with the host as a prefix", map[string]string{"Origin": "http://" + host + ".evil.example"}, http.StatusForbidden},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"user": {"nobody"}, "pass": {"nothing"}}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// Reads are not blocked: the guard only covers requests that change something.
func TestSameOriginAllowsReads(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/api/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Error("a GET was rejected by the same-origin guard")
	}
}

// Anyone who can reach the panel can post a login form, so the handler stops
// reading it at maxLoginBody in every encoding. Each case hides working
// credentials beyond that point: if they log in, the body was read too far.
func TestLoginBodyIsLimited(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	login := func(t *testing.T, contentType string, body string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Origin", srv.URL)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("login request: %v", err)
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(answer)
	}

	padding := strings.Repeat("A", maxLoginBody)
	credentials := "--b\r\nContent-Disposition: form-data; name=\"user\"\r\n\r\nadmin\r\n" +
		"--b\r\nContent-Disposition: form-data; name=\"pass\"\r\n\r\nadmin\r\n--b--\r\n"

	testCases := []struct {
		name        string
		contentType string
		body        string
	}{
		{"urlencoded", "application/x-www-form-urlencoded",
			"x=" + padding + "&user=admin&pass=admin"},
		{"multipart value", "multipart/form-data; boundary=b",
			"--b\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\n" + padding + "\r\n" + credentials},
		{"multipart file", "multipart/form-data; boundary=b",
			"--b\r\nContent-Disposition: form-data; name=\"x\"; filename=\"x\"\r\n\r\n" + padding + "\r\n" + credentials},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if answer := login(t, tc.contentType, tc.body); !strings.Contains(answer, `"success":false`) {
				t.Errorf("credentials beyond the first %d bytes were accepted: %s", maxLoginBody, answer)
			}
		})
	}

	// A login of normal size must still work. It also resets the failures the
	// cases above recorded for this address, so that they do not accumulate
	// towards the lockout shared by every test in the package, and it shows
	// that those refusals were not the lockout answering.
	if answer := login(t, "application/x-www-form-urlencoded", "user=admin&pass=admin"); !strings.Contains(answer, `"success":true`) {
		t.Errorf("a login of normal size was refused: %s", answer)
	}
}

// checkOutbound is a GET, but it has the server connect to an address taken
// from the query, so it gets the treatment of a POST. SameSite is no help: a
// sibling subdomain, or another port of the panel's host, is the same site, and
// an image loaded from such a page arrives with the session cookie.
func TestSameOriginGuardsCheckOutbound(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := srv.Client()
	client.Jar = jar

	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	login, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", srv.URL)
	resp, err := client.Do(login)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", resp.StatusCode)
	}

	// Same host as the panel, but a port it does not listen on.
	panel, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	otherPort := "http://" + net.JoinHostPort(panel.Hostname(), "1")

	testCases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"the panel's own xhr", map[string]string{"X-Requested-With": "XMLHttpRequest", "Referer": srv.URL + "/app/"}, http.StatusOK},
		{"the xhr marker alone", map[string]string{"X-Requested-With": "XMLHttpRequest"}, http.StatusOK},
		{"image on a sibling subdomain", map[string]string{"Referer": "http://blog.example.test/"}, http.StatusForbidden},
		{"image on another port of the same host", map[string]string{"Referer": otherPort + "/"}, http.StatusForbidden},
		{"image with the referer withheld", nil, http.StatusForbidden},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/checkOutbound?tag=direct&link=http%3A%2F%2F127.0.0.1%3A1%2F", nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}
