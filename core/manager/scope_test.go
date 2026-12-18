package manager

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
)

// blockedComponent stands in for an HTTP server with a TLS connection whose
// peer has stopped reading: its close does not return until the peer lets go.
type blockedComponent struct {
	release chan struct{}
	closed  chan struct{}
}

func newBlockedComponent() *blockedComponent {
	return &blockedComponent{release: make(chan struct{}), closed: make(chan struct{})}
}

func (c *blockedComponent) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage == adapter.StartStateStart {
		scope.Add(func() error {
			<-c.release
			close(c.closed)
			return nil
		})
	}
	return nil
}

type failingComponent struct{ err error }

func (c failingComponent) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	scope.Add(func() error { return c.err })
	return nil
}

func startedScopes(t *testing.T) (*componentScopes, *adapter.Scope) {
	t.Helper()
	logger := log.NewNOPFactory().Logger()
	managerScope := adapter.NewScope(context.Background(), logger)
	scopes := newComponentScopes(logger)
	scopes.attach(adapter.StartStateStart, managerScope)
	return &scopes, managerScope
}

// Removing a component and stopping the manager used to wait for the
// component's close with no upper bound. The expiry job, the transaction of a
// save and the stop of the core all passed through that wait, so a single peer
// refusing to let its connection close could hold them up indefinitely.
func TestCloseDoesNotWaitForBlockedComponent(t *testing.T) {
	defer func(wait time.Duration) { closeWait = wait }(closeWait)
	closeWait = 50 * time.Millisecond

	scopes, managerScope := startedScopes(t)
	removed, kept := newBlockedComponent(), newBlockedComponent()
	for name, component := range map[string]*blockedComponent{"removed": removed, "kept": kept} {
		if err := scopes.start(name, component, adapter.StartStateStart); err != nil {
			t.Fatal(err)
		}
	}

	returns := func(name string, closeFunc func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- closeFunc() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is still waiting for a component that does not close", name)
		}
	}
	returns("remove", func() error { return scopes.close(removed) })
	returns("stop", managerScope.Close)

	// The closes were handed to the background, not given up: once the peer
	// lets go, both run to their end.
	for name, component := range map[string]*blockedComponent{"removed": removed, "kept": kept} {
		close(component.release)
		select {
		case <-component.closed:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the close was abandoned", name)
		}
	}
}

// The error of a close that finishes within the wait still reaches the caller.
func TestCloseReturnsErrorOfComponent(t *testing.T) {
	scopes, _ := startedScopes(t)
	component := failingComponent{err: errors.New("close failed")}
	if err := scopes.start("failing", component, adapter.StartStateStart); err != nil {
		t.Fatal(err)
	}
	if err := scopes.close(component); !errors.Is(err, component.err) {
		t.Fatalf("close error lost: %v", err)
	}
}

type testComponent struct {
	start func()
	close func() error
}

func (c *testComponent) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if c.start != nil {
		c.start()
	}
	scope.Add(c.close)
	return nil
}

// A component registers its close only at the end of its start. If the manager
// was closed while a hot-added component was still starting, that close landed
// in a scope closed already and never ran: the listener outlived the stopped
// core and kept its port from every later one.
func TestCloseAllWaitsForStartingComponent(t *testing.T) {
	logger := log.NewNOPFactory().Logger()
	root := adapter.NewScope(context.Background(), logger)
	scopes := newComponentScopes(logger)
	scopes.attach(adapter.StartStateStart, root)

	starting, opened := make(chan struct{}), make(chan struct{})
	var closed atomic.Bool
	component := &testComponent{
		start: func() {
			close(starting)
			<-opened
		},
		close: func() error {
			closed.Store(true)
			return nil
		},
	}
	started := make(chan error, 1)
	go func() { started <- scopes.start("component", component, adapter.StartStateStart) }()
	<-starting
	stopped := make(chan error, 1)
	go func() { stopped <- root.Close() }()
	select {
	case <-stopped:
		t.Error("closing the manager returned while a component was still starting")
		stopped = nil
	case <-time.After(100 * time.Millisecond):
	}
	close(opened)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if stopped != nil {
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
	}
	if !closed.Load() {
		t.Fatal("a component still starting when the manager was closed was left open")
	}
	if err := scopes.start("component", &testComponent{close: component.close}, adapter.StartStateStart); err == nil {
		t.Fatal("a closed manager started a component")
	}
}
