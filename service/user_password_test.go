package service

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestPasswordStrengthWarning(t *testing.T) {
	for _, tc := range []struct {
		password string
		weak     bool
	}{
		{"admin", true},
		{"short1A", true},
		{"alllowercase1", true},
		{"ALLUPPERCASE1", true},
		{"NoDigitsHere", true},
		{"Strong1Password", false},
		{" Spaced 1Pass ", false},
	} {
		if got := PasswordStrengthWarning(tc.password) != ""; got != tc.weak {
			t.Errorf("%q: weak=%v, want %v", tc.password, got, tc.weak)
		}
	}
}

// Once a password change has been answered, a changePass that passed its own
// check earlier must not be stored on top of it: requests that "changed" the
// old password to itself kept it alive and reverted the confirmed change.
func TestChangePassIsNotUndoneByOneInFlight(t *testing.T) {
	settingTestDB(t)
	s := &UserService{}
	const stolen, replaced = "Stolen1Password", "Replaced1Password"
	if err := s.UpdateFirstUser("admin", stolen); err != nil {
		t.Fatal(err)
	}

	// The callers holding on to the old password. Several of them, so that
	// at any moment one sits between its check and its write. They give up
	// as soon as the real change has got its answer.
	var answered atomic.Bool
	started := make(chan struct{})
	var once sync.Once
	underway := func() { once.Do(func() { close(started) }) }
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer underway()
			for !answered.Load() && s.ChangePass("admin", stolen, "admin", stolen) == nil {
				underway()
			}
		}()
	}
	<-started
	err := s.ChangePass("admin", stolen, "admin", replaced)
	answered.Store(true)
	wg.Wait()
	if err != nil {
		t.Fatalf("the change was refused: %v", err)
	}

	if s.CheckUser("admin", replaced, "127.0.0.1") == nil {
		t.Error("the password the change stored is not accepted")
	}
	if s.CheckUser("admin", stolen, "127.0.0.1") != nil {
		t.Error("the replaced password is still accepted")
	}
}
