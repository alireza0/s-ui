package shadowsocks

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/mux"
	"github.com/sagernet/sing-box/common/uot"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	singmux "github.com/sagernet/sing-mux"
	"github.com/sagernet/sing-shadowsocks"
	"github.com/sagernet/sing-shadowsocks/shadowaead"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/ntp"
)

var (
	_ adapter.TCPInjectableInbound = (*MultiInbound)(nil)
	_ adapter.ManagedSSMServer     = (*MultiInbound)(nil)
	_ usersession.Closer           = (*MultiInbound)(nil)
)

type MultiInbound struct {
	inbound.Adapter
	ctx      context.Context
	router   adapter.ConnectionRouterEx
	logger   logger.ContextLogger
	listener *listener.Listener
	// service is replaced whole on every user change, never updated in place:
	// the listener goroutines read its key tables without a lock, and a write
	// to a map under such a read is a fatal error no recover catches. Anyone
	// who could reach the port could crash the panel with random packets
	// while a client was being saved.
	service  atomic.Pointer[multiService]
	tracker  adapter.SSMTracker
	sessions *usersession.Registry

	// Used by managed inbounds only: each user's current key, and every open
	// connection with the login that opened it. UpdateUsers is the only call
	// an SSM API service makes to change users, so a user it drops has to be
	// disconnected there; for panel clients the caller does that afterwards.
	managed       bool
	managedAccess sync.Mutex
	managedKeys   map[string]string
	managedConns  map[io.Closer]multiUser

	// What the inbound's own configuration says its users are. An SSM API
	// service replaces the served list with its own; these are what is served
	// again once that service is gone.
	usersAccess sync.Mutex
	users       []option.ShadowsocksUser
	// accepted ends, with the inbound, the connections it is still serving.
	accepted usersession.Accepted
}

// multiService is a service with the logins it serves, by user name.
type multiService struct {
	shadowsocks.MultiService[multiUser]
	keys map[string]string
}

func newMultiService(service shadowsocks.MultiService[multiUser], users []multiUser) *multiService {
	keys := make(map[string]string, len(users))
	for _, user := range users {
		if user.name != "" {
			keys[user.name] = user.key
		}
	}
	return &multiService{service, keys}
}

// multiUser is what the service hands back on authentication. Carrying the
// name with it keeps a connection tied to the user it authenticated as, even
// when UpdateUsers swaps the list while the connection is being set up. The
// key shows whether a login predates a replacement of that user's key.
type multiUser struct {
	index int
	name  string
	key   string
}

func newMultiInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.ShadowsocksInboundOptions) (*MultiInbound, error) {
	inbound := &MultiInbound{
		Adapter: inbound.NewAdapter(C.TypeShadowsocks, tag),
		ctx:     ctx,
		router:  uot.NewRouter(router, logger),
		logger:  logger,

		managed:      options.Managed,
		managedConns: make(map[io.Closer]multiUser),
	}
	var err error
	inbound.router, err = mux.NewRouterWithOptions(inbound.router, logger, common.PtrValueOrDefault(options.Multiplex))
	if err != nil {
		return nil, err
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = C.UDPTimeout
	}
	var service shadowsocks.MultiService[multiUser]
	if common.Contains(shadowaead_2022.List, options.Method) {
		service, err = shadowaead_2022.NewMultiServiceWithPassword[multiUser](
			options.Method,
			options.Password,
			int64(udpTimeout.Seconds()),
			adapter.NewLegacyUpstreamHandler(adapter.InboundContext{}, inbound.newConnection, inbound.newPacketConnection, inbound),
			ntp.TimeFuncFromContext(ctx),
		)
	} else if common.Contains(shadowaead.List, options.Method) {
		service, err = shadowaead.NewMultiService[multiUser](
			options.Method,
			int64(udpTimeout.Seconds()),
			adapter.NewLegacyUpstreamHandler(adapter.InboundContext{}, inbound.newConnection, inbound.newPacketConnection, inbound),
		)
	} else {
		return nil, E.New("unsupported method: " + options.Method)
	}
	if err != nil {
		return nil, err
	}
	userList := common.MapIndexed(options.Users, func(index int, user option.ShadowsocksUser) multiUser {
		return multiUser{index: index, name: user.Name, key: user.Password}
	})
	if len(options.Users) > 0 {
		err = service.UpdateUsersWithPasswords(userList, common.Map(options.Users, func(user option.ShadowsocksUser) string {
			return user.Password
		}))
		if err != nil {
			return nil, err
		}
	}
	inbound.service.Store(newMultiService(service, userList))
	inbound.users = options.Users
	inbound.sessions = usersession.NewRegistry()
	inbound.sessions.SetLogins(common.Map(options.Users, func(user option.ShadowsocksUser) usersession.Login {
		return usersession.Login{User: user.Name, Credential: user.Password}
	}))
	inbound.listener = listener.New(listener.Options{
		Context:                  ctx,
		Logger:                   logger,
		Network:                  options.Network.Build(),
		Listen:                   options.ListenOptions,
		ConnectionHandler:        inbound,
		PacketHandler:            inbound,
		ThreadUnsafePacketWriter: true,
	})
	return inbound, err
}

