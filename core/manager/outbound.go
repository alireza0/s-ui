package manager

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
)

var _ adapter.OutboundManager = (*OutboundManager)(nil)

type OutboundManager struct {
	logger          log.ContextLogger
	registry        adapter.OutboundRegistry
	endpoint        adapter.EndpointManager
	defaultTag      string
	scopes          componentScopes
	access          sync.RWMutex
	outbounds       []adapter.Outbound
	outboundByTag   map[string]adapter.Outbound
	defaultOutbound adapter.Outbound
	// fallback is the direct outbound built when the core starts with no
	// outbound at all, or when the last one is removed from a running core.
	// The configuration does not contain it, and it is listed only for as long
	// as nothing else is. newFallback builds it.
	fallback    adapter.Outbound
	newFallback func() (adapter.Outbound, error)
}

func NewOutboundManager(logger log.ContextLogger, registry adapter.OutboundRegistry, endpoint adapter.EndpointManager, defaultTag string) *OutboundManager {
	return &OutboundManager{
		logger:        logger,
		registry:      registry,
		endpoint:      endpoint,
		defaultTag:    defaultTag,
		scopes:        newComponentScopes(logger),
		outboundByTag: make(map[string]adapter.Outbound),
	}
}

func outboundName(outbound adapter.Outbound) string {
	return "outbound/" + outbound.Type() + "[" + outbound.Tag() + "]"
}

// Initialize resolves the default outbound while the box is being created, as
// upstream does, so that route rule validation already sees the fallback.
func (m *OutboundManager) Initialize(defaultOutboundFallback func() (adapter.Outbound, error)) error {
	m.access.Lock()
	defer m.access.Unlock()
	m.newFallback = defaultOutboundFallback
	if m.defaultTag != "" && m.defaultOutbound == nil {
		defaultEndpoint, loaded := m.endpoint.Get(m.defaultTag)
		if !loaded {
			return E.New("default outbound not found: ", m.defaultTag)
		}
		m.defaultOutbound = defaultEndpoint
	}
	if m.defaultOutbound == nil {
		directOutbound, err := defaultOutboundFallback()
		if err != nil {
			return E.Cause(err, "create direct outbound for fallback")
		}
		m.outbounds = append(m.outbounds, directOutbound)
		m.outboundByTag[directOutbound.Tag()] = directOutbound
		m.defaultOutbound = directOutbound
		m.fallback = directOutbound
	}
	return nil
}

// configured returns the outbound the configuration holds under a tag. The
// fallback does not count as one, so it can not be removed by its tag and does
// not keep that tag from an outbound that is added. The lock must be held by
// the caller.
func (m *OutboundManager) configured(tag string) (adapter.Outbound, bool) {
	outbound, found := m.outboundByTag[tag]
	if !found || outbound == m.fallback {
		return nil, false
	}
	return outbound, true
}

func (m *OutboundManager) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	m.scopes.attach(stage, scope)
	m.access.RLock()
	outbounds := m.outbounds
	m.access.RUnlock()
	if stage == adapter.StartStateStart {
		return m.startOutbounds(append(slices.Clone(outbounds), common.Map(m.endpoint.Endpoints(), func(it adapter.Endpoint) adapter.Outbound { return it })...))
	}
	for _, outbound := range outbounds {
		lifecycle, isLifecycle := outbound.(adapter.Lifecycle)
		if !isLifecycle {
			continue
		}
		err := m.scopes.start(outboundName(outbound), lifecycle, stage)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *OutboundManager) startOutbounds(outbounds []adapter.Outbound) error {
	started := make(map[string]bool)
	for {
		canContinue := false
	startOne:
		for _, outboundToStart := range outbounds {
			outboundTag := outboundToStart.Tag()
			if started[outboundTag] {
				continue
			}
			dependencies := outboundToStart.Dependencies()
			for _, dependency := range dependencies {
				if !started[dependency] {
					continue startOne
				}
			}
			started[outboundTag] = true
			canContinue = true
			if endpoint, isEndpoint := outboundToStart.(adapter.Endpoint); isEndpoint {
				err := m.endpoint.StartEndpoint(endpoint)
				if err != nil {
					return err
				}
				continue
			}
			lifecycle, isLifecycle := outboundToStart.(adapter.Lifecycle)
			if !isLifecycle {
				continue
			}
			err := m.scopes.start(outboundName(outboundToStart), lifecycle, adapter.StartStateStart)
			if err != nil {
				return err
			}
		}
		if len(started) == len(outbounds) {
			break
		}
		if canContinue {
			continue
		}
		currentOutbound := common.Find(outbounds, func(it adapter.Outbound) bool {
			return !started[it.Tag()]
		})
		var lintOutbound func(oTree []string, oCurrent adapter.Outbound) error
		lintOutbound = func(oTree []string, oCurrent adapter.Outbound) error {
			problemOutboundTag := common.Find(oCurrent.Dependencies(), func(it string) bool {
				return !started[it]
			})
			if common.Contains(oTree, problemOutboundTag) {
				return E.New("circular outbound dependency: ", strings.Join(oTree, " -> "), " -> ", problemOutboundTag)
			}
			problemOutbound := common.Find(outbounds, func(it adapter.Outbound) bool {
				return it.Tag() == problemOutboundTag
			})
			if problemOutbound == nil {
				return E.New("dependency[", problemOutboundTag, "] not found for outbound[", oCurrent.Tag(), "]")
			}
			return lintOutbound(append(oTree, problemOutboundTag), problemOutbound)
		}
		return lintOutbound([]string{currentOutbound.Tag()}, currentOutbound)
	}
	return nil
}

