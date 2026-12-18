package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/op/go-logging"
)

// The s-ui logger is a nil pointer until it is initialised. The binary does
// that at startup, so the test binary has to do it as well.
func TestMain(m *testing.M) {
	logger.InitLogger(logging.ERROR)
	os.Exit(m.Run())
}

// Once a panel domain is set, a request for any other host must get the same
// 403 on every path. gin sends its trailing-slash redirect without running
// any middleware, so "<webPath>api/x/" used to answer 301 while every other
// path answered 403, and a scanner that did not know the domain could still
// tell that it had guessed the panel path.
func TestDomainTrailingSlash(t *testing.T) {
	// web/html is git-ignored and only holds the frontend once it has been
	// built. Without it initRouter has no template to parse.
	if _, err := fs.Stat(content, "html/index.html"); err != nil {
		t.Skip("web/html/index.html is not embedded: the frontend is not built")
	}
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
	domain := model.Setting{Key: "webDomain", Value: "panel.example"}
	if err := database.GetDB().Create(&domain).Error; err != nil {
		t.Fatal(err)
	}

	engine, err := NewServer().initRouter()
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, path, host string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Host = host
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w.Code
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/app/api/x"},
		{http.MethodGet, "/app/api/x/"},
		{http.MethodPost, "/app/api/x/"},
		{http.MethodGet, "/app/api/"},
		{http.MethodGet, "/app/apiv2/x/"},
		{http.MethodGet, "/app/assets"},
		{http.MethodGet, "/nope/api/x/"},
	} {
		if code := get(tc.method, tc.path, "203.0.113.7"); code != http.StatusForbidden {
			t.Errorf("%s %s for another host: status %d, want 403", tc.method, tc.path, code)
		}
	}

	// Control: the panel still answers on its own domain, so the 403s above
	// come from the domain check and not from a router with no routes.
	if code := get(http.MethodGet, "/app/login", "panel.example"); code != http.StatusOK {
		t.Errorf("GET /app/login for the panel domain: status %d, want 200", code)
	}
	// The panel's own domain keeps the redirect.
	if code := get(http.MethodGet, "/app/api/x/", "panel.example"); code != http.StatusMovedPermanently {
		t.Errorf("GET /app/api/x/ for the panel domain: status %d, want 301", code)
	}
}
