package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

// importTestServer wires the router like loginEngine, but opens the database
// at the path importdb overwrites. The running database knows only
// previousToken; the backup that is returned knows only importedToken.
func importTestServer(t *testing.T, previousToken, importedToken string) (*httptest.Server, []byte) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("on Windows importdb restarts the panel by killing its own process")
	}
	// Three seconds after an import the process, here the test binary, gets SIGHUP.
	signal.Ignore(syscall.SIGHUP)

	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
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
		t.Fatalf("looking up the seeded admin: %v", err)
	}
	// Without a version row the import would replay every migration on the backup.
	if err := database.GetDB().Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	imported := &model.Tokens{Token: importedToken, Desc: "only in the backup", UserId: admin.Id}
	if err := database.GetDB().Create(imported).Error; err != nil {
		t.Fatalf("creating the token of the backup: %v", err)
	}
	backup, err := database.GetDb("")
	if err != nil {
		t.Fatalf("exporting the backup: %v", err)
	}
	if err := database.GetDB().Delete(imported).Error; err != nil {
		t.Fatal(err)
	}
	previous := &model.Tokens{Token: previousToken, Desc: "missing from the backup", UserId: admin.Id}
	if err := database.GetDB().Create(previous).Error; err != nil {
		t.Fatalf("creating the previous token: %v", err)
	}

	engine := gin.New()
	store := cookie.NewStore([]byte("test-secret-not-used-anywhere-else"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))

	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)

	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, backup
}

func tokenAccepted(t *testing.T, srv *httptest.Server, token string) bool {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/apiv2/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("status request: %v", err)
	}
	defer resp.Body.Close()

	var body Msg
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding the status response: %v", err)
	}
	return body.Success
}

func adminSession(t *testing.T, srv *httptest.Server) *http.Cookie {
	t.Helper()
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	return findSessionCookie(t, resp)
}

// importBackup posts backup to path as the multipart upload the panel sends
// when restoring; auth puts the caller's credentials on the request.
func importBackup(t *testing.T, srv *httptest.Server, path string, backup []byte, auth func(*http.Request)) {
	t.Helper()
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	part, err := form.CreateFormFile("db", "s-ui.db")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(backup)
	form.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+path, &upload)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	auth(req)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("import request: %v", err)
	}
	defer resp.Body.Close()

	var body Msg
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding the import response (status %d): %v", resp.StatusCode, err)
	}
	if !body.Success {
		t.Fatalf("the import was refused: %s", body.Msg)
	}
}

// importdb puts another database under the running panel and restarts it only
// a few seconds later. The token API used to keep the token list of the old
// database until that restart, so a token the import had removed could still
// fetch getdb and leave with the imported database, its tokens included.
func TestImportDbReplacesTheApiTokens(t *testing.T) {
	const previousToken = "token-of-the-previous-database!!"
	const importedToken = "token-of-the-imported-database!!"

	testCases := []struct {
		name string
		path string
		auth func(t *testing.T, srv *httptest.Server) func(*http.Request)
	}{
		{"session api", "/api/importdb", func(t *testing.T, srv *httptest.Server) func(*http.Request) {
			session := adminSession(t, srv)
			return func(req *http.Request) { req.AddCookie(session) }
		}},
		{"token api", "/apiv2/importdb", func(t *testing.T, srv *httptest.Server) func(*http.Request) {
			return func(req *http.Request) { req.Header.Set("Token", previousToken) }
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv, backup := importTestServer(t, previousToken, importedToken)

			if !tokenAccepted(t, srv, previousToken) || tokenAccepted(t, srv, importedToken) {
				t.Fatal("setup: only the previous token should be accepted before the import")
			}

			importBackup(t, srv, tc.path, backup, tc.auth(t, srv))

			if tokenAccepted(t, srv, previousToken) {
				t.Error("a token missing from the imported database is still accepted after the import")
			}
			if !tokenAccepted(t, srv, importedToken) {
				t.Error("a token of the imported database is refused after the import")
			}
		})
	}
}