func (h *MultiInbound) AcceptedConns() *usersession.Accepted {
	return &h.accepted
}

func (h *MultiInbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	// Added first, so run last: once the listener is closed.
	scope.Add(h.accepted.Close)
	err := h.listener.Start()
	if err != nil {
		return err
	}
	scope.Add(h.listener.Close)
	return nil
}

func (h *MultiInbound) SetTracker(tracker adapter.SSMTracker) {
	h.tracker = tracker
}

func (h *MultiInbound) UpdateUsers(users []string, uPSKs []string) error {
	stale, err := h.updateUsers(users, uPSKs)
	// Lock released by now: a handler whose connection ends needs it too.
	for _, conn := range stale {
		_ = conn.Close()
	}
	return err
}

// updateUsers installs the new user list and, for a managed inbound, returns the
// open connections whose user is no longer in it or has another key in it.
func (h *MultiInbound) updateUsers(users []string, uPSKs []string) ([]io.Closer, error) {
	// One lock over the key table and managedKeys: with a gap between them,
	// trackManaged would turn away a user logging in with a fresh key.
	h.managedAccess.Lock()
	defer h.managedAccess.Unlock()
	err := h.swapUsers(common.MapIndexed(users, func(index int, user string) multiUser {
		return multiUser{index: index, name: user, key: uPSKs[index]}
	}), uPSKs)
	if err != nil || !h.managed {
		return nil, err
	}
	h.managedKeys = make(map[string]string, len(users))
	for index, user := range users {
		h.managedKeys[user] = uPSKs[index]
	}
	var stale []io.Closer
	for conn, user := range h.managedConns {
		if !h.managedLogin(user) {
			stale = append(stale, conn)
		}
	}
	return stale, nil
}

// swapUsers publishes a copy of the service that serves the new list. The
// copy is shallow: the UDP sessions and the replay filter stay shared, and
// only the key tables, which UpdateUsersWithPasswords replaces wholesale, are
// its own. The caller holds managedAccess, so no two swaps interleave.
func (h *MultiInbound) swapUsers(userList []multiUser, uPSKs []string) error {
	var service shadowsocks.MultiService[multiUser]
	switch old := h.service.Load().MultiService.(type) {
	case *shadowaead.MultiService[multiUser]:
		updated := *old
		service = &updated
	case *shadowaead_2022.MultiService[multiUser]:
		updated := *old
		service = &updated
	default:
		return os.ErrInvalid
	}
	if err := service.UpdateUsersWithPasswords(userList, uPSKs); err != nil {
		return err
	}
	h.service.Store(newMultiService(service, userList))
	return nil
}

// current reports whether a login is on the list served now. A handshake that
// began before a swap finishes on the service it began on, which may still
// know a user who has since been removed or given another key.
func (h *MultiInbound) current(user multiUser) bool {
	if user.name == "" {
		return true
	}
	key, found := h.service.Load().keys[user.name]
	return found && key == user.key
}

// managedLogin reports whether the login is still good: the user exists and
// their key is the one the login was made with. The caller holds managedAccess.
func (h *MultiInbound) managedLogin(user multiUser) bool {
	key, found := h.managedKeys[user.name]
	return found && key == user.key
}

// trackManaged records a connection just opened on a managed inbound, so that
// UpdateUsers can close it, and returns the function that drops the record. The
// login is verified again under the same lock: the service picks the user from
// the first bytes of a request, and they may be removed before the rest is in.
func (h *MultiInbound) trackManaged(user multiUser, conn io.Closer) (func(), error) {
	h.managedAccess.Lock()
	defer h.managedAccess.Unlock()
	if !h.managedLogin(user) {
		return nil, usersession.ErrRemoved
	}
	h.managedConns[conn] = user
	return func() {
		h.managedAccess.Lock()
		delete(h.managedConns, conn)
		h.managedAccess.Unlock()
	}, nil
}

// SetUsers is how the panel changes the clients of a running inbound: the
// list becomes the inbound's own configuration and is served. An SSM API
// service goes through UpdateUsers instead, whose list is only served and
// never remembered, so that it ends with the service.
//
// It reports the users whose credential was replaced. A multiplex session
// authenticates when it is opened and its streams never do again, so the new
// list only keeps a replaced credential from opening further sessions. Those
// already open with it are cut here, and their users handed back so that the
// caller can close the connections they still hold.
func (h *MultiInbound) SetUsers(users []option.ShadowsocksUser) ([]string, error) {
	h.usersAccess.Lock()
	defer h.usersAccess.Unlock()
	h.users = users
	if err := h.applyUsers(); err != nil {
		return nil, err
	}
	return h.sessions.SetLogins(common.Map(users, func(it option.ShadowsocksUser) usersession.Login {
		return usersession.Login{User: it.Name, Credential: it.Password}
	})), nil
}

