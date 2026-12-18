package core

import (
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/auth"
)

// inboundUserNames returns the names of the users an inbound's options let in.
// It returns false for an inbound whose sessions may carry a name its options
// do not list: shadowsocks, whose users an SSM API service may add or replace
// whether or not the inbound is managed, and whose relay names its sessions
// after the destination.
func inboundUserNames(options any) (map[string]struct{}, bool) {
	names := make(map[string]struct{})
	add := func(name string) {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	addAuth := func(users []auth.User) {
		for _, user := range users {
			add(user.Username)
		}
	}
	switch options := options.(type) {
	case *option.VLESSInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.VMessInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.TrojanInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.TUICInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.HysteriaInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.Hysteria2InboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.AnyTLSInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.ShadowTLSInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.SnellInboundOptions:
		for _, user := range options.Users {
			add(user.Name)
		}
	case *option.NaiveInboundOptions:
		addAuth(options.Users)
	case *option.HTTPMixedInboundOptions:
		addAuth(options.Users)
	case *option.SocksInboundOptions:
		addAuth(options.Users)
	default:
		return nil, false
	}
	return names, true
}

// setInboundUsers records the users an inbound lets in, or with listed false
// that its sessions are not checked. It returns what was recorded before, for
// a caller that has to put it back.
func (t *SessionTracker) setInboundUsers(tag string, users map[string]struct{}, listed bool) (map[string]struct{}, bool) {
	t.access.Lock()
	defer t.access.Unlock()
	previous, hadPrevious := t.inboundUsers[tag]
	if listed {
		t.inboundUsers[tag] = users
	} else {
		delete(t.inboundUsers, tag)
	}
	return previous, hadPrevious
}

// letInLocked reports whether a session may be entered: its user, if it has
// one, must be among those its inbound lets in now. A connection authenticated
// before its user was removed reaches the tracker later in many ways: held by
// sniffing, waiting in the UDP-over-TCP router, as a login still being sent,
// or as a new stream of a QUIC, AnyTLS or multiplexed session that the sweep
// over the sessions could not see. The sweep happens once; this asks each.
func (t *SessionTracker) letInLocked(session *Session) bool {
	if session.User == "" {
		return true
	}
	users, listed := t.inboundUsers[session.Inbound]
	if !listed {
		return true
	}
	_, letIn := users[session.User]
	return letIn
}
