package core

import (
	"context"
	"sync"

	suiShadowsocks "github.com/alireza0/s-ui/core/protocol/shadowsocks"
	"github.com/alireza0/s-ui/logger"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/service"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/service/ssmapi"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	sing "github.com/sagernet/sing/service"
)

// The users of an SSM API service live in the service's memory only. Each
// change through the API overwrites the user list of its Shadowsocks inbounds
// with all of them, and nothing ever withdraws them: in sing-box a service and
// its inbounds stop at the same time, so there is no need. Here a service is
// taken out of a running core, when it is deleted and each time it is edited,
// which would leave its users proxying through an inbound that no API can
// list them on or delete them from any more.
//
// ssmAPIService keeps hold of the inbounds its service was created for, so
// that RemoveService can pass them to releaseSSMServers.
//
// The service also lays its hands on those inbounds earlier than it can know
// that it will run. Its constructor installs its traffic tracker on every one
// of them, and its start begins by loading the users of its cache file into
// them, before it tries to listen. In sing-box that order costs nothing: all
// services are built before any is started, and a failure stops the program.
// Here services are added to a core that is running, and the add can still be
// turned down, because the tag exists or the port is in use. The inbound was
// then left reporting to the tracker of a service that had been thrown away,
// so the SSM API that really serves it stopped counting. The service is
// therefore constructed against placeholders for the inbounds, which hold back
// whatever it sets and release it to the real inbound once it has started.
type ssmAPIService struct {
	adapter.Service
	logger   log.ContextLogger
	inbounds *ssmInboundManager
	servers  []*suiShadowsocks.MultiInbound
}

func (s *ssmAPIService) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	err := s.Service.Start(stage, scope)
	if err != nil || stage != adapter.StartStateStart {
		return err
	}
	for _, server := range s.inbounds.servers {
		// Only logged: the service itself drops this error when it loads the
		// users of its cache, and by now the tracker is on the inbound, so
		// the service must not be refused any more.
		if err = server.start(); err != nil {
			s.logger.Error(E.Cause(err, "update users of inbound/", server.Type(), "[", server.Tag(), "]"))
		}
	}
	return nil
}

func registerSSMAPIService(registry *service.Registry) {
	service.Register[option.SSMAPIServiceOptions](registry, C.TypeSSMAPI, func(ctx context.Context, logger log.ContextLogger, tag string, options option.SSMAPIServiceOptions) (adapter.Service, error) {
		inboundManager := sing.FromContext[adapter.InboundManager](ctx)
		inbounds := &ssmInboundManager{InboundManager: inboundManager}
		inner, err := ssmapi.NewService(sing.ContextWithRegistry(ctx, ssmRegistry{sing.RegistryFromContext(ctx), inbounds}), logger, tag, options)
		if err != nil {
			return nil, err
		}
		managed := &ssmAPIService{Service: inner, logger: logger, inbounds: inbounds}
		for _, entry := range options.Servers.Entries() {
			inbound, _ := inboundManager.Get(entry.Value)
			if server, isMulti := inbound.(*suiShadowsocks.MultiInbound); isMulti {
				managed.servers = append(managed.servers, server)
			}
		}
		return managed, nil
	})
}

// ssmRegistry is what an SSM API service sees as the registry of its context.
// It answers every lookup from the box's registry, except the one for the
// inbound manager.
type ssmRegistry struct {
	sing.Registry
	inbounds adapter.InboundManager
}

func (r ssmRegistry) Get(serviceType any) any {
	if serviceType == common.DefaultValue[*adapter.InboundManager]() {
		return r.inbounds
	}
	return r.Registry.Get(serviceType)
}

// ssmInboundManager gives an SSM API service a placeholder in place of each
// inbound it is able to manage, and keeps a list of them for the moment the
// service starts.
type ssmInboundManager struct {
	adapter.InboundManager
	servers []*ssmServer
}

func (m *ssmInboundManager) Get(tag string) (adapter.Inbound, bool) {
	inbound, loaded := m.InboundManager.Get(tag)
	if managed, isManaged := inbound.(adapter.ManagedSSMServer); isManaged {
		server := &ssmServer{ManagedSSMServer: managed}
		m.servers = append(m.servers, server)
		return server, loaded
	}
	return inbound, loaded
}

// ssmServer is the placeholder for one inbound under an SSM API service. As
// long as the service has not started it only remembers the tracker and the
// users it is given; afterwards it forwards them to the inbound directly.
type ssmServer struct {
	adapter.ManagedSSMServer
	access   sync.Mutex
	started  bool
	tracker  adapter.SSMTracker
	hasUsers bool
	users    []string
	uPSKs    []string
}

func (s *ssmServer) SetTracker(tracker adapter.SSMTracker) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.started {
		s.ManagedSSMServer.SetTracker(tracker)
		return
	}
	s.tracker = tracker
}

func (s *ssmServer) UpdateUsers(users []string, uPSKs []string) error {
	s.access.Lock()
	defer s.access.Unlock()
	if s.started {
		return s.ManagedSSMServer.UpdateUsers(users, uPSKs)
	}
	s.hasUsers, s.users, s.uPSKs = true, users, uPSKs
	return nil
}

// start gives the inbound what was held back: the tracker before the users, so
// that a user who can connect is already counted. If the service never set
// users, those of the inbound stay as they are.
func (s *ssmServer) start() error {
	s.access.Lock()
	defer s.access.Unlock()
	s.started = true
	s.ManagedSSMServer.SetTracker(s.tracker)
	if !s.hasUsers {
		return nil
	}
	return s.ManagedSSMServer.UpdateUsers(s.users, s.uPSKs)
}

// releaseSSMServers leaves the inbounds of an SSM API service that has been
// removed as a restart of the core would: serving the users of their own
// configuration, with nothing connected. An inbound that has been replaced in
// the meantime is skipped, because the service never wrote to the new one.
func (s *Box) releaseSSMServers(servers []*suiShadowsocks.MultiInbound) {
	for _, server := range servers {
		tag := server.Tag()
		if current, _ := s.inbound.Get(tag); current != adapter.Inbound(server) {
			continue
		}
		err := server.RestoreUsers()
		if err != nil {
			logger.Warning("restore users of inbound ", tag, ": ", err)
		}
		// Any connection may belong to a user of the service, the inbound
		// cannot tell them from its own any more.
		closed := s.sessionTracker.CloseByInbound(tag)
		cut := server.CloseUserSessions(nil)
		logger.Debug("SSM API service removed from inbound ", tag, ", closed ", closed, " connections and ", cut, " sessions")
	}
}
