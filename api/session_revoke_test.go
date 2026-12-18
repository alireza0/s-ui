package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

// panelRequest makes a request as the panel's pages make theirs. It returns the
// status, the body, and the session cookie if the answer set one.
func panelRequest(t *testing.T, srv *httptest.Server, method, path string, form url.Values, cookie string) (int, string, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+"/api/"+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	setCookie := ""
	for _, c := range resp.Cookies() {
		if c.Name == "s-ui" && c.MaxAge >= 0 {
			setCookie = c.Name + "=" + c.Value
		}
	}
	return resp.StatusCode, string(body), setCookie
}

func login(t *testing.T, srv *httptest.Server, user, pass string) string {
	t.Helper()
	_, body, cookie := panelRequest(t, srv, http.MethodPost, "login", url.Values{"user": {user}, "pass": {pass}}, "")
	if cookie == "" {
		t.Fatalf("login as %s set no session cookie: %s", user, body)
	}
	return cookie
}

func loggedIn(t *testing.T, srv *httptest.Server, cookie string) bool {
	t.Helper()
	status, _, _ := panelRequest(t, srv, http.MethodGet, "users", nil, cookie)
	return status == http.StatusOK
}

// Telling the browser to drop its cookie does nothing about a copy of it: the
// cookie is signed and used to be all there was to a session. A logout, a
// change of the credentials and the admin reset of the CLI must each put an
// end to the copies as well.
func TestSessionEndsWithLogoutAndCredentialChange(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	t.Run("logout", func(t *testing.T) {
		copied := login(t, srv, "admin", "admin")
		other := login(t, srv, "admin", "admin")
		if !loggedIn(t, srv, copied) || !loggedIn(t, srv, other) {
			t.Fatal("a second login ended the first session")
		}
		panelRequest(t, srv, http.MethodGet, "logout", nil, copied)
		if loggedIn(t, srv, copied) {
			t.Error("the cookie still works after logout")
		}
		if !loggedIn(t, srv, other) {
			t.Error("logging out of one session ended another")
		}
	})

	t.Run("credential change", func(t *testing.T) {
		copied := login(t, srv, "admin", "admin")
		mine := login(t, srv, "admin", "admin")
		form := url.Values{"oldPass": {"admin"}, "newUsername": {"operator"}, "newPass": {"Tr0ub4dor-new"}}
		_, body, renewed := panelRequest(t, srv, http.MethodPost, "changePass", form, mine)
		if !strings.Contains(body, `"success":true`) {
			t.Fatalf("changePass: %s", body)
		}
		if loggedIn(t, srv, copied) {
			t.Error("a cookie for the old credentials still works after they changed")
		}
		if renewed == "" || !loggedIn(t, srv, renewed) {
			t.Fatal("the session that changed the credentials was not carried over")
		}
		// The new session has to be filed under the new name, or a second
		// change of password would not find the user it belongs to.
		form = url.Values{"oldPass": {"Tr0ub4dor-new"}, "newUsername": {"operator"}, "newPass": {"Tr0ub4dor-newer"}}
		if _, body, _ := panelRequest(t, srv, http.MethodPost, "changePass", form, renewed); !strings.Contains(body, `"success":true`) {
			t.Errorf("changePass with the carried-over session: %s", body)
		}
	})

	t.Run("cli reset", func(t *testing.T) {
		copied := login(t, srv, "operator", "Tr0ub4dor-newer")
		if err := (&service.UserService{}).UpdateFirstUser("admin", "An0ther-one"); err != nil {
			t.Fatal(err)
		}
		if loggedIn(t, srv, copied) {
			t.Error("the cookie still works after the admin reset")
		}
	})

	// After a restore there can be a session for a user the restored
	// database does not know. It ends with the next change of credentials.
	t.Run("session of a user that is gone", func(t *testing.T) {
		copied := login(t, srv, "admin", "An0ther-one")
		if err := database.GetDB().Model(&model.Session{}).Where("1 = 1").Update("username", "gone").Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.UserService{}).UpdateFirstUser("admin", "An0ther-one"); err != nil {
			t.Fatal(err)
		}
		if loggedIn(t, srv, copied) {
			t.Error("a session without a user outlived a change of credentials")
		}
	})
}

// sessionMaxAge was only an attribute of the cookie, a hint to the browser. A
// copy of the cookie was good for the 30 days its signature is accepted.
func TestSessionExpires(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	cookie := login(t, srv, "admin", "admin")
	if !loggedIn(t, srv, cookie) {
		t.Fatal("the session does not work to begin with")
	}
	expired := time.Now().Add(-time.Second).Unix()
	if err := database.GetDB().Model(&model.Session{}).Where("1 = 1").Update("expiry", expired).Error; err != nil {
		t.Fatal(err)
	}
	if loggedIn(t, srv, cookie) {
		t.Error("the cookie still works after the session expired")
	}

	// Expired rows are removed when somebody logs in.
	login(t, srv, "admin", "admin")
	var left int64
	if err := database.GetDB().Model(&model.Session{}).Where("expiry <= ?", expired).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d expired session(s) left after a login", left)
	}
}

// Failing to look a session up does not mean it has ended. A 401 makes the
// page sign itself out, and a restore, during which the database is closed for
// a moment, must not have that effect (#1374).
func TestSessionLookupFailureIsNotALogout(t *testing.T) {
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	cookie := login(t, srv, "admin", "admin")
	sqlDB, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.Close()

	if status, _, _ := panelRequest(t, srv, http.MethodGet, "users", nil, cookie); status != http.StatusServiceUnavailable {
		t.Errorf("status with the database closed = %d, want %d", status, http.StatusServiceUnavailable)
	}
	// Without a cookie no lookup is made, so none can fail.
	if status, _, _ := panelRequest(t, srv, http.MethodGet, "users", nil, ""); status != http.StatusUnauthorized {
		t.Errorf("status without a cookie = %d, want %d", status, http.StatusUnauthorized)
	}
}
