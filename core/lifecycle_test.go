package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/service"
)

// No inbounds: a real Box builds and starts, binds no ports, cycles cheaply.
const emptyCoreConfig = `{"log":{"level":"error"}}`

// The shape of the running panel: the watchdog and the save handler start and
// stop the core while the dashboard poll reads IsRunning and GetInstance. Core
// used to have no mutex, so this tripped -race on both fields. Without -race it
// only proves the accessors do not panic.
func TestCoreConcurrentLifecycle(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				// Never isRunning true alongside a nil instance.
				if box, err := c.running(); err == nil && box == nil {
					t.Error("running() returned a nil box with no error")
					return
				}
				_ = c.IsRunning()
				_ = c.GetInstance()
			}
		}()
	}

	for i := 0; i < 10; i++ {
		if err := c.Start([]byte(emptyCoreConfig)); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("start %d: %v", i, err)
		}
		if err := c.Stop(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("stop %d: %v", i, err)
		}
	}

	close(stop)
	wg.Wait()
}

// The accessors must agree across a full cycle, and a second Stop must be
// harmless: three separate paths reach it.
func TestCoreStartStopState(t *testing.T) {
	c := NewCore()

	if c.IsRunning() {
		t.Error("a fresh core reports itself running")
	}
	if c.GetInstance() != nil {
		t.Error("a fresh core hands out an instance")
	}
	if _, err := c.running(); err == nil {
		t.Error("running() succeeded on a stopped core")
	}

	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !c.IsRunning() {
		t.Error("core does not report itself running after start")
	}
	box, err := c.running()
	if err != nil {
		t.Fatalf("running() after start: %v", err)
	}
	if box != c.GetInstance() {
		t.Error("running() and GetInstance() disagree")
	}

	if err := c.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if c.IsRunning() {
		t.Error("core still reports itself running after stop")
	}
	if c.GetInstance() != nil {
		t.Error("instance survived stop")
	}
	if err := c.Stop(); err != nil {
		t.Errorf("second stop should be a no-op, got %v", err)
	}
}

// The unmarshal error was logged and ignored, so the box was built from a
// zero-value option set: healthy, no inbounds, and IsRunning true so the
// watchdog never retried.
func TestStartRejectsMalformedConfig(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })

	err := c.Start([]byte(`{"log": this is not json}`))
	if err == nil {
		t.Fatal("Start accepted a malformed config")
	}
	if !strings.Contains(err.Error(), "unmarshal config") {
		t.Errorf("expected an unmarshal error, got %v", err)
	}
	if c.IsRunning() {
		t.Error("core reports itself running after a rejected config")
	}
	if c.GetInstance() != nil {
		t.Error("a rejected config left an instance behind")
	}
}

// A config that parses but cannot start must not publish a half-built box.
func TestFailedStartLeavesNoInstance(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })

	// An unparseable listen address fails while the box is being built.
	err := c.Start([]byte(`{"inbounds":[{"type":"mixed","tag":"in","listen":"not-an-address","listen_port":1080}]}`))
	if err == nil {
		t.Skip("this config built successfully; the failure path needs another trigger")
	}
	if c.IsRunning() {
		t.Error("core reports itself running after a failed start")
	}
	if c.GetInstance() != nil {
		t.Error("a failed start published an instance")
	}
	if _, err := c.running(); err == nil {
		t.Error("running() succeeded after a failed start")
	}
}

// Core's own mutex without starting a Box, so it hammers the lock far harder
// than the tests above can. The invariant is the one the lock-free struct
// broke: no caller may observe isRunning true together with a nil instance.
func TestCoreLockConcurrency(t *testing.T) {
	c := NewCore()

	// Two groups: the readers loop until the channel closes, so they can only
	// be told to stop once the writers have finished. One group deadlocks.
	var readers, writers sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if box, err := c.running(); err == nil && box == nil {
					t.Error("running() returned a nil box with no error")
					return
				}
				if c.IsRunning() && c.GetInstance() == nil {
					t.Error("core reported running with no instance")
					return
				}
			}
		}()
	}

	for i := 0; i < 4; i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for j := 0; j < 500; j++ {
				// Rejected before any box is built, so no sing-box code runs.
				_ = c.Start([]byte(`{"log": not json}`))
				_ = c.Stop()
			}
		}()
	}

	writers.Wait()
	close(stop)
	readers.Wait()
}

