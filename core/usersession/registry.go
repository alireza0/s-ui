// Package usersession tracks the client sessions of an inbound, so that the
// sessions of a user who was just removed can actually be cut.
//
// Protocols that authenticate once per session (the QUIC ones and anytls) keep
// serving an already authenticated client after its user is gone from the
// inbound: swapping the auth map only affects new sessions, and closing the
// routed connections is not enough because the client simply opens another
// stream on the same session. The panel therefore has to reach the session
// itself, which is what this registry is for.
package usersession

import (
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"
)

const (
	// A source that has not opened a connection for this long is forgotten,
	// but only if nothing says its session is still up. Keepalives or a single
	// long transfer keep a session alive without a new connection, and dropping
	// its source would leave no way to cut it when its user is removed.
	idleTimeout = 10 * time.Minute
	// Backstop for blocks: a client whose session is really dead stops being
	// blocked, so the address is reusable even if the user is never re-added.
	blockTimeout = 10 * time.Minute
	// A kicked session is muted for this long and no longer. It used to stay
	// muted for as long as it kept trying, but a QUIC client never gives up:
	// its session stays alive on keepalives and it retries on every request,
	// so a disconnect became a lockout of up to blockTimeout (#1271).
	kickMuteWindow = 30 * time.Second
	// How often a new source triggers a sweep of the idle ones. The QUIC
	// inbounds never Untrack, and each of their sessions is a new source, so
	// without it the map only shrinks on a user change (#1294).
	sweepInterval = time.Minute
	// The most that closing sessions may cost the caller. Sessions are closed
	// during a save, while the panel holds its database transaction, and by
	// the job that disables depleted clients; neither may wait on a client.
	closeTimeout = time.Second
)

// Closer is implemented by the inbounds that own a Registry.
type Closer interface {
	// CloseUserSessions cuts the sessions of users that are gone from the
	// inbound, and lets back in the ones that are still there.
	CloseUserSessions(keep map[string]struct{}) int
	// KickUserSessions cuts the sessions of one user who is still enabled, for
	// a disconnect asked for from the panel.
	KickUserSessions(user string) int
}

// Session is a closer that also knows whether its session still exists. The
// QUIC inbounds pass one: they never learn that a session ended, so they
// cannot Untrack, and the registry asks before it drops an idle source.
type Session interface {
	io.Closer
	Alive() bool
}

// ErrNotClosed is returned by a closer that found nothing to close, such as a
// QUIC session that is over by the time it runs. The source is then muted
// instead, as it would be without a closer.
var ErrNotClosed = E.New("session not found")

// pending is a closer to run outside the lock, and the block to put on its
// address if it closes nothing.
type pending struct {
	source string
	closer io.Closer
	block  block
}

type entry struct {
	user     string
	lastSeen time.Time
	closer   io.Closer
}

// expired reports whether e may be forgotten, which takes both being idle and
// having no session left. An inbound that tracks a plain closer untracks it
// when the session ends, so such an entry stands for a live session while it
// exists. A Session is asked, and an entry without a closer has only the
// clock.
func (e *entry) expired(now time.Time) bool {
	if now.Sub(e.lastSeen) <= idleTimeout {
		return false
	}
	switch closer := e.closer.(type) {
	case nil:
		return true
	case Session:
		if closer.Alive() {
			// Restart the clock, so the closer is asked once per idleTimeout
			// and not by every sweep.
			e.lastSeen = now
			return false
		}
		return true
	default:
		return false
	}
}

// block mutes one client address. A removal keeps it muted until the backstop;
// a kick, which must not lock a still-enabled user out, lifts after
// kickMuteWindow.
type block struct {
	at   time.Time
	kick bool
}

// Login pairs a user with the credential a session presented to authenticate
// as that user. The name by itself cannot say whether a session may still be
// served, because a user whose credential was replaced keeps the same name.
type Login struct {
	User       string
	Credential string
}

// Registry maps a session to the user it authenticated as. One instance per
// inbound. The name of a session is its client address, with two exceptions: a
// session that consists of one connection is filed under a key from NewKey,
// and a client of a QUIC inbound, which can change address while its session
// lives, is named by the key quicgrace assigns to the connection.
type Registry struct {
	access  sync.Mutex
	sources map[string]*entry
	blocked map[string]*block
	logins  map[Login]struct{}
	swept   time.Time
	keys    atomic.Uint64
}

func NewRegistry() *Registry {
	return &Registry{
		sources: make(map[string]*entry),
		blocked: make(map[string]*block),
	}
}

