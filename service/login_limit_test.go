package service

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetLoginState() {
	loginMu.Lock()
	loginAttempts = map[string]*loginFailures{}
	lastSweep = time.Time{}
	loginMu.Unlock()
}

// bcrypt alone is not a rate limit. A single host could run guesses for as long
// as it liked, and nothing in the log told that apart from ordinary traffic.
func TestLockoutAfterRepeatedFailures(t *testing.T) {
	resetLoginState()
	const ip = "203.0.113.7"

	for i := 1; i < maxLoginFailures; i++ {
		if NoteLoginFailure(ip) {
			t.Fatalf("locked out after %d failures, before the limit of %d", i, maxLoginFailures)
		}
		if locked, _ := LoginLockedOut(ip); locked {
			t.Fatalf("locked out after %d failures", i)
		}
	}

	if !NoteLoginFailure(ip) {
		t.Fatalf("the %dth failure did not trip the lockout", maxLoginFailures)
	}
	locked, remaining := LoginLockedOut(ip)
	if !locked {
		t.Fatal("not locked out after reaching the limit")
	}
	if remaining <= 0 || remaining > loginLockout {
		t.Errorf("remaining = %v, want between 0 and %v", remaining, loginLockout)
	}
}

// The limit counts addresses, not usernames. Counting usernames would let
// anyone lock the operator out of their own panel from somewhere else.
func TestLockoutIsPerAddress(t *testing.T) {
	resetLoginState()
	for i := 0; i < maxLoginFailures; i++ {
		NoteLoginFailure("203.0.113.7")
	}
	if locked, _ := LoginLockedOut("203.0.113.7"); !locked {
		t.Fatal("the offending address was not locked out")
	}
	if locked, _ := LoginLockedOut("198.51.100.4"); locked {
		t.Error("an unrelated address was locked out")
	}
}

// A successful login clears the record, so an operator who mistypes twice and
// then gets it right does not carry those failures around.
func TestSuccessClearsFailures(t *testing.T) {
	resetLoginState()
	const ip = "203.0.113.7"
	NoteLoginFailure(ip)
	NoteLoginFailure(ip)
	NoteLoginSuccess(ip)

	loginMu.Lock()
	_, present := loginAttempts[ip]
	loginMu.Unlock()
	if present {
		t.Error("failures survived a successful login")
	}
}

// The lockout has to end by itself, and end fully: coming back with the counter
// still at the limit would re-lock on the next single failure.
func TestLockoutExpires(t *testing.T) {
	resetLoginState()
	const ip = "203.0.113.7"
	for i := 0; i < maxLoginFailures; i++ {
		NoteLoginFailure(ip)
	}

	loginMu.Lock()
	loginAttempts[ip].lockedAt = time.Now().Add(-loginLockout - time.Minute)
	loginMu.Unlock()

	if locked, _ := LoginLockedOut(ip); locked {
		t.Fatal("still locked out after the window passed")
	}
	if NoteLoginFailure(ip) {
		t.Error("a single failure after the lockout expired locked the address again")
	}
}

// Failures spread over weeks are someone mistyping, not an attack.
func TestOldFailuresDoNotAccumulate(t *testing.T) {
	resetLoginState()
	const ip = "203.0.113.7"

	for i := 0; i < maxLoginFailures-1; i++ {
		NoteLoginFailure(ip)
	}
	loginMu.Lock()
	loginAttempts[ip].last = time.Now().Add(-loginFailureTTL - time.Minute)
	loginMu.Unlock()

	if NoteLoginFailure(ip) {
		t.Error("a failure long after the previous ones tripped the lockout")
	}
}

// An IPv6 host is routed a /64 at the least and chooses the low 64 bits of
// each source address. With one counter per full address it could send every
// guess from a new one, no counter reached the limit and it was never locked
// out.
func TestLockoutCountsIPv6BySlash64(t *testing.T) {
	resetLoginState()
	for i := 1; i < maxLoginFailures; i++ {
		if NoteLoginFailure(fmt.Sprintf("2001:db8:bbbb:2::%x", i)) {
			t.Fatalf("locked out after %d failures, before the limit of %d", i, maxLoginFailures)
		}
	}
	if !NoteLoginFailure("2001:db8:bbbb:2::ffff") {
		t.Fatalf("the %dth failure from one /64 did not trip the lockout", maxLoginFailures)
	}
	if locked, _ := LoginLockedOut("2001:db8:bbbb:2:1234:5678:9abc:def0"); !locked {
		t.Fatal("an unused address of the offending /64 was not locked out")
	}
	if locked, _ := LoginLockedOut("2001:db8:bbbb:3::1"); locked {
		t.Error("the /64 next to the offending one was locked out")
	}
}