func (m *OutboundManager) Outbounds() []adapter.Outbound {
	m.access.RLock()
	defer m.access.RUnlock()
	return m.outbounds
}

func (m *OutboundManager) Outbound(tag string) (adapter.Outbound, bool) {
	m.access.RLock()
	outbound, found := m.outboundByTag[tag]
	m.access.RUnlock()
	if found {
		return outbound, true
	}
	return m.endpoint.Get(tag)
}

func (m *OutboundManager) Default() adapter.Outbound {
	m.access.RLock()
	defer m.access.RUnlock()
	return m.defaultOutbound
}

// fallbackOutbound returns the direct outbound that stands in once a running
// manager has lost its last outbound, building and starting it the first time.
// The caller holds the write lock; that is safe because a plain direct
// outbound never asks this manager for anything while it starts.
func (m *OutboundManager) fallbackOutbound() (adapter.Outbound, error) {
	if m.fallback != nil {
		return m.fallback, nil
	}
	if m.newFallback == nil {
		return nil, E.New("no fallback outbound available")
	}
	fallback, err := m.newFallback()
	if err != nil {
		return nil, E.Cause(err, "create direct outbound for fallback")
	}
	lifecycle, isLifecycle := fallback.(adapter.Lifecycle)
	if started, stage := m.scopes.current(); started && isLifecycle {
		err = m.scopes.startHot(outboundName(fallback), lifecycle, stage)
		if err != nil {
			return nil, err
		}
	}
	m.fallback = fallback
	return fallback, nil
}

// Remove refuses an outbound that another one still depends on, since the
// dependent keeps dialing through it.
func (m *OutboundManager) Remove(tag string) error {
	m.access.Lock()
	outbound, found := m.configured(tag)
	if !found {
		m.access.Unlock()
		return os.ErrInvalid
	}
	if err := m.checkDependents(tag); err != nil {
		m.access.Unlock()
		return err
	}
	delete(m.outboundByTag, tag)
	m.outbounds = slices.DeleteFunc(slices.Clone(m.outbounds), func(it adapter.Outbound) bool {
		return it == outbound
	})
	if len(m.outbounds) == 0 {
		// That was the last one. The fallback stands in, as it does after a
		// start without outbounds: the router dereferences Default() without
		// a check, so there has to be one at all times.
		fallback, err := m.fallbackOutbound()
		if err != nil {
			m.access.Unlock()
			return err
		}
		m.outbounds = append(m.outbounds, fallback)
		m.outboundByTag[fallback.Tag()] = fallback
	}
	if m.defaultOutbound == outbound {
		if len(m.outbounds) > 0 {
			m.defaultOutbound = m.outbounds[0]
			m.logger.Info("updated default outbound to ", m.defaultOutbound.Tag())
		} else {
			m.defaultOutbound = nil
		}
	}
	m.access.Unlock()
	lifecycle, isLifecycle := outbound.(adapter.Lifecycle)
	if !isLifecycle {
		return nil
	}
	return m.scopes.close(lifecycle)
}

