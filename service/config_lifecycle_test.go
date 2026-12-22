package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
)

// A database and a real but unstarted Core, so the lifecycle functions can be
// exercised for locking and guard behaviour without starting sing-box.
func lifecycleService(t *testing.T) *ConfigService {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	prev := corePtr
	corePtr = core.NewCore()
	s := &ConfigService{}
	t.Cleanup(func() {
		// A save may have left a restart behind. It reads the database the next
		// test replaces, and could bring the core up after this one stopped it.
		mustFinish(t, "what a save left behind", detached.Wait)
		if corePtr.IsRunning() {
			_ = s.StopCore()
		}
		corePtr = prev
	})
	return s
}

// Fails rather than hanging the suite, which is what a locking mistake does.
func mustFinish(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return: the lifecycle lock is deadlocked", what)
	}
}

// All three entry points that reach a stop take the lifecycle lock; one calling
// the public StopCore instead of the locked variant would deadlock on itself.
func TestLifecycleEntryPointsDoNotSelfDeadlock(t *testing.T) {
	s := lifecycleService(t)

	mustFinish(t, "StopCore", func() {
		if err := s.StopCore(); err != nil {
			t.Errorf("StopCore on a core that never started: %v", err)
		}
	})

	// Both still take and release the lock, which is what is under test.
	if err := s.SettingService.SetMaintenance(true); err != nil {
		t.Fatal(err)
	}
	mustFinish(t, "RestartCore", func() {
		if err := s.RestartCore(); err == nil {
			t.Error("RestartCore succeeded while stopped for maintenance")
		}
	})
	mustFinish(t, "SetMaintenance", func() {
		if err := s.SetMaintenance(true); err != nil {
			t.Errorf("SetMaintenance(true) while already stopped: %v", err)
		}
	})
	mustFinish(t, "StopCore again", func() {
		if err := s.StopCore(); err != nil {
			t.Errorf("second StopCore: %v", err)
		}
	})
}

// SetMaintenance used to run while a start was in flight, read IsRunning() as
// false, stop nothing and report success -- panel in maintenance, core serving
// clients. Holding the lock here stands in for that in-flight start.
func TestSetMaintenanceWaitsForAnInFlightStart(t *testing.T) {
	s := lifecycleService(t)

	lifecycleMu.Lock()

	returned := make(chan error, 1)
	go func() { returned <- s.SetMaintenance(true) }()

	select {
	case <-returned:
		lifecycleMu.Unlock()
		t.Fatal("SetMaintenance returned while a start sequence held the lock")
	case <-time.After(100 * time.Millisecond):
		// Still blocked, which is the point.
	}

	lifecycleMu.Unlock()

	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("SetMaintenance after the lock was released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SetMaintenance never returned after the lock was released")
	}

	maintenance, err := s.SettingService.GetMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	if !maintenance {
		t.Error("maintenance was not persisted")
	}
}

// The five-second watchdog calls StartCore; it must not queue behind a sequence
// already running, or ticks stack up against a core that is already up.
func TestStartCoreSkipsWhenBusy(t *testing.T) {
	s := lifecycleService(t)

	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	done := make(chan error, 1)
	go func() { done <- s.StartCore() }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("StartCore should skip quietly while busy, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartCore blocked instead of skipping while another sequence held the lock")
	}
}

// While the core starts there is no instance for a user update to go to, just
// as when it is down, yet the start has loaded its users already. The update
// must leave a note, which the start replays once its instance is published.
func TestUserUpdateWithoutACoreIsNoted(t *testing.T) {
	s := lifecycleService(t)
	takeMissedUsers()

	if err := s.InboundService.UpdateInboundsUsers(database.GetDB(), []uint{7, 3}); err != nil {
		t.Fatalf("UpdateInboundsUsers: %v", err)
	}
	ids := takeMissedUsers()
	slices.Sort(ids)
	if !slices.Equal(ids, []uint{3, 7}) {
		t.Errorf("noted inbounds = %v, want [3 7]", ids)
	}
	if ids := takeMissedUsers(); len(ids) != 0 {
		t.Errorf("notes were not forgotten when taken: %v", ids)
	}
}

// The cooldown stops the watchdog hammering a config that will not load. Only
// the watchdog side is covered: the bypassCooldown paths go on to start a real
// instance, which binds ports and trips sing-box's own route.NetworkManager
// race, so they belong in an integration test.
func TestCooldownHoldsOffTheWatchdog(t *testing.T) {
	s := lifecycleService(t)

	setFailTime(t, time.Now())

	if !coolingDown() {
		t.Fatal("a start that just failed did not arm the cooldown")
	}

	mustFinish(t, "StartCore during cooldown", func() {
		if err := s.StartCore(); err != nil {
			t.Errorf("StartCore during cooldown: %v", err)
		}
	})
	if corePtr.IsRunning() {
		t.Error("StartCore started the core despite the cooldown")
	}
}

