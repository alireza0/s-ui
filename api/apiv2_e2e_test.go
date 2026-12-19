package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func apiv2TestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "test.db")
	if err := database.InitDB(dbPath); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		}
	})

	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatalf("finding seeded admin user: %v", err)
	}

	testToken := "test-valid-api-token-32-chars!!"
	tokenRecord := &model.Tokens{
		Token:  testToken,
		Desc:   "e2e-testing-token",
		Expiry: 0,
		UserId: admin.Id,
	}
	if err := database.GetDB().Create(tokenRecord).Error; err != nil {
		t.Fatalf("seeding test token: %v", err)
	}

	engine := gin.New()
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	apiv2.ReloadTokens()

	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)

	return srv, testToken
}

func TestAPIv2TokenAuthentication(t *testing.T) {
	srv, validToken := apiv2TestServer(t)

	testCases := []struct {
		name        string
		token       string
		sendHeader  bool
		wantSuccess bool
	}{
		{"missing token header", "", false, false},
		{"empty token", "", true, false},
		{"invalid token", "wrong-secret-token", true, false},
		{"valid token", validToken, true, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/apiv2/status", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.sendHeader {
				req.Header.Set("Token", tc.token)
			}

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			var body Msg
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decoding response body: %v", err)
			}

			if body.Success != tc.wantSuccess {
				t.Errorf("body.Success = %v, want %v (msg: %s)", body.Success, tc.wantSuccess, body.Msg)
			}
		})
	}
}

func TestAPIv2UnknownActionHandling(t *testing.T) {
	srv, validToken := apiv2TestServer(t)

	testCases := []struct {
		name   string
		method string
		path   string
	}{
		{"unknown GET action", http.MethodGet, "/apiv2/unknownAction123"},
		{"unknown POST action", http.MethodPost, "/apiv2/unknownAction123"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Token", validToken)

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			var body Msg
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decoding response: %v", err)
			}

			if body.Success {
				t.Error("expected success: false for unknown action")
			}
			if !strings.Contains(body.Msg, "unknown action") {
				t.Errorf("expected error message to mention 'unknown action', got %q", body.Msg)
			}
		})
	}
}

func TestAPIv2CoreGetActions(t *testing.T) {
	srv, validToken := apiv2TestServer(t)

	actions := []string{
		"/apiv2/status",
		"/apiv2/clients",
		"/apiv2/config",
		"/apiv2/inbounds",
		"/apiv2/outbounds",
		"/apiv2/tls",
		"/apiv2/users",
		"/apiv2/settings",
		"/apiv2/stats",
	}

	for _, path := range actions {
		t.Run(path, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Token", validToken)

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("request to %s failed: %v", path, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s HTTP status = %d, want 200", path, resp.StatusCode)
			}

			var body Msg
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decoding %s response: %v", path, err)
			}

			if !body.Success {
				t.Errorf("%s returned success: false, msg: %s", path, body.Msg)
			}
		})
	}
}

// Every addToken and deleteToken request reloads the token list on its own
// goroutine, so two reloads can run at once. A reload that read the table
// before a deletion used to be able to install its list after the reload that
// followed the deletion, and the deleted token then stayed valid until the
// next token change or a restart.
func TestAPIv2OverlappingReloadsDoNotRestoreDeletedToken(t *testing.T) {
	_, token := apiv2TestServer(t)
	a := NewAPIv2Handler(gin.New().Group("/apiv2"))
	accepted := func() bool {
		return a.findUsername(ctxFor(t, false, "192.0.2.1:1234", map[string]string{"Token": token})) != ""
	}
	if !accepted() {
		t.Fatal("the seeded token is not accepted")
	}

	// Stop the first reload once it has read the table and before it installs
	// what it read. Only the first read of tokens is stopped.
	read, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	err := database.GetDB().Callback().Query().After("gorm:query").Register("test:hold_reload", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" && held.CompareAndSwap(false, true) {
			close(read)
			<-release
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	first, second := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(first)
		a.ReloadTokens()
	}()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Fatal("the first reload did not read the tokens")
	}

	if err := database.GetDB().Where("token = ?", token).Delete(&model.Tokens{}).Error; err != nil {
		t.Fatalf("deleting the token: %v", err)
	}
	go func() {
		defer close(second)
		a.ReloadTokens()
	}()
	// Give the second reload time to finish. If reloads are serialised it is
	// still waiting for the first one when the time is up; if they are not, it
	// has installed the empty list by now and the first one overwrites it.
	select {
	case <-second:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-first
	<-second

	if accepted() {
		t.Error("a deleted token is accepted again after two overlapping reloads")
	}
}

// revokeOnRead removes every token the first time somebody reads from it.
type revokeOnRead struct {
	io.Reader
	a    *APIv2Handler
	read bool
}

func (r *revokeOnRead) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		database.GetDB().Where("1 = 1").Delete(&model.Tokens{})
		r.a.ReloadTokens()
	}
	return r.Reader.Read(p)
}

// The token API checks the token when the request headers arrive, while the
// client chooses when the body is finished. A token deleted between the two
// must not be accepted once the body is complete, and after that second check
// no action may return to the body for more.
func TestAPIv2TokenIsCheckedAgainAfterTheBody(t *testing.T) {
	const (
		urlencoded = "application/x-www-form-urlencoded"
		multipart  = "multipart/form-data; boundary=B"
		upload     = "--B\r\nContent-Disposition: form-data; name=\"db\"; filename=\"s-ui.db\"\r\n\r\nnot a database\r\n--B--\r\n"
	)
	// A leading part whose header cannot be parsed, padded beyond what the
	// multipart reader buffers ahead, so that a second parse would start at
	// the part behind it.
	broken := "--B\r\nnot a header\r\n\r\n" + strings.Repeat("padding\r\n", 1024)

	// The tokens disappear the moment a handler reads past `sent`. By then the
	// request is behind checkToken, exactly as it is for a client that keeps
	// the rest of its body to itself.
	testCases := []struct {
		name        string
		action      string
		contentType string
		sent        string
		held        string
		wantRevoked bool
	}{
		{"form", "linkConvert", urlencoded, "", "link=not-a-link", true},
		{"upload", "importdb", multipart, "", upload, true},
		{"upload behind a part that does not parse", "importdb", multipart, broken, upload, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, validToken := apiv2TestServer(t)
			engine := gin.New()
			a := NewAPIv2Handler(engine.Group("/apiv2"))

			post := func(body io.Reader) Msg {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/apiv2/"+tc.action, body)
				req.Header.Set("Token", validToken)
				req.Header.Set("Content-Type", tc.contentType)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)
				var msg Msg
				if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
					t.Fatalf("decoding response %q: %v", w.Body.String(), err)
				}
				return msg
			}

			if msg := post(strings.NewReader(tc.held)); strings.Contains(msg.Msg, "invalid token") {
				t.Fatalf("valid token refused: %q", msg.Msg)
			}

			held := &revokeOnRead{Reader: strings.NewReader(tc.held), a: a}
			msg := post(io.MultiReader(strings.NewReader(tc.sent), held))
			if msg.Success {
				t.Errorf("request was carried out: %+v", msg)
			}
			if held.read != tc.wantRevoked {
				t.Fatalf("rest of the body read = %v, want %v (msg: %q)", held.read, tc.wantRevoked, msg.Msg)
			}
			if tc.wantRevoked && !strings.Contains(msg.Msg, "invalid token") {
				t.Errorf("token deleted before the body was complete was still accepted: %q", msg.Msg)
			}
		})
	}
}
