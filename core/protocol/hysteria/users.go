package hysteria

import (
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
)

func (h *Inbound) UpdateUsers(users []option.HysteriaUser) ([]string, error) {
	userList := make([]usersession.Login, 0, len(users))
	userPasswordList := make([]string, 0, len(users))
	for _, user := range users {
		var password string
		if user.AuthString != "" {
			password = user.AuthString
		} else {
			password = string(user.Auth)
		}
		userList = append(userList, usersession.Login{User: user.Name, Credential: password})
		userPasswordList = append(userPasswordList, password)
	}
	h.service.UpdateUsers(userList, userPasswordList)
	// Authentication happens once per session, so the new list only keeps a
	// replaced credential from opening further sessions. Those already open
	// with it are cut here, and their users handed back so that the caller
	// can close the connections they still hold.
	return h.sessions.SetLogins(userList), nil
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
