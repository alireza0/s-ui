package core

import (
	"maps"
	"net/netip"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/logger"
	"github.com/sagernet/sing/service"
)

// routingRegistry is the service registry of one routing generation: the parts
// of that generation, and behind them the registry of the box. The box is
// looked at on every call and not copied, because NewBox builds the first
// generation before it registers the cache file, the clash mode manager and the
// time service.
type routingRegistry struct {
	box      service.Registry
	ruleSets *ruleSetMemory

	access sync.RWMutex
	parts  map[any]any
}

func newRoutingRegistry(box service.Registry, ruleSets *ruleSetMemory) *routingRegistry {
	return &routingRegistry{box: box, ruleSets: ruleSets, parts: make(map[any]any)}
}

func (r *routingRegistry) Register(serviceType any, service any) any {
	r.access.Lock()
	defer r.access.Unlock()
	old := r.parts[serviceType]
	r.parts[serviceType] = service
	return old
}

func (r *routingRegistry) Get(serviceType any) any {
	r.access.RLock()
	part, own := r.parts[serviceType]
	r.access.RUnlock()
	if own {
		return part
	}
	if found := r.box.Get(serviceType); found != nil {
		return found
	}
	if serviceType == any(common.DefaultValue[*adapter.CacheFile]()) {
		return r.ruleSets
	}
	return nil
}

func (r *routingRegistry) Clone() service.Registry {
	r.access.RLock()
	defer r.access.RUnlock()
	return &routingRegistry{box: r.box, ruleSets: r.ruleSets, parts: maps.Clone(r.parts)}
}

// ruleSetMemory stands in for the cache file while the config enables none, and
// keeps the remote rule-sets a generation has downloaded for the next ones.
// Without it every reload, a mere reorder of the rules included, downloads all
// of them again, and is refused while one of their hosts does not answer.
//
// It answers for nothing else a cache file can store: a generation asks first
// whether that is wanted, and is told no.
type ruleSetMemory struct {
	access sync.Mutex
	sets   map[string]*adapter.SavedBinary
}

var _ adapter.CacheFile = (*ruleSetMemory)(nil)

func newRuleSetMemory() *ruleSetMemory {
	return &ruleSetMemory{sets: make(map[string]*adapter.SavedBinary)}
}

func (m *ruleSetMemory) LoadRuleSet(tag string) *adapter.SavedBinary {
	m.access.Lock()
	defer m.access.Unlock()
	saved, found := m.sets[tag]
	if !found {
		return nil
	}
	// The rule-set changes what it is given before it saves it back.
	copied := *saved
	return &copied
}

func (m *ruleSetMemory) SaveRuleSet(tag string, set *adapter.SavedBinary) error {
	copied := *set
	m.access.Lock()
	defer m.access.Unlock()
	m.sets[tag] = &copied
	return nil
}

// fork gives the memory of the next generation: what this one remembers, to go
// on from. The two are apart from then on, so a generation that is discarded
// has changed nothing.
func (m *ruleSetMemory) fork(tags map[string]bool) *ruleSetMemory {
	next := newRuleSetMemory()
	if m == nil {
		return next
	}
	m.access.Lock()
	defer m.access.Unlock()
	for tag, saved := range m.sets {
		if tags[tag] {
			next.sets[tag] = saved
		}
	}
	return next
}

func (m *ruleSetMemory) Name() string                                     { return "rule-set memory" }
func (m *ruleSetMemory) Start(adapter.StartStage, *adapter.Scope) error   { return nil }
func (m *ruleSetMemory) CacheID() string                                  { return "" }
func (m *ruleSetMemory) StoreFakeIP() bool                                { return false }
func (m *ruleSetMemory) FakeIPMetadata() *adapter.FakeIPMetadata          { return nil }
func (m *ruleSetMemory) FakeIPSaveMetadata(*adapter.FakeIPMetadata) error { return nil }
func (m *ruleSetMemory) FakeIPSaveMetadataAsync(*adapter.FakeIPMetadata)  {}
func (m *ruleSetMemory) FakeIPStore(netip.Addr, string) error             { return nil }
func (m *ruleSetMemory) FakeIPStoreAsync(netip.Addr, string, logger.Logger) {
}
func (m *ruleSetMemory) FakeIPReserve(*adapter.FakeIPMetadata, netip.Addr, netip.Addr) error {
	return nil
}
func (m *ruleSetMemory) FakeIPLoad(netip.Addr) (string, bool) { return "", false }
func (m *ruleSetMemory) FakeIPLoadDomain(string, bool) (netip.Addr, bool) {
	return netip.Addr{}, false
}
func (m *ruleSetMemory) FakeIPReset() error                    { return nil }
func (m *ruleSetMemory) StoreRDRC() bool                       { return false }
func (m *ruleSetMemory) LoadRDRC(string, string, uint16) bool  { return false }
func (m *ruleSetMemory) SaveRDRC(string, string, uint16) error { return nil }
func (m *ruleSetMemory) SaveRDRCAsync(string, string, uint16, logger.Logger) {
}
func (m *ruleSetMemory) StoreDNS() bool { return false }
func (m *ruleSetMemory) LoadDNSCache(string, string, uint16) ([]byte, time.Time, bool) {
	return nil, time.Time{}, false
}
func (m *ruleSetMemory) SaveDNSCache(string, string, uint16, []byte, time.Time) error { return nil }
func (m *ruleSetMemory) SaveDNSCacheAsync(string, string, uint16, []byte, time.Time, logger.Logger) {
}
func (m *ruleSetMemory) ClearDNSCache() error                { return nil }
func (m *ruleSetMemory) SetDisableExpire(bool)               {}
func (m *ruleSetMemory) SetOptimisticTimeout(time.Duration)  {}
func (m *ruleSetMemory) LoadMode() string                    { return "" }
func (m *ruleSetMemory) StoreMode(string) error              { return nil }
func (m *ruleSetMemory) LoadSelected(string) string          { return "" }
func (m *ruleSetMemory) StoreSelected(string, string) error  { return nil }
func (m *ruleSetMemory) LoadGroupExpand(string) (bool, bool) { return false, false }
func (m *ruleSetMemory) StoreGroupExpand(string, bool) error { return nil }
