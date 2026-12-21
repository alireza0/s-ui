package core

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	mDNS "github.com/miekg/dns"
)

// The route rules, the rule-sets and the whole DNS section live in four parts
// of the box: the DNS transports, the DNS router, the router and the reference
// manager. sing-box builds them once and offers no way to change their rules
// afterwards, so a change to any of them used to mean a restart of the core,
// dropping every connection of every client.
//
// Instead they are built as a set, a routing generation, and the rest of the
// box never holds them directly: the inbounds, outbounds, endpoints and
// services are given the proxies below, which pass every call on to the
// generation in use. A change builds and starts a whole new generation beside
// the running one, from the new config, and only once it is up does the box
// switch to it. If the new one cannot be built, nothing changes and the error
// goes back to the caller. Connections already routed keep going; the next
// ones are routed by the new rules.
//
// The old generation is closed a little later, not at once: a connection
// halfway through its rules may still be waiting on its DNS router.
var retireDelay = 10 * time.Second

// reloadTimeout bounds how long a new generation may take to start. A remote
// rule-set it has to download has no timeout of its own, and the panel waits
// on the reload with the database locked.
var reloadTimeout = 30 * time.Second

const (
	partDNSTransport = "dns-transport"
	partDNSRouter    = "dns-router"
	partRouter       = "router"
	partReference    = "reference manager"
)

// routingStages lists the order the parts start in at each stage of a reload,
// which is the order NewBox starts them in.
var routingStages = []struct {
	stage adapter.StartStage
	parts []string
}{
	{adapter.StartStateInitialize, []string{partDNSTransport, partDNSRouter, partRouter}},
	{adapter.StartStateStart, []string{partDNSTransport, partRouter, partDNSRouter}},
	{adapter.StartStatePostStart, []string{partDNSTransport, partDNSRouter, partRouter}},
	{adapter.StartStateStarted, []string{partDNSTransport, partDNSRouter, partRouter, partReference}},
}

// routing is one generation. Each part has a scope of its own, so that the box
// can close each at its usual place when it closes, and a reload can close a
// whole generation on its own.
type routing struct {
	// ends everything the generation started, a download included
	cancel    context.CancelFunc
	transport *dns.TransportManager
	dnsRouter *dns.Router
	router    *route.Router
	reference *route.ReferenceManager
	scopes    map[string]*adapter.Scope
}

func (r *routing) part(name string) adapter.Lifecycle {
	switch name {
	case partDNSTransport:
		return r.transport
	case partDNSRouter:
		return r.dnsRouter
	case partRouter:
		return r.router
	default:
		return r.reference
	}
}

func (r *routing) start(name string, stage adapter.StartStage) error {
	return r.scopes[name].Start(name, r.part(name), stage)
}

// close closes the parts in the reverse of their start order.
func (r *routing) close() error {
	var errs []error
	for _, name := range []string{partReference, partRouter, partDNSRouter, partDNSTransport} {
		errs = append(errs, r.scopes[name].Close())
	}
	r.cancel()
	return E.Errors(errs...)
}

// routingBuilder holds what a generation is built from, which is the same for
// every generation of a box.
type routingBuilder struct {
	ctx        context.Context
	logFactory log.Factory
	registry   adapter.DNSTransportRegistry
	outbound   adapter.OutboundManager
	// the trackers every router is given, in the order NewBox appends them
	trackers []adapter.ConnectionTracker
}

// build makes a generation from the options, up to the point where the router
// has its rules. finish completes it, once the outbounds and endpoints it may
// name exist. A reload calls one after the other.
func (b *routingBuilder) build(options option.Options) (*routing, error) {
	routeOptions := common.PtrValueOrDefault(options.Route)
	dnsOptions := common.PtrValueOrDefault(options.DNS)

	// The parts find each other through the context, and the rules find the
	// rule-sets of their router there. A generation gets a registry of its
	// own, in which they are the parts of this generation; everything else
	// in it is the box's.
	ctx, cancel := context.WithCancel(b.ctx)
	ctx = service.ExtendContext(ctx)
	built := false
	defer func() {
		if !built {
			cancel()
		}
	}()
	transport := dns.NewTransportManager(b.registry, b.outbound, dnsOptions.Final)
	ctx = service.ContextWith[adapter.DNSTransportManager](ctx, transport)
	dnsRouter, err := dns.NewRouter(ctx, b.logFactory, dnsOptions)
	if err != nil {
		return nil, E.Cause(err, "initialize DNS router")
	}
	ctx = service.ContextWith[adapter.DNSRouter](ctx, dnsRouter)
	ctx = service.ContextWith[adapter.DNSRuleSetUpdateValidator](ctx, dnsRouter)
	router := route.NewRouter(ctx, b.logFactory, routeOptions, dnsOptions)
	ctx = service.ContextWith[adapter.Router](ctx, router)
	if err = router.Initialize(routeOptions.Rules, routeOptions.RuleSet); err != nil {
		return nil, E.Cause(err, "initialize router")
	}
	for i, transportOptions := range dnsOptions.Servers {
		tag := transportOptions.Tag
		if tag == "" {
			tag = F.ToString(i)
		}
		err = transport.Create(
			ctx,
			b.logFactory.NewLogger(F.ToString("dns/", transportOptions.Type, "[", tag, "]")),
			tag,
			transportOptions.Type,
			transportOptions.Options,
		)
		if err != nil {
			return nil, E.Cause(err, "initialize DNS server[", i, "]")
		}
	}
	gen := &routing{
		cancel:    cancel,
		transport: transport,
		dnsRouter: dnsRouter,
		router:    router,
		reference: route.NewReferenceManager(ctx, b.logFactory.NewLogger("reference"), options),
		scopes:    make(map[string]*adapter.Scope),
	}
	for _, name := range []string{partDNSTransport, partDNSRouter, partRouter, partReference} {
		gen.scopes[name] = adapter.NewScope(ctx, b.logFactory.Logger())
	}
	built = true
	return gen, nil
}

