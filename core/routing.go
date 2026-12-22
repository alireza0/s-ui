package core

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/experimental/clashmode"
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
// generation in use. A change prepares a whole new generation beside the
// running one, from the new config, and once that is up it is applied: the box
// switches to it in an instant. If it cannot be built or started, nothing
// changes and the error goes back to the caller. Connections already routed
// keep going; the next ones are routed by the new rules.
//
// The old generation is closed a little later, not at once: a connection may be
// halfway through its rules, and a rule-set that is closed matches nothing. The
// delay is on top of the time those rules can take.
var retireDelay = 10 * time.Second

// reloadTimeout bounds how long a new generation may take to start. A remote
// rule-set it has to download has no timeout of its own, and an operator is
// waiting for the answer.
var reloadTimeout = 30 * time.Second

const (
	partDNSTransport = "dns-transport"
	partDNSRouter    = "dns-router"
	partRouter       = "router"
	partHTTP         = "rule-set http-client"
	partReference    = "reference manager"
)

// routingStages lists the order the parts start in while a generation is
// prepared, which is the order a box starts them in. The reference manager is
// left to Apply.
var routingStages = []struct {
	stage adapter.StartStage
	parts []string
}{
	{adapter.StartStateInitialize, []string{partDNSTransport, partDNSRouter, partRouter}},
	{adapter.StartStateStart, []string{partDNSTransport, partHTTP, partRouter, partDNSRouter}},
	{adapter.StartStatePostStart, []string{partDNSTransport, partDNSRouter, partRouter}},
	{adapter.StartStateStarted, []string{partDNSTransport, partDNSRouter, partRouter}},
}

// routing is one generation. Each part has a scope of its own, so that the box
// can close each at its usual place when it closes, and a reload can close a
// whole generation on its own.
type routing struct {
	// ends everything the generation started, a download included
	cancel    context.CancelFunc
	transport *dns.TransportManager
	dnsRouter *dns.Router
	http      *routingHTTP
	router    *route.Router
	reference *route.ReferenceManager
	// see boundToBox
	bound bool
	// the clash modes its rules name, and the tags of its rule-sets
	clashModes  []string
	ruleSetTags map[string]bool
	ruleSets    *ruleSetMemory
	// see pinsDefaultDNS
	pinsDefaultDNS bool
	// how long its rules may hold up a connection, see rulesDuration
	settle time.Duration
	// A reload may come between the publishing of the box and the last stage of
	// its start, which starts the reference manager of the generation in use.
	referenceOnce sync.Once
	scopes        map[string]*adapter.Scope
}

func (r *routing) part(name string) adapter.Lifecycle {
	switch name {
	case partDNSTransport:
		return r.transport
	case partDNSRouter:
		return r.dnsRouter
	case partHTTP:
		return r.http
	case partRouter:
		return r.router
	default:
		return r.reference
	}
}

func (r *routing) start(name string, stage adapter.StartStage) error {
	if name != partReference {
		return r.scopes[name].Start(name, r.part(name), stage)
	}
	var err error
	r.referenceOnce.Do(func() { err = r.scopes[name].Start(name, r.part(name), stage) })
	return err
}

var errBoxClosing = E.New("sing-box is closing")

// ErrRestartNeeded is what a reload answers when the new routing is sound but
// something outside of it holds on to a part of the old one (see boundToBox).
var ErrRestartNeeded = E.New("the routing can only be replaced by a restart")

// boundToBox tells whether something that outlives a routing generation ties
// itself to a part of it. The DNS servers that take their settings from a VPN
// endpoint or from the resolved service register there, once: a second one is
// refused, or never hears the settings the first was given. A FakeIP server
// has handed out addresses that only its own store can lead back to a domain;
// a second store gives the same addresses to other domains. A TUN inbound
// keeps the rule-sets it takes its routes from. The network manager was told
// at the start whether to watch for the WIFI. None can follow a reload.
func boundToBox(options option.Options) bool {
	if usesWIFI(options) {
		return true
	}
	for _, server := range common.PtrValueOrDefault(options.DNS).Servers {
		switch server.Type {
		case C.DNSTypeTailscale, C.DNSTypeOpenVPN, C.DNSTypeOpenConnect, C.TypeResolved, C.DNSTypeFakeIP:
			return true
		}
	}
	for _, inbound := range options.Inbounds {
		if tun, isTun := inbound.Options.(*option.TunInboundOptions); isTun &&
			len(tun.RouteAddressSet)+len(tun.RouteExcludeAddressSet) > 0 {
			return true
		}
	}
	return false
}

