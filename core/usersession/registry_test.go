package usersession

import (
	"errors"
	"testing"
	"time"
)

type fakeConn struct {
	closed bool
}

func (c *fakeConn) Close() error {
	c.closed = true
	return nil
}

// A session with a closer of its own is cut outright.
func TestCloseUsersClosesTrackedSession(t *testing.T) {
	registry := NewRegistry()
	alice := &fakeConn{}
	bob := &fakeConn{}
	registry.Track("10.0.0.1:1000", alice)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", bob)
	registry.Bind("bob", "10.0.0.2:1000")

	if cut := registry.CloseUsers(map[string]struct{}{"bob": {}}); cut != 1 {
		t.Fatalf("expected 1 session cut, got %d", cut)
	}
	if !alice.closed {
		t.Fatal("expected alice's session to be closed")
	}
	if bob.closed {
		t.Fatal("expected bob's session to be kept")
	}
}

// A client can hold two sessions from one source address. With a key each, the
// end of one leaves the other within reach of a removal.
func TestNewKeyKeepsSessionsOfOneAddressApart(t *testing.T) {
	registry := NewRegistry()
	first := &fakeConn{}
	second := &fakeConn{}
	firstKey := registry.NewKey()
	registry.Track(firstKey, first)
	registry.Bind("alice", firstKey)
	secondKey := registry.NewKey()
	registry.Track(secondKey, second)
	registry.Bind("alice", secondKey)
	registry.Untrack(secondKey)

	if cut := registry.CloseUsers(map[string]struct{}{}); cut != 1 {
		t.Fatalf("expected 1 session cut, got %d", cut)
	}
	if !first.closed {
		t.Fatal("expected the session that is still open to be closed")
	}
	if second.closed {
		t.Fatal("expected the session that already ended to be left alone")
	}
}

// Without a closer the session is muted instead: nothing it opens is routed.
func TestCloseUsersMutesUntrackedSession(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Bind("bob", "10.0.0.2:1000")

	registry.CloseUsers(map[string]struct{}{"bob": {}})
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected alice's session to be muted")
	}
	if !registry.Allowed("10.0.0.2:1000") {
		t.Fatal("expected bob's session to stay allowed")
	}
	// An address nobody authenticated from is not affected.
	if !registry.Allowed("10.0.0.3:1000") {
		t.Fatal("expected an unknown address to be allowed")
	}

	// Re-enabling the user lifts the mute without waiting for the session to die.
	registry.CloseUsers(map[string]struct{}{"alice": {}, "bob": {}})
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected alice's session to be allowed again")
	}
}

func TestRejectReportsClose(t *testing.T) {
	conn := &fakeConn{}
	var reported error
	Reject(conn, func(err error) {
		reported = err
	})
	if !conn.closed {
		t.Fatal("expected the connection to be closed")
	}
	if !errors.Is(reported, ErrRemoved) {
		t.Fatalf("expected ErrRemoved, got %v", reported)
	}
}

func TestUntrackForgetsSession(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")
	registry.CloseUsers(map[string]struct{}{})
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the session to be muted")
	}
	registry.Untrack("10.0.0.1:1000")
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the address to be free after untrack")
	}
	if cut := registry.CloseUsers(map[string]struct{}{}); cut != 0 {
		t.Fatalf("expected nothing left to cut, got %d", cut)
	}
}

// A kick cuts what it can close outright.
func TestKickUserSessionsClosesTrackedSession(t *testing.T) {
	registry := NewRegistry()
	alice := &fakeConn{}
	bob := &fakeConn{}
	registry.Track("10.0.0.1:1000", alice)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", bob)
	registry.Bind("bob", "10.0.0.2:1000")

	if kicked := registry.KickUserSessions("alice"); kicked != 1 {
		t.Fatalf("expected 1 session kicked, got %d", kicked)
	}
	if !alice.closed {
		t.Fatal("expected alice's session to be closed")
	}
	if bob.closed {
		t.Fatal("expected bob's session to be kept")
	}
	// Nothing is left muted: the closed session is gone, so the address is free.
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected alice to be free to connect again")
	}
	if registry.KickUserSessions("") != 0 {
		t.Fatal("expected an empty user name to kick nothing")
	}
}

// A session with no closer (a QUIC one) is muted instead, and the mute lifts
// after the window even while that session keeps retrying, so the user is not
// locked out.
func TestKickUserSessionsMutesForWindow(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")

	if kicked := registry.KickUserSessions("alice"); kicked != 1 {
		t.Fatalf("expected 1 session kicked, got %d", kicked)
	}
	// The kicked session keeps trying and keeps being refused.
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the kicked session to be muted")
	}
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the kicked session to stay muted while it retries")
	}

	registry.access.Lock()
	registry.blocked["10.0.0.1:1000"].at = time.Now().Add(-2 * kickMuteWindow)
	registry.access.Unlock()
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the mute to lift after the window despite retries")
	}
}