func (b *routingBuilder) finish(gen *routing, options option.Options) error {
	dnsOptions := common.PtrValueOrDefault(options.DNS)
	err := gen.transport.Initialize(func() (adapter.DNSTransport, error) {
		return b.registry.CreateDNSTransport(
			b.ctx,
			b.logFactory.NewLogger("dns/local"),
			"local",
			C.DNSTypeLocal,
			&option.LocalDNSServerOptions{},
		)
	})
	if err != nil {
		return err
	}
	if err = gen.dnsRouter.Initialize(dnsOptions.Rules); err != nil {
		return E.Cause(err, "initialize dns router")
	}
	if err = gen.router.ValidateRuleActions(); err != nil {
		return E.Cause(err, "initialize router")
	}
	return nil
}

// routingHolder is the box's side of the generations: the one in use, the ones
// waiting to be closed, and the lock that keeps a reload and the close of the
// box apart.
type routingHolder struct {
	builder routingBuilder
	logger  log.ContextLogger
	active  atomic.Pointer[routing]

	access   sync.Mutex
	closed   bool
	retiring map[*routing]*time.Timer
}

func (h *routingHolder) current() *routing {
	return h.active.Load()
}

// parts makes the stand-ins the box starts and closes in place of the parts.
func (h *routingHolder) parts() map[string]*routingPart {
	parts := make(map[string]*routingPart)
	for _, name := range []string{partDNSTransport, partDNSRouter, partRouter, partReference} {
		parts[name] = &routingPart{holder: h, name: name}
	}
	return parts
}

// routingPart stands in for one part of the generation in use when the box
// starts and closes its components, so each keeps its place in the order.
type routingPart struct {
	holder *routingHolder
	name   string
	once   sync.Once
}

func (p *routingPart) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	p.once.Do(func() {
		scope.Add(func() error { return p.holder.closePart(p.name) })
	})
	return p.holder.current().start(p.name, stage)
}

func (h *routingHolder) closePart(name string) error {
	h.access.Lock()
	defer h.access.Unlock()
	h.closed = true
	// Whatever was waiting to be closed goes with the box.
	for gen, timer := range h.retiring {
		timer.Stop()
		_ = gen.close()
		delete(h.retiring, gen)
	}
	return h.current().scopes[name].Close()
}

// reload builds and starts a generation from options and puts it in place of
// the one in use. On failure the one in use stays.
func (h *routingHolder) reload(options option.Options) error {
	h.access.Lock()
	defer h.access.Unlock()
	if h.closed {
		return E.New("sing-box is closing")
	}
	gen, err := h.builder.build(options)
	if err != nil {
		return err
	}
	if err = h.builder.finish(gen, options); err != nil {
		_ = gen.close()
		return err
	}
	for _, tracker := range h.builder.trackers {
		gen.router.AppendTracker(tracker)
	}
	expired := time.AfterFunc(reloadTimeout, gen.cancel)
	for _, step := range routingStages {
		for _, name := range step.parts {
			if err = gen.start(name, step.stage); err != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	if !expired.Stop() {
		timeout := E.New("the new routing did not start within ", reloadTimeout)
		if err != nil {
			timeout = E.Cause(err, timeout.Error())
		}
		err = timeout
	}
	if err != nil {
		_ = gen.close()
		return err
	}
	old := h.active.Swap(gen)
	if h.retiring == nil {
		h.retiring = make(map[*routing]*time.Timer)
	}
	h.retiring[old] = time.AfterFunc(retireDelay, func() {
		h.access.Lock()
		_, waiting := h.retiring[old]
		delete(h.retiring, old)
		h.access.Unlock()
		if waiting {
			if err := old.close(); err != nil {
				h.logger.Warn("close previous routing: ", err)
			}
		}
	})
	h.logger.Info("routing reloaded")
	return nil
}

// The proxies the rest of the box holds instead of the parts themselves. Their
// own Start does nothing: the parts are started through the generation.

type routerProxy struct{ holder *routingHolder }

var _ adapter.Router = (*routerProxy)(nil)

func (p *routerProxy) r() *route.Router { return p.holder.current().router }

func (p *routerProxy) Start(adapter.StartStage, *adapter.Scope) error { return nil }

func (p *routerProxy) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	return p.r().RouteConnection(ctx, conn, metadata)
}

func (p *routerProxy) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	return p.r().RoutePacketConnection(ctx, conn, metadata)
}