// checkDependents names the outbounds and endpoints that still dial through
// tag, as an error. The caller holds the lock.
func (m *OutboundManager) checkDependents(tag string) error {
	var dependBy []string
	for _, it := range m.outbounds {
		if common.Contains(it.Dependencies(), tag) {
			dependBy = append(dependBy, it.Tag())
		}
	}
	for _, it := range m.endpoint.Endpoints() {
		if common.Contains(it.Dependencies(), tag) {
			dependBy = append(dependBy, it.Tag())
		}
	}
	if len(dependBy) > 0 {
		return E.New("outbound[", tag, "] is depended by ", strings.Join(dependBy, ", "))
	}
	return nil
}

// lintDependencies applies to an outbound or endpoint added to a running core
// the two refusals of startOutbounds: a dependency that does not exist, and a
// chain of dependencies that comes back to the added one. Nothing else orders
// a late addition, and a node whose detour is itself overflows the stack on
// its first dial and fails the next start of the core. find resolves a tag
// among the outbounds and endpoints in the core, where the added one is not yet.
func lintDependencies(it adapter.Outbound, find func(tag string) (adapter.Outbound, bool)) error {
	visited := make(map[string]bool)
	var lintOutbound func(oTree []string, oCurrent adapter.Outbound) error
	lintOutbound = func(oTree []string, oCurrent adapter.Outbound) error {
		for _, dependency := range oCurrent.Dependencies() {
			if dependency == it.Tag() {
				return E.New("circular outbound dependency: ", strings.Join(oTree, " -> "), " -> ", dependency)
			}
			if visited[dependency] {
				continue
			}
			visited[dependency] = true
			dependencyOutbound, loaded := find(dependency)
			if !loaded {
				if oCurrent == it {
					return E.New("dependency[", dependency, "] not found for outbound[", it.Tag(), "]")
				}
				continue
			}
			err := lintOutbound(append(oTree, dependency), dependencyOutbound)
			if err != nil {
				return err
			}
		}
		return nil
	}
	return lintOutbound([]string{it.Tag()}, it)
}

// checkDependencies runs lintDependencies for an outbound once the manager is
// started. Until then the config hands the outbounds over in any order and
// startOutbounds does the ordering. m.access must be held by the caller.
func (m *OutboundManager) checkDependencies(outbound adapter.Outbound) error {
	if started, _ := m.scopes.current(); !started {
		return nil
	}
	return lintDependencies(outbound, func(tag string) (adapter.Outbound, bool) {
		if found, loaded := m.outboundByTag[tag]; loaded {
			return found, true
		}
		return m.endpoint.Get(tag)
	})
}

// construct turns a panic inside a sing-box outbound constructor into an
// error. Some option values are not validated by sing-box before it uses them
// (a REALITY short id longer than eight bytes is one), and outbound options
// can arrive from a provider's list. A panic during service start is
// recovered by nobody, so one stored outbound of that kind took s-ui down on
// every start. Reported as an error that carries the tag, it merely keeps the
// core stopped, as any other outbound that cannot be built does.
func (m *OutboundManager) construct(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, outboundType string, options any) (outbound adapter.Outbound, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = E.New("create outbound[", tag, "]: ", r)
		}
	}()
	return m.registry.CreateOutbound(ctx, router, logger, tag, outboundType, options)
}