// NewKey returns a key that this registry has not handed out before, for a
// session that is one connection (a multiplex carrier, an anytls session) to
// be passed to Track, Bind and Untrack instead of the client address. An
// address does not identify such a session: one source port may connect to two
// addresses of the server, and an HTTP/2 transport runs many sessions over a
// single connection. Keyed by address, a second session overwrites the closer
// of the first and removes the shared entry when it ends, so the first is no
// longer found by CloseUsers and KickUserSessions.
func (r *Registry) NewKey() string {
	return "#" + strconv.FormatUint(r.keys.Add(1), 10)
}

func (r *Registry) load(source string) *entry {
	now := time.Now()
	e, loaded := r.sources[source]
	if !loaded {
		if now.Sub(r.swept) >= sweepInterval {
			r.sweep(now)
		}
		e = &entry{}
		r.sources[source] = e
	}
	e.lastSeen = now
	return e
}

// sweep forgets expired blocks and the idle sources that have no session left.
// A block outlives its source, so a muted session that went quiet is still
// refused until the block expires.
func (r *Registry) sweep(now time.Time) {
	r.swept = now
	for source, e := range r.sources {
		if e.expired(now) {
			delete(r.sources, source)
		}
	}
	for source, b := range r.blocked {
		if now.Sub(b.at) > blockTimeout || (b.kick && now.Sub(b.at) > kickMuteWindow) {
			delete(r.blocked, source)
		}
	}
}

// Bind records which user the session at source authenticated as. Called for
// every connection the session opens, which doubles as a liveness ping.
func (r *Registry) Bind(user string, source string) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	e := r.load(source)
	if user != "" {
		e.user = user
	}
}

// Track stores the session transport, for protocols whose session has a closer
// of its own. Without one the session can only be muted, not closed. A tracked
// source stays until the inbound calls Untrack, which it must do when the
// session ends; an inbound that cannot know passes a Session, which is asked.
func (r *Registry) Track(source string, closer io.Closer) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	r.load(source).closer = closer
}

func (r *Registry) Untrack(source string) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	delete(r.sources, source)
	delete(r.blocked, source)
}

// Allowed reports whether connections from source may still be routed. A
// session that cannot be closed is muted here instead: nothing it opens is
// routed any more, so the removed user's traffic stops.
func (r *Registry) Allowed(source string) bool {
	if source == "" {
		return true
	}
	r.access.Lock()
	defer r.access.Unlock()
	b, blocked := r.blocked[source]
	if !blocked {
		return true
	}
	now := time.Now()
	if now.Sub(b.at) > blockTimeout {
		delete(r.blocked, source)
		return true
	}
	if b.kick && now.Sub(b.at) > kickMuteWindow {
		delete(r.blocked, source)
		return true
	}
	return false
}

// CloseUsers cuts the sessions of every user not in keep and lifts the block on
// the sessions of users that are in keep, so re-enabling a user takes effect
// without waiting for their session to die. Returns the number of sessions cut.
func (r *Registry) CloseUsers(keep map[string]struct{}) int {
	now := time.Now()

	r.access.Lock()
	var closers []pending
	cut := 0
	for source, e := range r.sources {
		if e.expired(now) {
			delete(r.sources, source)
			delete(r.blocked, source)
			continue
		}
		if e.user == "" {
			continue
		}
		if _, ok := keep[e.user]; ok {
			delete(r.blocked, source)
			continue
		}
		cut++
		if e.closer != nil {
			closers = append(closers, pending{source, e.closer, block{at: now}})
			delete(r.sources, source)
			delete(r.blocked, source)
			continue
		}
		r.blocked[source] = &block{at: now}
	}
	for source, b := range r.blocked {
		if now.Sub(b.at) > blockTimeout {
			delete(r.blocked, source)
		}
	}
	r.access.Unlock()

	// Outside the lock: closing a tracked session runs the inbound's own close
	// handler, which comes back through Untrack.
	r.runClosers(closers)
	return cut
}

func (r *Registry) runClosers(closers []pending) {
	CloseAll(common.Map(closers, func(p pending) io.Closer {
		return p.closer
	}), func(index int, err error) {
		if errors.Is(err, ErrNotClosed) {
			p := closers[index]
			r.access.Lock()
			b := p.block
			r.blocked[p.source] = &b
			r.access.Unlock()
		}
	})
}