// A removal is not a kick: it stays muted however long the client waits.
func TestCloseUsersMuteDoesNotLiftOnQuiet(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")
	registry.CloseUsers(map[string]struct{}{})

	registry.access.Lock()
	registry.blocked["10.0.0.1:1000"].at = time.Now().Add(-2 * kickMuteWindow)
	registry.access.Unlock()
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected a removed user to stay muted")
	}
}

type missingSession struct{}

func (missingSession) Close() error { return ErrNotClosed }

// stuckConn stands for a connection whose Close blocks on a write that the
// peer never takes, as a TLS connection's can. Only a write deadline frees it.
type stuckConn struct {
	deadline chan struct{}
	closed   chan struct{}
}

func newStuckConn() *stuckConn {
	return &stuckConn{deadline: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (c *stuckConn) SetWriteDeadline(time.Time) error {
	select {
	case c.deadline <- struct{}{}:
	default:
	}
	return nil
}

func (c *stuckConn) Close() error {
	<-c.deadline
	close(c.closed)
	return nil
}

type signalConn chan struct{}

func (c signalConn) Close() error {
	close(c)
	return nil
}

func expectSoon(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * closeTimeout):
		t.Fatal("expected ", what)
	}
}

// A session whose close is stuck on its peer delays neither the caller, which
// holds the panel's database transaction, nor the closing of the other
// sessions, and is itself closed once its write has been abandoned.
func TestCloseUsersDoesNotWaitForStuckSession(t *testing.T) {
	registry := NewRegistry()
	alice := newStuckConn()
	bob := make(signalConn)
	registry.Track("10.0.0.1:1000", alice)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", bob)
	registry.Bind("bob", "10.0.0.2:1000")

	returned := make(chan struct{})
	go func() {
		registry.CloseUsers(map[string]struct{}{})
		close(returned)
	}()
	expectSoon(t, returned, "CloseUsers to return while a session is still closing")
	expectSoon(t, bob, "bob's session to be closed")
	expectSoon(t, alice.closed, "alice's session to be closed in the end")
}

// A closer that finds nothing (a QUIC session that has moved to another port)
// leaves the address muted, as it would be without a closer.
func TestCloserMissFallsBackToMute(t *testing.T) {
	registry := NewRegistry()
	registry.Track("10.0.0.1:1000", missingSession{})
	registry.Bind("alice", "10.0.0.1:1000")
	registry.CloseUsers(map[string]struct{}{})
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected a removed user's address to be muted when its closer missed")
	}

	registry = NewRegistry()
	registry.Track("10.0.0.1:1000", missingSession{})
	registry.Bind("alice", "10.0.0.1:1000")
	registry.KickUserSessions("alice")
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected a kicked address to be muted when its closer missed")
	}
	registry.access.Lock()
	registry.blocked["10.0.0.1:1000"].at = time.Now().Add(-2 * kickMuteWindow)
	registry.access.Unlock()
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the kick mute to lift after the window")
	}
}

// Sources the QUIC inbounds never untrack are swept once idle, so port hops and
// NAT rebinds do not pile up until the next user change (#1294).
func TestNewSourceSweepsIdleOnes(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Bind("alice", "10.0.0.1:1001")

	registry.access.Lock()
	registry.sources["10.0.0.1:1000"].lastSeen = time.Now().Add(-2 * idleTimeout)
	registry.swept = time.Now().Add(-2 * sweepInterval)
	registry.access.Unlock()

	registry.Bind("alice", "10.0.0.1:1002")

	registry.access.Lock()
	defer registry.access.Unlock()
	if _, ok := registry.sources["10.0.0.1:1000"]; ok {
		t.Fatal("expected the idle source to be swept")
	}
	if len(registry.sources) != 2 {
		t.Fatalf("expected 2 live sources, got %d", len(registry.sources))
	}
}

// A sweep drops the idle source but not its removal block.
func TestSweepKeepsLiveBlock(t *testing.T) {
	registry := NewRegistry()
	registry.Bind("alice", "10.0.0.1:1000")
	registry.CloseUsers(map[string]struct{}{})

	registry.access.Lock()
	registry.sources["10.0.0.1:1000"].lastSeen = time.Now().Add(-2 * idleTimeout)
	registry.swept = time.Time{}
	registry.access.Unlock()

	registry.Bind("bob", "10.0.0.2:1000")
	if registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected the removed user's address to stay muted after a sweep")
	}
}

// quicSession plays the closer a QUIC inbound tracks: nobody untracks it, and
// the registry asks it whether the session still exists.
type quicSession struct {
	fakeConn
	ended bool
}

func (s *quicSession) Alive() bool { return !s.ended }