func (m *OutboundManager) Create(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, outboundType string, options any) error {
	if tag == "" {
		return os.ErrInvalid
	}
	outbound, err := m.construct(ctx, router, logger, tag, outboundType, options)
	if err != nil {
		return err
	}
	m.access.RLock()
	_, loaded := m.configured(tag)
	m.access.RUnlock()
	if loaded {
		return E.New("duplicate outbound tag: ", tag)
	}
	// The tag namespace is shared with the endpoints, and Outbound() resolves
	// an outbound before an endpoint: one created here would shadow it.
	if _, loaded = m.endpoint.Get(tag); loaded {
		return E.New("duplicate outbound/endpoint tag: ", tag)
	}
	m.access.RLock()
	err = m.checkDependencies(outbound)
	m.access.RUnlock()
	if err != nil {
		return err
	}
	lifecycle, isLifecycle := outbound.(adapter.Lifecycle)
	// Started outside the lock: starting looks the dependencies up again.
	if started, stage := m.scopes.current(); started && isLifecycle {
		err = m.scopes.startHot(outboundName(outbound), lifecycle, stage)
		if err != nil {
			return err
		}
	}
	m.access.Lock()
	defer m.access.Unlock()
	if _, loaded = m.configured(tag); !loaded {
		_, loaded = m.endpoint.Get(tag)
	}
	if loaded {
		err = E.New("duplicate outbound/endpoint tag: ", tag)
	} else {
		// Checked once more now that nothing can remove a dependency.
		err = m.checkDependencies(outbound)
	}
	if err != nil {
		if isLifecycle {
			err = E.Append(err, m.scopes.close(lifecycle), func(err error) error {
				return E.Cause(err, "close ", outboundName(outbound))
			})
		}
		return err
	}
	if m.fallback != nil && m.outboundByTag[m.fallback.Tag()] == m.fallback {
		// The core was started without outbounds and the fallback is still
		// listed. The first outbound replaces it and becomes the default below,
		// as on a start. A fallback that stayed would keep carrying every
		// connection no rule routes.
		delete(m.outboundByTag, m.fallback.Tag())
		m.outbounds = slices.DeleteFunc(slices.Clone(m.outbounds), func(it adapter.Outbound) bool {
			return it == m.fallback
		})
		if m.defaultOutbound == m.fallback {
			m.defaultOutbound = nil
		}
	}
	m.outbounds = append(slices.Clone(m.outbounds), outbound)
	m.outboundByTag[tag] = outbound
	if tag == m.defaultTag || (m.defaultTag == "" && m.defaultOutbound == nil) {
		m.defaultOutbound = outbound
		if started, _ := m.scopes.current(); started {
			m.logger.Info("updated default outbound to ", outbound.Tag())
		}
	}
	return nil
}

// Replace swaps the outbound oldTag for a new one, which takes over its
// position in the list and, if the old one was the default, the default too.
// An edit must use this and not Remove followed by Create: Remove gives the
// default to whichever outbound is then first, and when Create refuses the new
// outbound nothing brings the old one back.
//
// The new outbound is built while the old one is still untouched. The old one
// is closed before the new one starts, because the two may need the same
// resources, but it stays registered until the new one has started. If that
// fails, the tag still resolves to the old outbound and to no other.
func (m *OutboundManager) Replace(ctx context.Context, router adapter.Router, logger log.ContextLogger, oldTag string, tag string, outboundType string, options any) error {
	if tag == "" {
		return os.ErrInvalid
	}
	m.access.RLock()
	old, found := m.outboundByTag[oldTag]
	m.access.RUnlock()
	if !found {
		return os.ErrInvalid
	}
	outbound, err := m.construct(ctx, router, logger, tag, outboundType, options)
	if err != nil {
		return err
	}
	if common.Contains(outbound.Dependencies(), oldTag) {
		// While it starts, that tag still resolves to the outbound being replaced.
		return E.New("outbound[", tag, "] depends on outbound[", oldTag, "], which it replaces")
	}
	replaceable := func() error {
		if m.outboundByTag[oldTag] != old {
			return E.New("outbound[", oldTag, "] changed while it was being replaced")
		}
		if _, loaded := m.outboundByTag[tag]; loaded && tag != oldTag {
			return E.New("duplicate outbound tag: ", tag)
		}
		return m.checkDependents(oldTag)
	}
	m.access.RLock()
	err = replaceable()
	m.access.RUnlock()
	if err != nil {
		return err
	}
	if oldLifecycle, isLifecycle := old.(adapter.Lifecycle); isLifecycle {
		err = m.scopes.close(oldLifecycle)
		if err != nil {
			return err
		}
	}
	lifecycle, isLifecycle := outbound.(adapter.Lifecycle)
	// Started outside the lock: starting looks the dependencies up again.
	if started, stage := m.scopes.current(); started && isLifecycle {
		err = m.scopes.startHot(outboundName(outbound), lifecycle, stage)
		if err != nil {
			return err
		}
	}
	m.access.Lock()
	defer m.access.Unlock()
	err = replaceable()
	if err != nil {
		if isLifecycle {
			err = E.Append(err, m.scopes.close(lifecycle), func(err error) error {
				return E.Cause(err, "close ", outboundName(outbound))
			})
		}
		return err
	}
	m.outbounds = slices.Clone(m.outbounds)
	m.outbounds[slices.Index(m.outbounds, old)] = outbound
	delete(m.outboundByTag, oldTag)
	m.outboundByTag[tag] = outbound
	if m.defaultOutbound == old || tag == m.defaultTag {
		m.defaultOutbound = outbound
		m.logger.Info("updated default outbound to ", outbound.Tag())
	}
	return nil
}