// A part that a box registers only because its config enables it has to end
// with that box. All boxes once wrote into the registry of Core.ctx, so a CA
// removed from the certificate section was trusted by each later core for as
// long as the process ran; NTP time and the cache file stayed the same way.
func TestCoreRestartDropsCertificateStore(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })

	const withStore = `{"log":{"level":"error"},"certificate":{"store":"none"}}`
	if err := c.Start([]byte(withStore)); err != nil {
		t.Fatalf("start with a certificate store: %v", err)
	}
	if service.FromContext[adapter.CertificateStore](c.GetInstance().scope.Context()) == nil {
		t.Fatal("the box did not register the certificate store it was configured with")
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start without it: %v", err)
	}
	if service.FromContext[adapter.CertificateStore](c.GetInstance().scope.Context()) != nil {
		t.Error("the certificate store of the previous box is still registered")
	}
	if service.FromContext[adapter.CertificateStore](c.GetCtx()) != nil {
		t.Error("a box registered its certificate store in the core's own context")
	}
}

// dashboardConfig has one mixed inbound and a Clash API with an external UI
// directory that does not exist, which makes sing-box fetch the UI from host.
func dashboardConfig(t *testing.T, inbound int, controller int, host string) []byte {
	t.Helper()
	return []byte(fmt.Sprintf(`{"log":{"level":"error"},
		"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}],
		"experimental":{"clash_api":{"external_controller":"127.0.0.1:%d","external_ui":%q,"external_ui_download_url":%q}}}`,
		inbound, controller, filepath.Join(t.TempDir(), "dashboard"), host))
}

// A box listens on its inbounds well before its start is over, and the final
// stage may block on a remote host: the Clash API fetches its dashboard there
// without a timeout. Core used to publish the box only once that had returned,
// so while the host said nothing the panel took the core for stopped and its
// clients were served all the same: no traffic charged, no quota or expiry
// enforced, no way to remove them.
func TestBoxIsPublishedWhileTheDashboardDownloadWaits(t *testing.T) {
	asked := make(chan struct{}, 1)
	answer := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-answer
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(host.Close)
	answerNow := sync.OnceFunc(func() { close(answer) })

	inbound, controller := freePort(t), freePort(t)
	config := dashboardConfig(t, inbound, controller, host.URL)
	c := NewCore()
	started := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		started <- c.Start(config)
	}()
	t.Cleanup(func() {
		// The host answers before anything else: Stop only finds the box
		// to close once a start that is still waiting has returned.
		answerNow()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
		}
		_ = c.Stop()
	})

	select {
	case <-asked:
	case err := <-started:
		t.Fatalf("the start did not wait for the dashboard: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the dashboard was not asked for")
	}
	if !portBound(inbound) {
		t.Fatal("expected the inbound to be open while the start waits")
	}
	if !c.IsRunning() || c.GetInstance() == nil {
		t.Fatal("the box that serves clients is not published while its start waits for the dashboard")
	}
	// Published has to mean reachable: removing an inbound at this point
	// closes it at once, without waiting for the host to answer.
	if err := c.RemoveInbound("in"); err != nil {
		t.Fatalf("remove the inbound while the start waits: %v", err)
	}
	if portBound(inbound) {
		t.Fatal("the removed inbound is still open while the start waits")
	}

	// sing-box only logs a download that fails, and the start carries on.
	answerNow()
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not return after the dashboard host answered")
	}
	if !c.IsRunning() || !portBound(controller) {
		t.Fatal("the core is not running with its controller after the start")
	}
}

// The final stage runs on a box that is already published, and it can fail. A
// failure there has to take the box back and close it, exactly as a failure in
// an earlier stage leaves nothing behind.
func TestFailedLastStageWithdrawsTheBox(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(host.Close)

	// The controller is given the inbound's port, so it cannot listen.
	inbound := freePort(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start(dashboardConfig(t, inbound, inbound, host.URL)); err == nil {
		t.Fatal("the start succeeded with a controller that cannot listen")
	}
	if c.IsRunning() || c.GetInstance() != nil {
		t.Fatal("a failed start left its box published")
	}
	if portBound(inbound) {
		t.Fatal("a failed start left its inbound open")
	}
}
