package snell

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"

	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/uot"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	snellprotocol "github.com/sagernet/sing-snell"
	"github.com/sagernet/sing-snell/snellv5"
	"github.com/sagernet/sing-snell/snellv6"
	"github.com/sagernet/sing/common/auth"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.SnellInboundOptions](registry, C.TypeSnell, NewInbound)
}

var _ adapter.TCPInjectableInbound = (*Inbound)(nil)

type Inbound struct {
	inbound.Adapter
	router   adapter.ConnectionRouterEx
	logger   logger.ContextLogger
	listener *listener.Listener
	service  snellprotocol.Service
	// multiService is the same value as service when the inbound is
	// multi-user, kept typed so users can be updated in place.
	multiService multiUserService
	// users holds the currently enabled users, each with its position in the
	// list. UpdateUsers replaces it wholesale while connections read it.
	users atomic.Pointer[map[option.SnellUser]int]
	// sessions holds the client connections the service has not finished
	// reading requests from, see CloseUserSessions.
	sessionAccess sync.Mutex
	sessions      map[*session]struct{}
	// accepted ends, with the inbound, the connections it is still serving.
	accepted usersession.Accepted
}

// multiUserService is implemented by the v5 and v6 multi-user services. They
// identify an authenticated request by the user itself, not by an index into
// the list: an index means somebody else as soon as UpdateUsers swaps the list
// under a request that is still being set up.
type multiUserService interface {
	UpdateUsers(users []option.SnellUser, userKeys [][]byte) error
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.SnellInboundOptions) (adapter.Inbound, error) {
	inbound := &Inbound{
		Adapter: inbound.NewAdapter(C.TypeSnell, tag),
		router:  uot.NewRouter(router, logger),
		logger:  logger,
	}
	inbound.sessions = make(map[*session]struct{})
	inbound.storeUsers(options.Users)
	var err error
	switch options.Version {
	case 5:
		var obfsMode snellprotocol.ObfsMode
		obfsMode, err = snellprotocol.ParseObfsMode(options.ObfsOptions.ObfsMode)
		if err != nil {
			return nil, err
		}
		serviceOptions := snellv5.ServiceOptions{
			PSK:      []byte(options.PSK),
			ObfsMode: obfsMode,
			Handler:  inbound,
		}
		if len(options.Users) > 0 {
			var service *snellv5.MultiService[option.SnellUser]
			service, err = snellv5.NewMultiService[option.SnellUser](serviceOptions)
			if err != nil {
				return nil, err
			}
			err = service.UpdateUsers(options.Users, userKeys(options.Users))
			inbound.service = service
			inbound.multiService = service
		} else {
			inbound.service, err = snellv5.NewService(serviceOptions)
		}
	case 6:
		var mode snellv6.Mode
		mode, err = snellv6.ParseMode(options.V6Options.Mode)
		if err != nil {
			return nil, err
		}
		serviceOptions := snellv6.ServerOptions{
			PSK:     []byte(options.PSK),
			Mode:    mode,
			Handler: inbound,
		}
		if len(options.Users) > 0 {
			var service *snellv6.MultiService[option.SnellUser]
			service, err = snellv6.NewMultiService[option.SnellUser](serviceOptions)
			if err != nil {
				return nil, err
			}
			err = service.UpdateUsers(options.Users, userKeys(options.Users))
			inbound.service = service
			inbound.multiService = service
		} else {
			inbound.service, err = snellv6.NewService(serviceOptions)
		}
	case 0:
		return nil, E.New("snell: missing version")
	default:
		return nil, E.New("snell: unsupported version: ", options.Version)
	}
	if err != nil {
		return nil, err
	}
	inbound.listener = listener.New(listener.Options{
		Context:           ctx,
		Logger:            logger,
		Network:           []string{N.NetworkTCP},
		Listen:            options.ListenOptions,
		ConnectionHandler: inbound,
	})
	return inbound, nil
}

