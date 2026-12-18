package core

import (
	"github.com/alireza0/s-ui/core/usersession"
	"github.com/alireza0/s-ui/logger"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
)

// Each method below takes the live box once via running() and then works from
// that single reference. The managers come off the box rather than from
// package-level vars, so an add cannot be applied to a manager belonging to a
// box that has since been replaced by a restart.

func (c *Core) AddInbound(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var inbound_config option.Inbound
	if err = inbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	err = box.inbound.Create(
		box.scope.Context(),
		box.inboundRouter,
		box.logFactory.NewLogger("inbound/"+inbound_config.Type+"["+inbound_config.Tag+"]"),
		inbound_config.Tag,
		inbound_config.Type,
		inbound_config.Options)
	if err != nil {
		return err
	}
	// Only once it was created: a refused duplicate leaves the users of the
	// inbound that holds the tag alone.
	names, listed := inboundUserNames(inbound_config.Options)
	box.sessionTracker.setInboundUsers(inbound_config.Tag, names, listed)
	return nil
}

func (c *Core) RemoveInbound(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove inbound: ", tag)
	// What the inbound has accepted outlives it, for a save that changed
	// nothing its clients logged in with; CloseByInbound ends it.
	inbound, found := box.inbound.Get(tag)
	holder, holds := inbound.(usersession.AcceptedHolder)
	if found && holds {
		holder.AcceptedConns().Retire()
	}
	err = box.inbound.Remove(tag)
	// An empty list rather than none: what the removed inbound still holds is
	// turned away until a replacement brings users of its own.
	box.sessionTracker.setInboundUsers(tag, map[string]struct{}{}, true)
	if found && holds {
		box.sessionTracker.retire(tag, holder.AcceptedConns())
	}
	return err
}

func (c *Core) AddOutbound(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var outbound_config option.Outbound
	if err = outbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	outboundCtx := adapter.WithContext(box.scope.Context(), &adapter.InboundContext{
		Outbound: outbound_config.Tag,
	})

	return box.outbound.Create(
		outboundCtx,
		box.router,
		box.logFactory.NewLogger("outbound/"+outbound_config.Type+"["+outbound_config.Tag+"]"),
		outbound_config.Tag,
		outbound_config.Type,
		outbound_config.Options)
}

// ReplaceOutbound swaps the outbound oldTag for the one in config, which is
// what an edit does. It returns os.ErrInvalid when the core has no outbound
// oldTag.
func (c *Core) ReplaceOutbound(oldTag string, config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var outbound_config option.Outbound
	if err = outbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	outboundCtx := adapter.WithContext(box.scope.Context(), &adapter.InboundContext{
		Outbound: outbound_config.Tag,
	})

	logger.Info("replace outbound: ", oldTag)
	return box.outbound.Replace(
		outboundCtx,
		box.router,
		box.logFactory.NewLogger("outbound/"+outbound_config.Type+"["+outbound_config.Tag+"]"),
		oldTag,
		outbound_config.Tag,
		outbound_config.Type,
		outbound_config.Options)
}

func (c *Core) RemoveOutbound(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove outbound: ", tag)
	return box.outbound.Remove(tag)
}

func (c *Core) AddEndpoint(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var endpoint_config option.Endpoint
	if err = endpoint_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}
	// The tag namespace is shared with the outbounds, which the endpoint
	// manager cannot see; checked here, before the endpoint is built.
	if _, loaded := box.outbound.Outbound(endpoint_config.Tag); loaded {
		return E.New("duplicate outbound/endpoint tag: ", endpoint_config.Tag)
	}

	return box.endpoint.Create(
		box.scope.Context(),
		box.router,
		box.logFactory.NewLogger("endpoint/"+endpoint_config.Type+"["+endpoint_config.Tag+"]"),
		endpoint_config.Tag,
		endpoint_config.Type,
		endpoint_config.Options)
}

// CheckEndpoint builds the endpoint described by config just as AddEndpoint
// would, but does not add or start it. It validates an edit that the running
// core is not given and that takes effect only when the core starts again.
func (c *Core) CheckEndpoint(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var endpoint_config option.Endpoint
	if err = endpoint_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	return box.endpoint.Check(
		box.scope.Context(),
		box.router,
		box.logFactory.NewLogger("endpoint/"+endpoint_config.Type+"["+endpoint_config.Tag+"]"),
		endpoint_config.Tag,
		endpoint_config.Type,
		endpoint_config.Options)
}

func (c *Core) RemoveEndpoint(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove endpoint: ", tag)
	return box.endpoint.Remove(tag)
}

func (c *Core) AddService(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var srv_config option.Service
	if err = srv_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	return box.service.Create(
		box.scope.Context(),
		box.logFactory.NewLogger("service/"+srv_config.Type+"["+srv_config.Tag+"]"),
		srv_config.Tag,
		srv_config.Type,
		srv_config.Options)
}

func (c *Core) RemoveService(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove service: ", tag)
	srv, _ := box.service.Get(tag)
	err = box.service.Remove(tag)
	// The users are taken back after the API has been closed: a request it
	// still accepted would put them on the inbound again.
	if managed, isSSM := srv.(*ssmAPIService); isSSM {
		box.releaseSSMServers(managed.servers)
	}
	return err
}