func (p *routerProxy) PreMatch(metadata adapter.InboundContext, firstPacket []byte) adapter.PreMatchResult {
	return p.r().PreMatch(metadata, firstPacket)
}

func (p *routerProxy) HijackDNSPacket(ctx context.Context, payload []byte, writer N.PacketWriter, metadata adapter.InboundContext) {
	p.r().HijackDNSPacket(ctx, payload, writer, metadata)
}

func (p *routerProxy) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	p.r().RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (p *routerProxy) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	p.r().RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

func (p *routerProxy) RuleSet(tag string) (adapter.RuleSet, bool) { return p.r().RuleSet(tag) }
func (p *routerProxy) Rules() []adapter.Rule                      { return p.r().Rules() }
func (p *routerProxy) NeedFindProcess() bool                      { return p.r().NeedFindProcess() }
func (p *routerProxy) NeedFindNeighbor() bool                     { return p.r().NeedFindNeighbor() }
func (p *routerProxy) NeighborResolver() adapter.NeighborResolver { return p.r().NeighborResolver() }
func (p *routerProxy) ResetNetwork()                              { p.r().ResetNetwork() }

// AppendTracker is kept for every generation to come, not only the current.
func (p *routerProxy) AppendTracker(tracker adapter.ConnectionTracker) {
	p.holder.builder.trackers = append(p.holder.builder.trackers, tracker)
	p.r().AppendTracker(tracker)
}

type dnsRouterProxy struct{ holder *routingHolder }

var (
	_ adapter.DNSRouter                 = (*dnsRouterProxy)(nil)
	_ adapter.DNSRuleSetUpdateValidator = (*dnsRouterProxy)(nil)
)

func (p *dnsRouterProxy) d() *dns.Router { return p.holder.current().dnsRouter }

func (p *dnsRouterProxy) Start(adapter.StartStage, *adapter.Scope) error { return nil }

func (p *dnsRouterProxy) Exchange(ctx context.Context, message *mDNS.Msg, options adapter.DNSQueryOptions) (*mDNS.Msg, error) {
	return p.d().Exchange(ctx, message, options)
}

func (p *dnsRouterProxy) ExchangeAsync(ctx context.Context, message *mDNS.Msg, options adapter.DNSQueryOptions, callback func(response *mDNS.Msg, err error)) {
	p.d().ExchangeAsync(ctx, message, options, callback)
}

func (p *dnsRouterProxy) Lookup(ctx context.Context, domain string, options adapter.DNSQueryOptions) ([]netip.Addr, error) {
	return p.d().Lookup(ctx, domain, options)
}

func (p *dnsRouterProxy) ClearCache() { p.d().ClearCache() }
func (p *dnsRouterProxy) LookupReverseMapping(ip netip.Addr) (string, bool) {
	return p.d().LookupReverseMapping(ip)
}
func (p *dnsRouterProxy) LookupECHPublicName(domain string) string {
	return p.d().LookupECHPublicName(domain)
}
func (p *dnsRouterProxy) ResetNetwork() { p.d().ResetNetwork() }

func (p *dnsRouterProxy) ValidateRuleSetMetadataUpdate(tag string, metadata adapter.RuleSetMetadata) error {
	return p.d().ValidateRuleSetMetadataUpdate(tag, metadata)
}

type dnsTransportProxy struct{ holder *routingHolder }

var _ adapter.DNSTransportManager = (*dnsTransportProxy)(nil)

func (p *dnsTransportProxy) t() *dns.TransportManager { return p.holder.current().transport }

func (p *dnsTransportProxy) Start(adapter.StartStage, *adapter.Scope) error { return nil }
func (p *dnsTransportProxy) Transports() []adapter.DNSTransport             { return p.t().Transports() }
func (p *dnsTransportProxy) Transport(tag string) (adapter.DNSTransport, bool) {
	return p.t().Transport(tag)
}
func (p *dnsTransportProxy) Default() adapter.DNSTransport   { return p.t().Default() }
func (p *dnsTransportProxy) FakeIP() adapter.FakeIPTransport { return p.t().FakeIP() }

// Create adds to the generation in use only: DNS servers come from the config,
// and a reload builds them anew from it.
func (p *dnsTransportProxy) Create(ctx context.Context, logger log.ContextLogger, tag string, transportType string, options any) error {
	return p.t().Create(ctx, logger, tag, transportType, options)
}