// The key of an address must not depend on how the address is spelled, and an
// IPv4 address that arrives IPv4-mapped must keep a key of its own rather than
// share one with every other mapped address.
func TestLoginKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7":          "203.0.113.7",
		"::ffff:203.0.113.7":   "203.0.113.7",
		"::ffff:198.51.100.4":  "198.51.100.4",
		"2001:db8:bbbb:2::1":   "2001:db8:bbbb:2::/64",
		"2001:DB8:BBBB:2:0::9": "2001:db8:bbbb:2::/64",
		"fe80::1%eth0":         "fe80::/64",
		"::1":                  "::/64",
		"":                     "",
		"not an address":       "not an address",
	} {
		if got := loginKey(in); got != want {
			t.Errorf("loginKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// Admitting an attempt and counting it must be a single step. With the count
// taken only after the password comparison, a burst of parallel requests was
// all past the lockout check before any of them had been recorded as failed.
func TestParallelAttemptsAreLimited(t *testing.T) {
	resetLoginState()
	const ip = "203.0.113.7"
	const burst = 30 * maxLoginFailures

	var admitted, tripped atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			locked, _, trip := BeginLoginAttempt(ip)
			if !locked {
				admitted.Add(1)
			}
			if trip {
				tripped.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := admitted.Load(); got != maxLoginFailures {
		t.Errorf("%d of %d parallel attempts were admitted, want %d", got, burst, maxLoginFailures)
	}
	if got := tripped.Load(); got != 1 {
		t.Errorf("the lockout was tripped %d times, want once", got)
	}
	if locked, _ := LoginLockedOut(ip); !locked {
		t.Error("not locked out after the burst")
	}
}

// The same burst through Login, which has the bcrypt comparison between being
// admitted and failing: sending the guesses in parallel must not get more of
// them compared than sending them one at a time.
func TestLoginLimitsAParallelBurst(t *testing.T) {
	resetLoginState()
	settingTestDB(t)
	s := &UserService{}
	if err := s.UpdateFirstUser("admin", "Correct1Horse"); err != nil {
		t.Fatal(err)
	}
	const ip = "203.0.113.7"
	const burst = 5 * maxLoginFailures

	var compared atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Login("admin", "a wrong guess", ip)
			if err == nil {
				t.Error("a wrong password was accepted")
			} else if !strings.Contains(err.Error(), "too many failed attempts") {
				compared.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := compared.Load(); got != maxLoginFailures {
		t.Errorf("%d of %d parallel guesses were compared with the password, want %d", got, burst, maxLoginFailures)
	}
	if _, err := s.Login("admin", "Correct1Horse", ip); err == nil {
		t.Error("the right password was accepted from a locked-out address")
	}
}

// Counting up front must not cost a successful login anything: it hands its
// own count back together with the whole record, even when it was the attempt
// that reached the limit.
func TestLoginSuccessClearsItsOwnAttempt(t *testing.T) {
	resetLoginState()
	settingTestDB(t)
	s := &UserService{}
	if err := s.UpdateFirstUser("admin", "Correct1Horse"); err != nil {
		t.Fatal(err)
	}
	const ip = "203.0.113.7"

	for i := 1; i < maxLoginFailures; i++ {
		NoteLoginFailure(ip)
	}
	if _, err := s.Login("admin", "Correct1Horse", ip); err != nil {
		t.Fatalf("the right password as attempt %d was refused: %v", maxLoginFailures, err)
	}

	loginMu.Lock()
	_, present := loginAttempts[ip]
	loginMu.Unlock()
	if present {
		t.Error("the attempt counted for a successful login was kept")
	}
}
