package core

import (
	"context"
	"sync"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	sb "github.com/sagernet/sing-box"
	_ "github.com/sagernet/sing-box/experimental/clashapi"
	_ "github.com/sagernet/sing-box/experimental/v2rayapi"
	"github.com/sagernet/sing-box/option"
	_ "github.com/sagernet/sing-box/transport/v2rayquic"
	"github.com/sagernet/sing/service"
)

// Core owns the running sing-box instance. Everything mutable lives behind mu,
// and the managers are read off the Box rather than cached in package vars, so
// a caller cannot mix managers from one box with an instance from another.
//
// RWMutex because the panel's status poll calls IsRunning on every request and
// must not queue behind a start.
//
// Lock ordering: service.lifecycleMu (outer) before Core.mu (inner).
type Core struct {
	mu        sync.RWMutex
	isRunning bool
	instance  *Box
	// starting is the box of a start under way, and cancelStart ends it.
	starting    *Box
	cancelStart context.CancelCauseFunc
	// Rows drained from instances that failed to start, waiting for the next
	// DrainStats. Such an instance is never published, and its counters exist
	// nowhere else once it is dropped.
	orphanStats []model.Stats

	// Carries the protocol registries. Built once in NewCore and never
	// reassigned, so it needs no lock.
	ctx context.Context
}

func NewCore() *Core {
	ctx := sb.Context(context.Background(), InboundRegistry(), OutboundRegistry(),
		EndpointRegistry(), DNSTransportRegistry(), ServiceRegistry(), CertificateProviderRegistry())
	return &Core{ctx: ctx}
}

func (c *Core) GetCtx() context.Context {
	return c.ctx
}

func (c *Core) GetInstance() *Box {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.instance
}

func (c *Core) IsRunning() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isRunning
}

// running returns the live box, or an error when the core is stopped. One
// RLock, so a caller cannot see isRunning true and then find instance nil.
func (c *Core) running() (*Box, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.isRunning || c.instance == nil {
		return nil, common.NewError("sing-box is not running")
	}
	return c.instance, nil
}

// CheckOptions reads a config the way Start does, and builds nothing. It
// catches what sing-box refuses to parse -- an unknown key, a wrong type, an
// action it does not have -- but not a tag that names nothing.
func (c *Core) CheckOptions(sbConfig []byte) error {
	var opt option.Options
	return opt.UnmarshalJSONContext(c.ctx, sbConfig)
}

// CheckConfig builds everything the config describes and starts none of it. It
// finds what CheckOptions cannot: a tag that names nothing, wherever it is, and
// a part that cannot be made without another. Nothing is dialled or listened on.
func (c *Core) CheckConfig(sbConfig []byte) error {
	var opt option.Options
	if err := opt.UnmarshalJSONContext(c.ctx, sbConfig); err != nil {
		return common.NewErrorf("unmarshal config: %v", err)
	}
	ctx, cancel := context.WithCancel(service.ExtendContext(c.ctx))
	defer cancel()
	box, err := NewBox(Options{Context: ctx, Options: opt})
	if err != nil {
		return err
	}
	err = checkReferences(box, opt, sbConfig)
	releaseEndpoints(ctx, box.endpoint, box.logger)
	_ = box.Close()
	return err
}

// PrepareRouting starts the route rules, rule-sets and DNS section of sbConfig
// beside those the running core uses (see routing.go). The rest of sbConfig has
// to be what the core runs with. The core is not changed until the result is
// applied.
func (c *Core) PrepareRouting(sbConfig []byte) (*PreparedRouting, error) {
	box, err := c.running()
	if err != nil {
		return nil, err
	}
	var opt option.Options
	if err := opt.UnmarshalJSONContext(c.ctx, sbConfig); err != nil {
		return nil, common.NewErrorf("unmarshal config: %v", err)
	}
	return box.PrepareRouting(opt)
}

