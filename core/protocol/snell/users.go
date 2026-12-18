package snell

import (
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
// updated; no session has to be cut beyond the connections already in flight.
// A request that was authenticated before the update and has not been routed
// yet is turned away when it gets to routing, see newPacketConnection.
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
