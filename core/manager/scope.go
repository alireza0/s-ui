// Package manager holds copies of sing-box's inbound, outbound, endpoint and
// service managers. Upstream dropped hot add and remove from them in v1.14.3;
// the panel edits a running core, so these keep both on top of the scope
// lifecycle that replaced Close.
package manager

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"
)

// componentScopes gives every component its own scope under the manager's, so
// a single one can be closed on removal without tearing down the rest.
type componentScopes struct {
	logger  log.ContextLogger
	access  sync.Mutex
	ctx     context.Context
	started bool
	stage   adapter.StartStage
	scopes  map[adapter.Lifecycle]*adapter.Scope
	order   []adapter.Lifecycle
	// A component registers the close of what it opened only once its start
	// is done. closeAll therefore turns new starts away and lets the running
	// ones finish; a scope closed earlier would never close that listener.
	closed   bool
	starting sync.WaitGroup
}

func newComponentScopes(logger log.ContextLogger) componentScopes {
	return componentScopes{
		logger: logger,
		scopes: make(map[adapter.Lifecycle]*adapter.Scope),
	}
}

// attach records the stage the manager reached. The first call ties every
// component scope to the manager's scope, which closes them all with it.
func (s *componentScopes) attach(stage adapter.StartStage, scope *adapter.Scope) {
	s.access.Lock()
	defer s.access.Unlock()
	if !s.started {
		s.started = true
		s.ctx = scope.Context()
		scope.Add(s.closeAll)
	}
	s.stage = stage
}

// current reports whether the manager has started and the last stage it ran.
func (s *componentScopes) current() (bool, adapter.StartStage) {
	s.access.Lock()
	defer s.access.Unlock()
	return s.started, s.stage
}

func (s *componentScopes) start(name string, component adapter.Lifecycle, stage adapter.StartStage) error {
	s.access.Lock()
	if s.ctx == nil {
		s.access.Unlock()
		return E.New("start ", name, ": manager not started")
	}
	if s.closed {
		s.access.Unlock()
		return E.New("start ", name, ": manager closed")
	}
	scope, loaded := s.scopes[component]
	if !loaded {
		scope = adapter.NewScope(s.ctx, s.logger)
		s.scopes[component] = scope
		s.order = append(s.order, component)
	}
	s.starting.Add(1)
	s.access.Unlock()
	defer s.starting.Done()
	return scope.Start(name, component, stage)
}

// startHot runs a component created on a running manager through every stage
// the manager has already passed, closing it again if one fails.
func (s *componentScopes) startHot(name string, component adapter.Lifecycle, current adapter.StartStage) error {
	for _, stage := range adapter.ListStartStages {
		if stage > current {
			break
		}
		err := s.start(name, component, stage)
		if err != nil {
			return E.Append(err, s.close(component), func(err error) error {
				return E.Cause(err, "close ", name)
			})
		}
	}
	return nil
}

func (s *componentScopes) close(component adapter.Lifecycle) error {
	s.access.Lock()
	scope, loaded := s.scopes[component]
	if loaded {
		delete(s.scopes, component)
		s.order = slices.DeleteFunc(s.order, func(it adapter.Lifecycle) bool {
			return it == component
		})
	}
	s.access.Unlock()
	if !loaded {
		return nil
	}
	return s.closeScope(scope)
}

func (s *componentScopes) closeAll() error {
	s.access.Lock()
	s.closed = true
	s.access.Unlock()
	// The manager's context has been cancelled before this runs, so a start
	// that waits on it returns early.
	s.starting.Wait()
	s.access.Lock()
	order := s.order
	scopes := s.scopes
	s.order = nil
	s.scopes = make(map[adapter.Lifecycle]*adapter.Scope)
	s.access.Unlock()
	var err error
	for _, component := range slices.Backward(order) {
		err = E.Errors(err, s.closeScope(scopes[component]))
	}
	return err
}

// closeWait bounds the wait for one component's close. It is the duration
// after which sing-box itself warns that a close is taking too long.
var closeWait = C.StopTimeout

// closeScope closes a component's scope, but gives up waiting once closeWait
// has passed. The close is not cancelled then: it carries on in the background
// and completes as soon as it is able to.
//
// How long a close takes can be up to a remote peer. naive and the HTTP-based
// transports shut down through http.Server.Close, which closes the listener
// and then each TLS connection it accepted in turn; a connection whose peer
// no longer reads can block that for as long as the peer stays connected.
// close and closeAll are reached from the expiry job, from inside the database
// transaction of a save and from the stop of the core with lifecycleMu held,
// and none of those may be left waiting on somebody else's connection.
func (s *componentScopes) closeScope(scope *adapter.Scope) error {
	closed := make(chan error, 1)
	go func() { closed <- scope.Close() }()
	timer := time.NewTimer(closeWait)
	defer timer.Stop()
	select {
	case err := <-closed:
		return err
	case <-timer.C:
		go func() {
			if err := <-closed; err != nil {
				s.logger.Error(err)
			}
		}()
		return nil
	}
}
