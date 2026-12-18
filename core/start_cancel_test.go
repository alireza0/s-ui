package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// silentServer takes a request and never replies to it. The first request to
// come in closes requested.
func silentServer(t *testing.T) (url string, requested chan struct{}) {
	t.Helper()
	requested = make(chan struct{})
	release := make(chan struct{})
	var first sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(requested) })
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server.URL, requested
}

func remoteRuleSetConfig(url string, port int) []byte {
	return []byte(fmt.Sprintf(`{"log":{"level":"error"},
		"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}],
		"route":{"rule_set":[{"type":"remote","tag":"ads","format":"source","url":%q}],
			"rules":[{"rule_set":["ads"],"action":"reject"}]}}`, port, url))
}

// startResult calls Start and gives back what it returned. A Start that is
// still running after the given time fails the test: that long, its callers
// would be sitting on the lifecycle lock.
func startResult(t *testing.T, c *Core, config []byte, within time.Duration, meanwhile func()) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- c.Start(config) }()
	if meanwhile != nil {
		meanwhile()
	}
	select {
	case err := <-result:
		return err
	case <-time.After(within):
		t.Fatalf("Start has not returned after %v", within)
		return nil
	}
}

// Starting the core downloads its remote rule-sets. A rule-set server that
// accepted the request and then sent nothing held Start for good, and with it
// the lifecycle lock of whoever called it: a stop, a restart, maintenance and
// a save all waited, and the panel could not exit. They cancel the start.
func TestCancelStart(t *testing.T) {
	url, requested := silentServer(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })

	// Nothing is starting yet
	c.CancelStart()

	err := startResult(t, c, remoteRuleSetConfig(url, freePort(t)), 5*time.Second, func() {
		<-requested
		c.CancelStart()
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("start: %v, want it cancelled", err)
	}
	if c.IsRunning() || c.GetInstance() != nil {
		t.Error("a cancelled start is published")
	}

	// A core that has finished starting is out of CancelStart's reach
	if err = c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	c.CancelStart()
	if !c.IsRunning() {
		t.Error("CancelStart stopped a running core")
	}
	if err = c.GetInstance().scope.Context().Err(); err != nil {
		t.Errorf("CancelStart cancelled the context of a running core: %v", err)
	}
}
