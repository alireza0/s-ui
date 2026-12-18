package anytls

import (
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"

	anytls "github.com/anytls/sing-anytls"
)

func (h *Inbound) UpdateUsers(users []option.AnyTLSUser) ([]string, error) {
	h.service.UpdateUsers(common.Map(users, func(it option.AnyTLSUser) anytls.User {
		return (anytls.User)(it)
	}))
	// Authentication happens once per session, so the new list only keeps a
	// replaced credential from opening further sessions. Those already open
	// with it are cut here, and their users handed back so that the caller
	// can close the connections they still hold.
	return h.sessions.SetLogins(logins(users)), nil
}

func logins(users []option.AnyTLSUser) []usersession.Login {
	return common.Map(users, func(it option.AnyTLSUser) usersession.Login {
		return usersession.Login{User: it.Name, Credential: it.Password}
	})
}

// CloseUserSessions cuts the sessions of users no longer enabled on this
// inbound. Updating the user list only rejects new sessions: an already
// authenticated client keeps being served until its session is cut.
func (h *Inbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.sessions.CloseUsers(keep)
}

// KickUserSessions cuts the sessions of one user on demand, without locking the
// user out: they may connect again immediately.
func (h *Inbound) KickUserSessions(user string) int {
	return h.sessions.KickUserSessions(user)
}

var _ usersession.Closer = (*Inbound)(nil)
