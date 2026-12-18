package vmess

import (
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *Inbound) UpdateUsers(users []option.VMessUser) ([]string, error) {
	err := h.service.UpdateUsers(common.Map(users, func(it option.VMessUser) string {
		return it.Name
	}), common.Map(users, func(it option.VMessUser) string {
		return it.UUID
	}), common.Map(users, func(it option.VMessUser) int {
		return it.AlterId
	}))
	if err != nil {
		return nil, err
	}
	// A multiplex session authenticates when it is opened and its streams
	// never do again, so the new list only keeps a replaced credential from
	// opening further sessions. Those already open with it are cut here, and
	// their users handed back so that the caller can close the connections
	// they still hold.
	return h.sessions.SetLogins(logins(users)), nil
}

func logins(users []option.VMessUser) []usersession.Login {
	return common.Map(users, func(it option.VMessUser) usersession.Login {
		return usersession.Login{User: it.Name, Credential: it.UUID}
	})
}

// CloseUserSessions cuts the multiplex sessions of users no longer enabled on
// this inbound. Updating the user list only rejects new sessions: the streams
// of an already authenticated multiplex session are never re-checked.
func (h *Inbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.sessions.CloseUsers(keep)
}

// KickUserSessions cuts the sessions of one user on demand, without locking the
// user out: they may connect again immediately.
func (h *Inbound) KickUserSessions(user string) int {
	return h.sessions.KickUserSessions(user)
}

var _ usersession.Closer = (*Inbound)(nil)