// RestoreUsers serves the users of the inbound's own configuration again in
// place of whatever an SSM API service has written. A managed inbound has none
// of its own, so it is left serving nobody.
func (h *MultiInbound) RestoreUsers() error {
	h.usersAccess.Lock()
	defer h.usersAccess.Unlock()
	return h.applyUsers()
}

func (h *MultiInbound) applyUsers() error {
	return h.UpdateUsers(common.Map(h.users, func(it option.ShadowsocksUser) string {
		return it.Name
	}), common.Map(h.users, func(it option.ShadowsocksUser) string {
		return it.Password
	}))
}

//nolint:staticcheck
func (h *MultiInbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	conn, onClose, ok := h.accepted.Track(conn, onClose)
	if !ok {
		return
	}
	err := h.service.Load().NewConnection(ctx, conn, adapter.UpstreamMetadata(metadata))
	N.CloseOnHandshakeFailure(conn, onClose, err)
	if err != nil {
		if E.IsClosedOrCanceled(err) {
			h.logger.DebugContext(ctx, "connection closed: ", err)
		} else {
			h.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", metadata.Source))
		}
	}
}

//nolint:staticcheck
func (h *MultiInbound) NewPacket(buffer *buf.Buffer, source M.Socksaddr) {
	err := h.service.Load().NewPacket(h.ctx, &stubPacketConn{h.listener.PacketWriter()}, buffer, M.Metadata{Source: source})
	if err != nil {
		h.logger.Error(E.Cause(err, "process packet from ", source))
	}
}

func (h *MultiInbound) newConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	authUser, loaded := auth.UserFromContext[multiUser](ctx)
	if !loaded {
		return os.ErrInvalid
	}
	if !h.current(authUser) {
		return usersession.ErrRemoved
	}
	user := authUser.name
	if user == "" {
		user = F.ToString(authUser.index)
	} else {
		metadata.User = user
	}
	h.logger.InfoContext(ctx, "[", user, "] inbound connection to ", metadata.Destination)
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	//nolint:staticcheck
	if metadata.Destination == singmux.Destination {
		// The multiplex carrier never reaches the session tracker: the mux
		// router takes it before the real router, and the streams it carries
		// are never authenticated again. Cutting a removed user therefore means
		// closing this connection. RouteConnection below blocks for as long as
		// the multiplex session lives, so the deferred untrack is not early.
		// The carrier is registered under a key of its own, because another
		// carrier of the same client may have the same source address.
		carrier := h.sessions.NewKey()
		h.sessions.Track(carrier, conn)
		h.sessions.Bind(user, carrier)
		defer h.sessions.Untrack(carrier)
	}
	if h.managed {
		untrack, err := h.trackManaged(authUser, conn)
		if err != nil {
			return err
		}
		defer untrack()
	}
	if h.tracker != nil {
		conn = h.tracker.TrackConnection(conn, metadata)
	}
	return h.router.RouteConnection(ctx, conn, metadata)
}

func (h *MultiInbound) newPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	authUser, loaded := auth.UserFromContext[multiUser](ctx)
	if !loaded {
		return os.ErrInvalid
	}
	if !h.current(authUser) {
		return usersession.ErrRemoved
	}
	user := authUser.name
	if user == "" {
		user = F.ToString(authUser.index)
	} else {
		metadata.User = user
	}
	ctx = log.ContextWithNewID(ctx)
	h.logger.InfoContext(ctx, "[", user, "] inbound packet connection from ", metadata.Source)
	h.logger.InfoContext(ctx, "[", user, "] inbound packet connection to ", metadata.Destination)
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	if h.managed {
		untrack, err := h.trackManaged(authUser, conn)
		if err != nil {
			return err
		}
		defer untrack()
	}
	//nolint:staticcheck
	if h.tracker != nil {
		conn = h.tracker.TrackPacketConnection(conn, metadata)
	}
	return h.router.RoutePacketConnection(ctx, conn, metadata)
}

// CloseUserSessions cuts the multiplex sessions of users no longer enabled on
// this inbound. Updating the user list only rejects new sessions: the streams
// of an already authenticated multiplex session are never re-checked.
func (h *MultiInbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.sessions.CloseUsers(keep)
}

// KickUserSessions cuts the sessions of one user on demand, without locking the
// user out: they may connect again immediately.
func (h *MultiInbound) KickUserSessions(user string) int {
	return h.sessions.KickUserSessions(user)
}

//nolint:staticcheck
func (h *MultiInbound) NewError(ctx context.Context, err error) {
	NewError(h.logger, ctx, err)
}
