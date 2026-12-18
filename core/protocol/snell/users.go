package snell

import (
	"context"
	"net"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
)

// IsMultiUser reports whether the inbound checks user keys. One built without
// users does not, and has to be rebuilt to get its first ones.
func (h *Inbound) IsMultiUser() bool {
	return h.multiService != nil
}

// UpdateUsers swaps the user list of a running multi-user inbound, so adding or
// removing a client does not need the inbound to be torn down and rebuilt.
//
// Snell authenticates every request, including the ones that follow on a reused
// connection, so a removed user is locked out as soon as the service is
// updated. A request that was authenticated before the update and has not
// been routed yet is turned away when it gets to routing, see
// newPacketConnection; the request in flight is cut by CloseUserSessions.
func (h *Inbound) UpdateUsers(users []option.SnellUser) error {
	if h.multiService == nil {
		return E.New("snell: inbound is not multi-user")
	}
	err := h.multiService.UpdateUsers(users, userKeys(users))
	if err != nil {
		return err
	}
	// Not before the service has accepted the list: when it rejects one it
	// keeps authenticating the old users, and those still have to be routed.
	h.storeUsers(users)
	return nil
}

func (h *Inbound) storeUsers(users []option.SnellUser) {
	enabled := make(map[option.SnellUser]int, len(users))
	for index, user := range users {
		enabled[user] = index
	}
	h.users.Store(&enabled)
}

func userKeys(users []option.SnellUser) [][]byte {
	return common.Map(users, func(it option.SnellUser) []byte {
		return []byte(it.UserKey)
	})
}

// session is a connection accepted from a Snell client, with the user of the
// request it is carrying. On a reused connection the routed connection of a
// request is a different thing: closing that one merely finishes the response,
// and whatever the client uploads keeps being forwarded until the destination
// writes again. A user is therefore cut by closing the accepted connection. A
// usersession.Registry will not do for that: it drops a source after
// idleTimeout, and a single request may well outlast it.
type session struct {
	conn net.Conn
	user string
}

type sessionKey struct{}

func (h *Inbound) trackSession(conn net.Conn) *session {
	s := &session{conn: conn}
	h.sessionAccess.Lock()
	h.sessions[s] = struct{}{}
	h.sessionAccess.Unlock()
	return s
}

func (h *Inbound) untrackSession(s *session) {
	h.sessionAccess.Lock()
	delete(h.sessions, s)
	h.sessionAccess.Unlock()
}

// bindSession notes whose request the connection is carrying now. Requests are
// authenticated one by one, so the user is always that of the latest request.
func (h *Inbound) bindSession(ctx context.Context, user string) {
	s, loaded := ctx.Value((*sessionKey)(nil)).(*session)
	if !loaded {
		return
	}
	h.sessionAccess.Lock()
	s.user = user
	h.sessionAccess.Unlock()
}

// closeSessions closes every connection whose user matches. The user is empty
// until the connection has carried a request.
func (h *Inbound) closeSessions(match func(user string) bool) int {
	var closing []net.Conn
	h.sessionAccess.Lock()
	for s := range h.sessions {
		if match(s.user) {
			closing = append(closing, s.conn)
		}
	}
	h.sessionAccess.Unlock()
	// Not under the lock: a close makes the service return and untrack.
	for _, conn := range closing {
		_ = conn.Close()
	}
	return len(closing)
}

// CloseUserSessions cuts the connections of the users that are not enabled on
// this inbound any more. Closing their routed connections does not suffice: on
// a reused connection the upload of the request in flight would go on.
func (h *Inbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.closeSessions(func(user string) bool {
		_, kept := keep[user]
		return user != "" && !kept
	})
}

// KickUserSessions cuts the connections of a single user on demand. The user
// is not locked out and may connect again right away.
func (h *Inbound) KickUserSessions(user string) int {
	if user == "" {
		return 0
	}
	return h.closeSessions(func(it string) bool {
		return it == user
	})
}

var _ usersession.Closer = (*Inbound)(nil)