// Start builds a box from the config and publishes it. The build and the start
// run outside the lock -- they bind listeners and take seconds -- and only the
// publish is locked, so a half-built box is never visible.
//
// The box is published ahead of the final stage of its start rather than at
// the very end. By that stage the inbounds already accept clients, and the
// stage may block on a remote host with no upper bound. An unpublished box
// looks like a stopped core to the stats job, the expiry job and every save,
// so during that wait clients would go uncharged, outlive their quota and
// expiry, and stay in the core after being deleted.
func (c *Core) Start(sbConfig []byte) error {
	var opt option.Options
	// Returned, not just logged: an empty option set starts a box with zero
	// inbounds that reports itself healthy, so the watchdog never retries.
	if err := opt.UnmarshalJSONContext(c.ctx, sbConfig); err != nil {
		return common.NewErrorf("unmarshal config: %v", err)
	}

	// A fresh copy of the service registry per box, as sing-box's run command
	// makes. NewBox registers its parts there, the optional ones (certificate
	// store, NTP time, cache file) only when the config enables them; in c.ctx
	// itself they reached every later box, and a deleted CA was still trusted.
	//
	// The start gets a context of its own, for CancelStart. Some of what a
	// box starts waits on a remote host as long as that host lets it: a
	// rule-set download has no timeout but this context.
	ctx, cancel := context.WithCancelCause(service.ExtendContext(c.ctx))
	instance, err := NewBox(Options{
		Context: ctx,
		Options: opt,
	})
	if err != nil {
		cancel(err)
		return err
	}
	c.mu.Lock()
	c.starting, c.cancelStart = instance, cancel
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.starting == instance {
			c.starting, c.cancelStart = nil, nil
		}
		c.mu.Unlock()
	}()

	if err = instance.start(); err != nil {
		_ = instance.Close()
		// Failing is not the same as having served nobody. Inbounds come up in
		// sequence and each one proxies from the moment it listens, so when a
		// later one gives up -- on an ACME certificate that never arrives, for
		// instance -- the earlier ones have carried client traffic already.
		// Their counters are saved here; otherwise those bytes are billed to no
		// one, again on every retry of the watchdog.
		orphan := *instance.SessionTracker().GetStats()
		c.mu.Lock()
		c.orphanStats = append(c.orphanStats, orphan...)
		c.mu.Unlock()
		return startError(ctx, err)
	}

	c.mu.Lock()
	c.instance = instance
	c.isRunning = true
	c.mu.Unlock()

	if err = instance.finishStart(); err != nil {
		// The box is visible by now, so it goes the way of a stopped one:
		// taken back under the lock first, closed afterwards. What it counted
		// since the last stats run is kept, as for a start that failed sooner.
		_ = c.Stop()
		orphan := *instance.SessionTracker().GetStats()
		c.mu.Lock()
		c.orphanStats = append(c.orphanStats, orphan...)
		c.mu.Unlock()
		return startError(ctx, err)
	}
	return nil
}

// errStartCancelled is the cause CancelStart gives.
var errStartCancelled = common.NewError("core start cancelled")

// startError names the cancellation, when there was one, as the reason a
// start failed.
func startError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return common.NewErrorf("%v: %v", cause, err)
	}
	return err
}

// CancelStart ends a start that is under way, and does nothing otherwise. A
// start can wait on a remote host for as long as that host keeps silent, and
// meanwhile holds the panel's lifecycle lock: a stop, a restart, maintenance
// and a config save would all wait behind it, and the panel could not even
// exit. Those cancel it first. The box's connections are closed as well,
// because not everything started heeds the context: the Clash dashboard
// download does not.
func (c *Core) CancelStart() {
	if c == nil {
		return
	}
	c.mu.RLock()
	instance, cancel := c.starting, c.cancelStart
	c.mu.RUnlock()
	if cancel == nil {
		return
	}
	cancel(errStartCancelled)
	instance.connection.CloseAll()
}

// DrainStats hands out everything counted since it was last called, both by
// the running instance and by instances that served clients from some inbounds
// before their start failed. Like SessionTracker.GetStats it resets what it
// reads, so the rows belong to the caller from then on. The core need not be
// running: the leftovers of a failed start are owed precisely while it is down.
func (c *Core) DrainStats() []model.Stats {
	c.mu.Lock()
	stats := c.orphanStats
	c.orphanStats = nil
	instance := c.instance
	c.mu.Unlock()

	if instance != nil && instance.SessionTracker() != nil {
		stats = append(stats, *instance.SessionTracker().GetStats()...)
	}
	return stats
}

// Stop detaches the instance under the lock and closes it outside, since
// Box.Close shuts down ten manager subsystems in sequence.
func (c *Core) Stop() error {
	c.mu.Lock()
	instance := c.instance
	c.instance = nil
	c.isRunning = false
	c.mu.Unlock()

	if instance == nil {
		return nil
	}
	return instance.Close()
}