// Opening no connection for idleTimeout does not end a session. While it is
// up it survives sweeps and changes of other users, and removing its user
// cuts it.
func TestIdleSessionIsKeptAndCut(t *testing.T) {
	registry := NewRegistry()
	tcp := &fakeConn{}
	quic := &quicSession{}
	ended := &quicSession{ended: true}
	registry.Track("10.0.0.1:1000", tcp)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", quic)
	registry.Bind("alice", "10.0.0.2:1000")
	registry.Track("10.0.0.3:1000", ended)
	registry.Bind("alice", "10.0.0.3:1000")

	idle := func() {
		registry.access.Lock()
		for _, e := range registry.sources {
			e.lastSeen = time.Now().Add(-2 * idleTimeout)
		}
		registry.swept = time.Now().Add(-2 * sweepInterval)
		registry.access.Unlock()
	}

	// First a sweep, set off by a new source, then a pass over every source
	// for a change that removes somebody else.
	idle()
	registry.Bind("bob", "10.0.0.4:1000")
	idle()
	if cut := registry.CloseUsers(map[string]struct{}{"alice": {}}); cut != 0 {
		t.Fatalf("expected no session cut, got %d", cut)
	}
	registry.access.Lock()
	_, tcpKept := registry.sources["10.0.0.1:1000"]
	_, quicKept := registry.sources["10.0.0.2:1000"]
	_, endedKept := registry.sources["10.0.0.3:1000"]
	registry.access.Unlock()
	if !tcpKept || !quicKept {
		t.Fatal("expected the idle sessions that are still up to be kept")
	}
	if endedKept {
		t.Fatal("expected the idle source with no session left to be forgotten")
	}

	idle()
	if cut := registry.CloseUsers(map[string]struct{}{}); cut != 2 {
		t.Fatalf("expected 2 sessions cut, got %d", cut)
	}
	if !tcp.closed || !quic.closed {
		t.Fatal("expected the removed user's idle sessions to be closed")
	}
	if ended.closed {
		t.Fatal("expected the ended session not to be touched")
	}
}

// Replacing a credential cuts the sessions that were opened with the old one
// and leaves everyone else alone. CloseUsers would not cut them, because the
// user's name is still enabled.
func TestSetLoginsCutsReplacedCredential(t *testing.T) {
	registry := NewRegistry()
	old := Login{User: "alice", Credential: "old"}
	bobLogin := Login{User: "bob", Credential: "secret"}
	registry.SetLogins([]Login{old, bobLogin})

	alice := &fakeConn{}
	bob := &fakeConn{}
	registry.Track("10.0.0.1:1000", alice)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", bob)
	registry.Bind("bob", "10.0.0.2:1000")

	if replaced := registry.SetLogins([]Login{old, bobLogin}); len(replaced) != 0 || alice.closed || bob.closed {
		t.Fatalf("expected the same list to cut nobody, got %v", replaced)
	}

	renewed := Login{User: "alice", Credential: "new"}
	if replaced := registry.SetLogins([]Login{renewed, bobLogin}); len(replaced) != 1 || replaced[0] != "alice" {
		t.Fatalf("expected only alice to be reported, got %v", replaced)
	}
	if !alice.closed {
		t.Fatal("expected the session opened with the old credential to be closed")
	}
	if bob.closed {
		t.Fatal("expected bob's session to stay open")
	}
	if registry.Current(old) {
		t.Fatal("expected the replaced login to be refused")
	}
	if !registry.Current(renewed) || !registry.Current(bobLogin) {
		t.Fatal("expected the accepted logins to be current")
	}
	// No lockout: alice's address is free for the session opened next.
	if !registry.Allowed("10.0.0.1:1000") {
		t.Fatal("expected alice to be allowed to connect again")
	}
}

// A tracked session that no user is bound to yet may have authenticated with
// the replaced credential, so it is cut too.
func TestSetLoginsCutsUnboundSession(t *testing.T) {
	registry := NewRegistry()
	registry.SetLogins([]Login{{User: "alice", Credential: "old"}})
	pending := &fakeConn{}
	registry.Track("10.0.0.1:1000", pending)

	registry.SetLogins([]Login{{User: "alice", Credential: "new"}})
	if !pending.closed {
		t.Fatal("expected the unbound session to be closed")
	}
}

// A user who is no longer listed at all is left to CloseUsers and its longer
// mute.
func TestSetLoginsLeavesRemovedUser(t *testing.T) {
	registry := NewRegistry()
	gone := Login{User: "alice", Credential: "secret"}
	registry.SetLogins([]Login{gone})
	alice := &fakeConn{}
	registry.Track("10.0.0.1:1000", alice)
	registry.Bind("alice", "10.0.0.1:1000")

	if replaced := registry.SetLogins(nil); len(replaced) != 0 || alice.closed {
		t.Fatalf("expected the removed user not to be touched, got %v", replaced)
	}
	if registry.Current(gone) {
		t.Fatal("expected the removed login to be refused")
	}
	if cut := registry.CloseUsers(map[string]struct{}{}); cut != 1 || !alice.closed {
		t.Fatalf("expected CloseUsers to cut the removed user, got %d", cut)
	}
}