// CloseAll runs the closers concurrently and waits until all are done, but for
// closeTimeout at most. How long a Close takes can be up to the peer: a TLS
// connection needs the lock of its write side to send close_notify, and a
// client that keeps requesting key updates and never reads the answers holds a
// write blocked under that lock for as long as it wants. Such a connection must
// delay neither the caller nor the closing of the rest. A closer still busy
// when the time is up gets an expired write deadline, if it accepts one: the
// blocked write fails and the close completes in the background. closed, if not
// nil, receives each closer's result, for a late one after CloseAll returned.
func CloseAll(closers []io.Closer, closed func(index int, err error)) {
	if len(closers) == 0 {
		return
	}
	var group sync.WaitGroup
	for index, closer := range closers {
		group.Go(func() {
			if conn, ok := closer.(interface{ SetWriteDeadline(time.Time) error }); ok {
				unblock := time.AfterFunc(closeTimeout, func() {
					_ = conn.SetWriteDeadline(time.Now())
				})
				defer unblock.Stop()
			}
			err := closer.Close()
			if closed != nil {
				closed(index, err)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	timeout := time.NewTimer(closeTimeout)
	defer timeout.Stop()
	select {
	case <-done:
	case <-timeout.C:
	}
}

// ErrRemoved is reported to the close handler of a connection that a muted
// session tried to open.
var ErrRemoved = E.New("user removed from inbound")

// Reject drops a connection opened by a session whose user is gone.
func Reject(conn io.Closer, onClose N.CloseHandlerFunc) {
	common.Close(conn)
	if onClose != nil {
		onClose(ErrRemoved)
	}
}

// KickUserSessions disconnects a user who is still enabled. A session with a
// closer is cut outright; one without, or whose closer finds nothing, is muted
// instead. The mute lifts after kickMuteWindow, and that same session is then
// served again.
func (r *Registry) KickUserSessions(user string) int {
	if user == "" {
		return 0
	}
	return r.kick(func(e *entry) bool {
		return e.user == user
	})
}

// kick cuts every session that match selects, in the manner KickUserSessions
// documents. match is called with the lock held and may only read the entry.
func (r *Registry) kick(match func(e *entry) bool) int {
	now := time.Now()

	r.access.Lock()
	var closers []pending
	kicked := 0
	for source, e := range r.sources {
		if !match(e) {
			continue
		}
		kicked++
		if e.closer != nil {
			delete(r.sources, source)
			delete(r.blocked, source)
			closers = append(closers, pending{source, e.closer, block{at: now, kick: true}})
			continue
		}
		r.blocked[source] = &block{at: now, kick: true}
	}
	r.access.Unlock()

	r.runClosers(closers)
	return kicked
}

// SetLogins replaces the set of logins the inbound accepts. A user who is
// still listed under the same name but no longer with a login they had before
// has had a credential replaced, which revokes the old one: the sessions that
// were opened with it would otherwise go on being served for as long as the
// client keeps them alive, so that user's sessions are cut. A tracked session
// not bound to any user yet goes with them, since it may belong to one of
// them. This is a kick, not a removal, so nobody is locked out and the user
// simply connects again with the new credential. Users who disappeared
// entirely are not handled here; they are CloseUsers' business. The result
// lists the users whose credential was replaced, so that the caller can close
// the connections they still have open, which rest on the old credential too.
func (r *Registry) SetLogins(logins []Login) []string {
	accepted := make(map[Login]struct{}, len(logins))
	users := make(map[string]struct{}, len(logins))
	for _, login := range logins {
		accepted[login] = struct{}{}
		users[login.User] = struct{}{}
	}

	r.access.Lock()
	replaced := make(map[string]struct{})
	for login := range r.logins {
		if _, ok := accepted[login]; ok || login.User == "" {
			continue
		}
		if _, ok := users[login.User]; ok {
			replaced[login.User] = struct{}{}
		}
	}
	r.logins = accepted
	r.access.Unlock()

	if len(replaced) == 0 {
		return nil
	}
	r.kick(func(e *entry) bool {
		if e.user == "" {
			return e.closer != nil
		}
		_, ok := replaced[e.user]
		return ok
	})
	names := make([]string, 0, len(replaced))
	for user := range replaced {
		names = append(names, user)
	}
	return names
}

// Current reports whether the inbound still accepts login. A QUIC inbound
// only hears of a session when it opens a stream, so SetLogins has no way to
// cut one that sat idle while its credential was replaced, or one that moved
// to another address; those inbounds ask here on every stream instead. They
// ask after binding the stream, which leaves no gap: either the stream is
// refused here, or its session is already registered and the SetLogins that
// replaces its credential finds it and cuts it.
func (r *Registry) Current(login Login) bool {
	r.access.Lock()
	defer r.access.Unlock()
	_, ok := r.logins[login]
	return ok
}
