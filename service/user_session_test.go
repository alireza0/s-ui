package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// The session is meant to last as long as its cookie: sessionMaxAge minutes,
// but no longer than the cookie's signature is accepted. A setting so large
// that the arithmetic overflows must not yield a session that is expired from
// the start, because then nobody gets past the login form.
func TestNewSessionLifetime(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	s := &UserService{}

	for _, tc := range []struct {
		maxAge int
		want   time.Duration
	}{
		{0, maxSessionLifetime},
		{5, 5 * time.Minute},
		{60 * 24 * 365, maxSessionLifetime},
		{1 << 62, maxSessionLifetime},
	} {
		token, err := s.NewSession("admin", tc.maxAge)
		if err != nil {
			t.Fatalf("sessionMaxAge %d: %v", tc.maxAge, err)
		}
		if user, err := s.SessionUser(token); err != nil || user != "admin" {
			t.Errorf("sessionMaxAge %d: the new session belongs to %q (%v), want admin", tc.maxAge, user, err)
		}
		session := &model.Session{}
		if err := database.GetDB().Where("token = ?", token).First(session).Error; err != nil {
			t.Fatal(err)
		}
		got := time.Until(time.Unix(session.Expiry, 0))
		if got > tc.want || got < tc.want-time.Minute {
			t.Errorf("sessionMaxAge %d: the session lasts %v, want %v", tc.maxAge, got.Round(time.Second), tc.want)
		}
	}
}