// close closes the parts in the reverse of their start order.
func (r *routing) close() error {
	var errs []error
	for _, name := range []string{partReference, partRouter, partHTTP, partDNSRouter, partDNSTransport} {
		errs = append(errs, r.scopes[name].Close())
	}
	r.cancel()
	return E.Errors(errs...)
}

// ruleSetsUseWIFI tells whether a rule-set has a WIFI rule in it, which only
// shows once it is loaded.
func (r *routing) ruleSetsUseWIFI() bool {
	for tag := range r.ruleSetTags {
		if ruleSet, found := r.router.RuleSet(tag); found && ruleSet.Metadata().ContainsWIFIRule {
			return true
		}
	}
	return false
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
//
// remembered is what the generation in use knows of the rule-sets.
func (b *routingBuilder) build(options option.Options, remembered *ruleSetMemory) (*routing, error) {
	routeOptions := common.PtrValueOrDefault(options.Route)
	dnsOptions := common.PtrValueOrDefault(options.DNS)

	// The parts find each other through the context, and the rules find the
	// rule-sets of their router there. A generation gets a registry of its
	// own, in which they are the parts of this generation; everything else
	// in it is the box's.
	ctx, cancel := context.WithCancel(b.ctx)
	ruleSetTags := make(map[string]bool)
	for _, ruleSet := range routeOptions.RuleSet {
		for _, tag := range ruleSet.Tag {
			ruleSetTags[tag] = true
		}
	}
	ruleSets := remembered.fork(ruleSetTags)
	ctx = service.ContextWithRegistry(ctx, newRoutingRegistry(service.RegistryFromContext(b.ctx), ruleSets))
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
	// The router is made while the context still leads to the DNS router proxy,
	// and keeps that: a DNS stream it hijacks stays with it for as long as the
	// client holds it, long after the DNS router of this generation is closed.
	router := route.NewRouter(ctx, b.logFactory, routeOptions, dnsOptions)
	ctx = service.ContextWith[adapter.DNSRouter](ctx, dnsRouter)
	ctx = service.ContextWith[adapter.DNSRuleSetUpdateValidator](ctx, dnsRouter)
	ctx = service.ContextWith[adapter.Router](ctx, router)
	http := newRoutingHTTP(b.ctx, ctx, b.logFactory.NewLogger("httpclient"), options)
	ctx = service.ContextWith[adapter.HTTPClientManager](ctx, http)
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
		cancel:         cancel,
		transport:      transport,
		dnsRouter:      dnsRouter,
		http:           http,
		router:         router,
		reference:      route.NewReferenceManager(ctx, b.logFactory.NewLogger("reference"), options),
		bound:          boundToBox(options),
		clashModes:     clashmode.CalculateModeList(options),
		ruleSetTags:    ruleSetTags,
		ruleSets:       ruleSets,
		pinsDefaultDNS: pinsDefaultDNS(options),
		settle:         rulesDuration(options),
		scopes:         make(map[string]*adapter.Scope),
	}
	for _, name := range []string{partDNSTransport, partDNSRouter, partHTTP, partRouter, partReference} {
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

	access    sync.Mutex
	closed    bool
	retiring  map[*routing]*time.Timer
	preparing map[*routing]bool
	// clashModes are the modes the clash mode manager was made with, nil when
	// the box has none.
	hasClashMode bool
	clashModes   []string
}

func (h *routingHolder) current() *routing {
	return h.active.Load()
}

// pinsDefaultDNS tells what the outbounds of a box do about the domains they
// dial. With no default resolver it depends on how many DNS servers there are
// when an outbound is made: with one it is told to ask that one, whatever the
// DNS rules say, and with more it goes by the rules.
func pinsDefaultDNS(options option.Options) bool {
	return common.PtrValueOrDefault(options.Route).DefaultDomainResolver == nil &&
		len(common.PtrValueOrDefault(options.DNS).Servers) < 2
}

// parts makes the stand-ins the box starts and closes in place of the parts.
func (h *routingHolder) parts() map[string]*routingPart {
	parts := make(map[string]*routingPart)
	for _, name := range []string{partDNSTransport, partDNSRouter, partHTTP, partRouter, partReference} {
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
	// A generation still being prepared will not be used. It may be waiting on
	// a remote host, and is closed by whoever prepares it.
	for gen := range h.preparing {
		gen.cancel()
	}
	// Whatever was waiting to be closed goes with the box.
	for gen, timer := range h.retiring {
		timer.Stop()
		_ = gen.close()
		delete(h.retiring, gen)
	}
	return h.current().scopes[name].Close()
}

// PreparedRouting is a generation that is up and waits to be used. It has to
// be applied or discarded.
type PreparedRouting struct {
	holder *routingHolder
	gen    *routing
}

// prepare builds and starts a generation from options, beside the one in use.
// The box is not locked meanwhile: this may take as long as a download does.
func (h *routingHolder) prepare(options option.Options) (*PreparedRouting, error) {
	gen, err := h.builder.build(options, h.current().ruleSets)
	if err != nil {
		return nil, err
	}
	if err = h.builder.finish(gen, options); err != nil {
		_ = gen.close()
		return nil, err
	}
	if gen.bound || h.current().bound {
		_ = gen.close()
		return nil, ErrRestartNeeded
	}
	// These two need a restart as well: see pinsDefaultDNS, and the list of clash
	// modes is given to its manager when that is made. But nothing keeps the
	// generation from being tried out first: what does not start here does not
	// start there.
	restart := gen.pinsDefaultDNS != h.current().pinsDefaultDNS || h.hasClashMode && !slices.Equal(gen.clashModes, h.clashModes)
	for _, tracker := range h.builder.trackers {
		gen.router.AppendTracker(tracker)
	}

	h.access.Lock()
	if h.closed {
		h.access.Unlock()
		_ = gen.close()
		return nil, errBoxClosing
	}
	if h.preparing == nil {
		h.preparing = make(map[*routing]bool)
	}
	h.preparing[gen] = true
	h.access.Unlock()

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
	if err == nil && (restart || gen.ruleSetsUseWIFI()) {
		err = ErrRestartNeeded // see boundToBox
	}
	prepared := &PreparedRouting{holder: h, gen: gen}
	if err != nil {
		prepared.Discard()
		return nil, err
	}
	return prepared, nil
}

// Discard closes a generation that will not be used.
func (p *PreparedRouting) Discard() {
	p.holder.access.Lock()
	delete(p.holder.preparing, p.gen)
	p.holder.access.Unlock()
	_ = p.gen.close()
}

// Apply puts the generation in place of the one in use. It fails only when the
// box is closed, and then the generation is discarded.
func (p *PreparedRouting) Apply() bool {
	h := p.holder
	h.access.Lock()
	delete(h.preparing, p.gen)
	if h.closed {
		h.access.Unlock()
		_ = p.gen.close()
		return false
	}
	defer h.access.Unlock()
	old := h.active.Swap(p.gen)
	// The reference managers change over with the generations: they set how
	// the outbounds treat idle connections, by the rules they were given.
	_ = old.scopes[partReference].Close()
	if err := p.gen.start(partReference, adapter.StartStateStarted); err != nil {
		h.logger.Error("start reference manager: ", err)
	}
	if h.retiring == nil {
		h.retiring = make(map[*routing]*time.Timer)
	}
	h.retiring[old] = time.AfterFunc(retireDelay+old.settle, func() {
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
	return true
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
func (p *routerProxy) ResetNetwork() {
	p.r().ResetNetwork()
	p.holder.current().http.ResetNetwork()
}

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
	options, err := p.holder.queryOptions(options)
	if err != nil {
		return nil, err
	}
	return p.d().Exchange(ctx, message, options)
}

func (p *dnsRouterProxy) ExchangeAsync(ctx context.Context, message *mDNS.Msg, options adapter.DNSQueryOptions, callback func(response *mDNS.Msg, err error)) {
	options, err := p.holder.queryOptions(options)
	if err != nil {
		callback(nil, err)
		return
	}
	p.d().ExchangeAsync(ctx, message, options, callback)
}

func (p *dnsRouterProxy) Lookup(ctx context.Context, domain string, options adapter.DNSQueryOptions) ([]netip.Addr, error) {
	options, err := p.holder.queryOptions(options)
	if err != nil {
		return nil, err
	}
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
	if _, loaded := p.t().Transport(tag); !loaded {
		return nil, false
	}
	return &transportRef{holder: p.holder, tag: tag}, true
}
func (p *dnsTransportProxy) Default() adapter.DNSTransport {
	return &transportRef{holder: p.holder, isDefault: true}
}
func (p *dnsTransportProxy) FakeIP() adapter.FakeIPTransport { return p.t().FakeIP() }

// Create adds to the generation in use only: DNS servers come from the config,
// and a reload builds them anew from it.
func (p *dnsTransportProxy) Create(ctx context.Context, logger log.ContextLogger, tag string, transportType string, options any) error {
	return p.t().Create(ctx, logger, tag, transportType, options)
}

// transportRef is what the box is given for a DNS transport. A dialer looks its
// domain resolver up once, when it is made, and keeps what it gets for as long
// as the outbound lives, so it gets the name of a transport and not one that
// is closed with its generation.
type transportRef struct {
	holder    *routingHolder
	tag       string
	isDefault bool
}

var _ adapter.DNSTransport = (*transportRef)(nil)

func (t *transportRef) resolve() (adapter.DNSTransport, error) {
	manager := t.holder.current().transport
	if t.isDefault {
		return manager.Default(), nil
	}
	transport, loaded := manager.Transport(t.tag)
	if !loaded {
		return nil, E.New("DNS server not found: ", t.tag)
	}
	return transport, nil
}

// queryOptions replaces a transportRef by the transport it stands for: the DNS
// router looks at what a transport can do, which the reference does not tell.
func (h *routingHolder) queryOptions(options adapter.DNSQueryOptions) (adapter.DNSQueryOptions, error) {
	ref, isRef := options.Transport.(*transportRef)
	if !isRef {
		return options, nil
	}
	transport, err := ref.resolve()
	options.Transport = transport
	return options, err
}

func (t *transportRef) Start(adapter.StartStage, *adapter.Scope) error { return nil }

func (t *transportRef) Type() string {
	if transport, err := t.resolve(); err == nil {
		return transport.Type()
	}
	return ""
}

func (t *transportRef) Tag() string {
	if transport, err := t.resolve(); err == nil {
		return transport.Tag()
	}
	return t.tag
}

func (t *transportRef) Dependencies() []string {
	if transport, err := t.resolve(); err == nil {
		return transport.Dependencies()
	}
	return nil
}

func (t *transportRef) Reset() {
	if transport, err := t.resolve(); err == nil {
		transport.Reset()
	}
}

func (t *transportRef) Exchange(ctx context.Context, message *mDNS.Msg) (*mDNS.Msg, error) {
	transport, err := t.resolve()
	if err != nil {
		return nil, err
	}
	return transport.Exchange(ctx, message)
}

func (t *transportRef) ExchangeAsync(ctx context.Context, message *mDNS.Msg, callback func(response *mDNS.Msg, err error)) {
	transport, err := t.resolve()
	if err != nil {
		callback(nil, err)
		return
	}
	transport.ExchangeAsync(ctx, message, callback)
}
