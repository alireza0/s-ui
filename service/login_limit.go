package service

import (
	"net/netip"
	"sync"
	"time"
)

// A panel is normally reachable from the whole internet, and the only thing
// between an attacker and the admin account is one password. bcrypt makes each
// attempt cost milliseconds, which is not a rate limit: a single host can still
// run thousands of guesses an hour, and nothing in the log distinguishes that
// from ordinary traffic.
//
// Attempts are counted per source address. They are not counted per username,
// because that would let anyone lock the operator out of their own panel by
// guessing at their username from somewhere else.
//
// For IPv6 the source counted is the /64 and not the address, see loginKey.
const (
	maxLoginFailures = 10
	loginLockout     = 10 * time.Minute
	loginFailureTTL  = 30 * time.Minute
)

type loginFailures struct {
	count    int
	last     time.Time
	lockedAt time.Time
}

var (
	loginMu       sync.Mutex
	loginAttempts = map[string]*loginFailures{}
	lastSweep     time.Time
)

// loginKey turns a client address into the key its failures are kept under.
// An IPv4 address is its own key. An IPv6 address is keyed by its /64, because
// that is the least a host is routed and the host chooses the lower half of
// every source address it sends from: keyed by the full address, each guess
// came from a "new" client and the count never got past one.
//
// Parsing with netip means the spelling does not matter either: upper case,
// a zone or the IPv4-mapped form of an address all end up under the same key.
// Input that is not an address is used as the key unchanged.
func loginKey(remoteIP string) string {
	addr, err := netip.ParseAddr(remoteIP)
	if err != nil {
		return remoteIP
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, _ := addr.Prefix(64)
	return prefix.String()
}

// LoginLockedOut reports whether this address has failed often enough recently
// to be held off, and for how much longer.
func LoginLockedOut(remoteIP string) (bool, time.Duration) {
	loginMu.Lock()
	defer loginMu.Unlock()
	return lockedOutLocked(loginKey(remoteIP), time.Now())
}

func lockedOutLocked(remoteIP string, now time.Time) (bool, time.Duration) {
	f := loginAttempts[remoteIP]
	if f == nil || f.lockedAt.IsZero() {
		return false, 0
	}
	if remaining := loginLockout - now.Sub(f.lockedAt); remaining > 0 {
		return true, remaining
	}
	// The lockout has run out. Clearing the count as well means the next
	// attempt starts from zero rather than re-locking on a single failure.
	delete(loginAttempts, remoteIP)
	return false, 0
}

// BeginLoginAttempt replaces LoginLockedOut for a caller that is about to
// compare a password. An address that is not locked out has the attempt
// charged to it as a failure straight away, without letting go of the lock in
// between; tripped says whether that charge reached the limit. A login that
// turns out to be right undoes it through NoteLoginSuccess.
//
// When the failure was only recorded after the comparison, the lockout check
// and the count were a whole bcrypt apart, and everything that came in during
// that gap was compared as well: requests sent in parallel from one address
// went through without any limit.
func BeginLoginAttempt(remoteIP string) (locked bool, remaining time.Duration, tripped bool) {
	remoteIP = loginKey(remoteIP)
	now := time.Now()

	loginMu.Lock()
	defer loginMu.Unlock()
	if locked, remaining = lockedOutLocked(remoteIP, now); locked {
		return true, remaining, false
	}
	return false, 0, noteFailureLocked(remoteIP, now)
}

// NoteLoginFailure records a failed attempt and reports whether it tripped the
// lockout.
func NoteLoginFailure(remoteIP string) bool {
	remoteIP = loginKey(remoteIP)
	now := time.Now()

	loginMu.Lock()
	defer loginMu.Unlock()
	return noteFailureLocked(remoteIP, now)
}

func noteFailureLocked(remoteIP string, now time.Time) bool {
	sweepLocked(now)

	f := loginAttempts[remoteIP]
	if f == nil {
		f = &loginFailures{}
		loginAttempts[remoteIP] = f
	}
	// A slow trickle of failures is not an attack. Counting only what arrives
	// inside the window stops a legitimate operator who mistypes once a week
	// from eventually being locked out.
	if !f.last.IsZero() && now.Sub(f.last) > loginFailureTTL {
		f.count = 0
	}
	f.count++
	f.last = now
	if f.count >= maxLoginFailures && f.lockedAt.IsZero() {
		f.lockedAt = now
		return true
	}
	return false
}

// NoteLoginSuccess forgets an address's failures.
func NoteLoginSuccess(remoteIP string) {
	remoteIP = loginKey(remoteIP)
	loginMu.Lock()
	delete(loginAttempts, remoteIP)
	loginMu.Unlock()
}

// sweepLocked drops entries nothing is counting any more, so a flood from
// changing source addresses cannot grow the map without bound.
func sweepLocked(now time.Time) {
	if now.Sub(lastSweep) < loginFailureTTL {
		return
	}
	lastSweep = now
	for ip, f := range loginAttempts {
		if now.Sub(f.last) > loginFailureTTL && (f.lockedAt.IsZero() || now.Sub(f.lockedAt) > loginLockout) {
			delete(loginAttempts, ip)
		}
	}
}