func (h *Inbound) AcceptedConns() *usersession.Accepted {
	return &h.accepted
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	// Added first, so run last: once the listener is closed.
	scope.Add(h.accepted.Close)
	err := h.listener.Start()
	if err != nil {
		return err
	}
	// The scope runs its cleanups last to first, so the listener closes before
	// this. An inbound that was removed, or rebuilt because its users could not
	// be swapped in place, would otherwise go on serving a reused connection.
	scope.Add(func() error {
		h.closeSessions(func(string) bool {
			return true
		})
		return nil
	})
	scope.Add(h.listener.Close)
	return nil
}

func (h *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	conn, onClose, ok := h.accepted.Track(conn, onClose)
	if !ok {
		return
	}
	// Untracking on return is not too early: the service does not return
	// while it reuses the connection. Where it returns at once, the request
	// owns the connection, and closing its routed connection closes this one.
	tracked := h.trackSession(conn)
	defer h.untrackSession(tracked)
	ctx = context.WithValue(ctx, (*sessionKey)(nil), tracked)
	err := h.service.NewConnection(adapter.WithContext(ctx, &metadata), conn, metadata.Source, onClose)
	if err != nil {
		N.CloseOnHandshakeFailure(conn, onClose, err)
		if E.IsClosedOrCanceled(err) {
			h.logger.DebugContext(ctx, "connection closed: ", err)
		} else {
			h.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", metadata.Source))
		}
	}
}

func (h *Inbound) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	_, metadata := adapter.ExtendContext(ctx)
	if source.IsValid() {
		metadata.Source = source
	}
	if destination.IsValid() {
		metadata.Destination = destination
	}
	h.newConnection(ctx, conn, *metadata, onClose)
}

func (h *Inbound) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	_, metadata := adapter.ExtendContext(ctx)
	if source.IsValid() {
		metadata.Source = source
	}
	if destination.IsValid() {
		metadata.Destination = destination
	}
	h.newPacketConnection(ctx, conn, *metadata, onClose)
}

func (h *Inbound) newConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	if h.multiService != nil {
		authUser, loaded := auth.UserFromContext[option.SnellUser](ctx)
		if !loaded {
			N.CloseOnHandshakeFailure(conn, onClose, os.ErrInvalid)
			return
		}
		// Authentication and routing are not one step: the user can have been
		// dropped from the inbound in between, see newPacketConnection.
		userIndex, enabled := (*h.users.Load())[authUser]
		if !enabled {
			h.logger.ErrorContext(ctx, "[", authUser.Name, "] rejected connection to ", metadata.Destination, ": user removed")
			N.CloseOnHandshakeFailure(conn, onClose, os.ErrPermission)
			return
		}
		user := authUser.Name
		if user == "" {
			user = F.ToString(userIndex)
		} else {
			metadata.User = user
		}
		h.bindSession(ctx, metadata.User)
		h.logger.InfoContext(ctx, "[", user, "] inbound connection to ", metadata.Destination)
	} else {
		h.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination)
	}
	h.router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (h *Inbound) newPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	// The snell client in Surge rejects UDP responses with domain addresses.
	metadata.UDPDisableDomainUnmapping = true
	if h.multiService != nil {
		authUser, loaded := auth.UserFromContext[option.SnellUser](ctx)
		if !loaded {
			N.CloseOnHandshakeFailure(conn, onClose, os.ErrInvalid)
			return
		}
		// The service authenticates a UDP request on arrival and then waits,
		// without a deadline, for the first datagram before calling us. The
		// client chooses when to send it, so the user may be gone from the
		// inbound by now, and a request that has not been routed yet is not a
		// session anybody else could cut.
		userIndex, enabled := (*h.users.Load())[authUser]
		if !enabled {
			h.logger.ErrorContext(ctx, "[", authUser.Name, "] rejected packet connection from ", metadata.Source, ": user removed")
			N.CloseOnHandshakeFailure(conn, onClose, os.ErrPermission)
			return
		}
		user := authUser.Name
		if user == "" {
			user = F.ToString(userIndex)
		} else {
			metadata.User = user
		}
		h.logger.InfoContext(ctx, "[", user, "] inbound packet connection from ", metadata.Source)
	} else {
		h.logger.InfoContext(ctx, "inbound packet connection from ", metadata.Source)
	}
	h.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}
