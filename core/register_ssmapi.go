package core

import (
	"context"

	suiShadowsocks "github.com/alireza0/s-ui/core/protocol/shadowsocks"
	"github.com/alireza0/s-ui/logger"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/service"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/service/ssmapi"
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
type ssmAPIService struct {
	adapter.Service
	servers []*suiShadowsocks.MultiInbound
}

// Start undoes what a start that fails has already done. The users of a cache
// file are written to the inbounds before the service listens, and a service
// that cannot start is closed without ever being added: RemoveService will
// never see it.
func (s *ssmAPIService) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	err := s.Service.Start(stage, scope)
	if err != nil {
		for _, server := range s.servers {
			_ = server.RestoreUsers()
		}
	}
	return err
}

func registerSSMAPIService(registry *service.Registry) {
	service.Register[option.SSMAPIServiceOptions](registry, C.TypeSSMAPI, func(ctx context.Context, logger log.ContextLogger, tag string, options option.SSMAPIServiceOptions) (adapter.Service, error) {
		inner, err := ssmapi.NewService(ctx, logger, tag, options)
		if err != nil {
			return nil, err
		}
		managed := &ssmAPIService{Service: inner}
		inboundManager := sing.FromContext[adapter.InboundManager](ctx)
		for _, entry := range options.Servers.Entries() {
			inbound, _ := inboundManager.Get(entry.Value)
			if server, isMulti := inbound.(*suiShadowsocks.MultiInbound); isMulti {
				managed.servers = append(managed.servers, server)
			}
		}
		return managed, nil
	})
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