// The cooldown was never cleared on success, so one early failure kept it armed
// for the rest of the process lifetime.
func TestCooldownClearsOnSuccess(t *testing.T) {
	setFailTime(t, time.Now())
	if !coolingDown() {
		t.Fatal("cooldown not armed")
	}

	// What startCoreLocked does after corePtr.Start returns without error.
	failMu.Lock()
	lastStartFailTime = time.Time{}
	failMu.Unlock()

	if coolingDown() {
		t.Error("cooldown still armed after a successful start cleared it")
	}
}

func TestCooldownExpires(t *testing.T) {
	setFailTime(t, time.Now().Add(-2*startCooldown))
	if coolingDown() {
		t.Errorf("a failure %v ago should be outside the %v cooldown", 2*startCooldown, startCooldown)
	}
}

func setFailTime(t *testing.T, at time.Time) {
	t.Helper()
	failMu.Lock()
	lastStartFailTime = at
	failMu.Unlock()
	t.Cleanup(func() {
		failMu.Lock()
		lastStartFailTime = time.Time{}
		failMu.Unlock()
	})
}

// hangingStart puts the core where a config save with a remote rule-set leaves
// it when that rule-set's server takes the download request and then sends
// nothing: a start under way, with the lifecycle lock held for it. The channel
// delivers what the start returned, once it has.
func hangingStart(t *testing.T) <-chan error {
	t.Helper()
	requested := make(chan struct{})
	release := make(chan struct{})
	var first sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(requested) })
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
		// After a failed test the start, and anything queued behind it, may
		// still own the lock. Let them through before the core is swapped
		// back.
		lifecycleMu.Lock()
		lifecycleMu.Unlock()
	})
	config := fmt.Sprintf(`{"log":{"level":"error"},
		"route":{"rule_set":[{"type":"remote","tag":"ads","format":"source","url":%q}]}}`, server.URL)

	result := make(chan error, 1)
	lifecycleMu.Lock()
	go func() {
		defer lifecycleMu.Unlock()
		result <- corePtr.Start([]byte(config))
	}()
	select {
	case <-requested:
	case <-time.After(10 * time.Second):
		t.Fatal("the core start did not ask for the rule-set")
	}
	return result
}

// StopCore runs when the panel shuts down or restarts, after its servers have
// been closed. It used to queue for the lock behind a start stuck on a silent
// rule-set server, and stayed there as long as that server kept quiet.
func TestStopCoreEndsAnInFlightStart(t *testing.T) {
	s := lifecycleService(t)
	started := hangingStart(t)

	mustFinish(t, "StopCore", func() {
		if err := s.StopCore(); err != nil {
			t.Errorf("StopCore: %v", err)
		}
	})
	select {
	case err := <-started:
		if err == nil {
			t.Error("the start that StopCore cancelled reports success")
		}
	default:
		t.Error("StopCore returned while the start was in flight")
	}
	if corePtr.IsRunning() {
		t.Error("the core is running after StopCore")
	}
}

// A start in flight was given an older config than the one a save has just
// stored, and the server it is stuck on may be the one the save removed. The
// restart cancels it and starts the core with the stored config.
func TestConfigSaveEndsAnInFlightStart(t *testing.T) {
	s := lifecycleService(t)
	started := hangingStart(t)

	mustFinish(t, "restartWithStored", func() {
		if err := s.restartWithStored(); err != nil {
			t.Errorf("restartWithStored while busy: %v", err)
		}
	})
	select {
	case err := <-started:
		if err == nil {
			t.Error("the start that the save cancelled reports success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the save left the start in flight waiting")
	}
	t.Cleanup(func() { _ = s.StopCore() })
	if !corePtr.IsRunning() {
		t.Error("the core was not started with the stored config")
	}
}

// Maintenance is switched on to take the core out of service, so it does not
// wait for a start that may never end either.
func TestMaintenanceEndsAnInFlightStart(t *testing.T) {
	s := lifecycleService(t)
	started := hangingStart(t)

	mustFinish(t, "SetMaintenance", func() {
		if err := s.SetMaintenance(true); err != nil {
			t.Errorf("SetMaintenance: %v", err)
		}
	})
	select {
	case err := <-started:
		if err == nil {
			t.Error("the start that maintenance cancelled reports success")
		}
	default:
		t.Error("SetMaintenance returned while the start was in flight")
	}
	if corePtr.IsRunning() {
		t.Error("the core is running in maintenance")
	}
}
