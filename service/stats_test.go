package service

import (
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	"gorm.io/gorm"
)

// Retried cycles fold into one row per (resource, tag, direction) instead of
// piling up (#1294).
func TestMergeStatsFoldsRetries(t *testing.T) {
	var rows []model.Stats
	for i := 0; i < 100; i++ {
		rows = append(rows,
			model.Stats{Resource: "user", Tag: "alice", Direction: true, Traffic: 1},
			model.Stats{Resource: "user", Tag: "alice", Direction: false, Traffic: 2},
			model.Stats{Resource: "inbound", Tag: "alice", Direction: true, Traffic: 3},
		)
	}
	merged := mergeStats(rows)
	if len(merged) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(merged))
	}
	for i, want := range []int64{100, 200, 300} {
		if merged[i].Traffic != want {
			t.Fatalf("row %d: expected traffic %d, got %d", i, want, merged[i].Traffic)
		}
	}
}

// A cycle that fails at commit is held together with the row ids its insert
// got back. Retried in a later bucket, those ids used to clash with the rows of
// the earlier bucket, and no cycle after that could save anything.
func TestHeldStatsAreSavedInALaterBucket(t *testing.T) {
	db := clientTestDB(t)
	alice := createClient(t, db, &model.Client{Enable: true, Name: "alice"})

	prev := corePtr
	corePtr = core.NewCore()
	if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = corePtr.Stop()
		corePtr = prev
		statsMu.Lock()
		pendingStats = nil
		statsMu.Unlock()
	})
	tracker := corePtr.GetInstance().SessionTracker()
	download := func(n int) {
		t.Helper()
		local, remote := net.Pipe()
		go io.Copy(io.Discard, remote)
		conn := tracker.RoutedConnection(t.Context(), local, adapter.InboundContext{User: "alice"}, nil, nil)
		defer conn.Close()
		if _, err := conn.Write(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	held := func() int {
		statsMu.Lock()
		defer statsMu.Unlock()
		return len(pendingStats)
	}
	s := &StatsService{}

	// No clock value reaches the end of a bucket this long, so the first two
	// cycles land in the same one no matter when the test runs.
	const oneBucket = math.MaxInt64
	download(100)
	if err := s.SaveStats(true, oneBucket); err != nil {
		t.Fatalf("first cycle: %v", err)
	}

	// The second cycle has its transaction taken away after the insert and
	// before the commit, the way a full disk fails it.
	failCommit := true
	err := db.Callback().Create().After("gorm:create").Register("test:fail_commit", func(tx *gorm.DB) {
		if failCommit {
			failCommit = false
			_ = tx.Statement.ConnPool.(gorm.TxCommitter).Rollback()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	download(200)
	_ = s.SaveStats(true, oneBucket)
	if held() != 1 {
		t.Fatalf("expected the failed cycle to be held, got %d rows", held())
	}

	// The third cycle falls into a different bucket.
	download(300)
	if err := s.SaveStats(true, 1); err != nil {
		t.Fatalf("cycle after the failed one: %v", err)
	}
	if got := reload(t, db, alice.Id); got.Down != 600 {
		t.Fatalf("expected alice to be charged 600 bytes, got %d", got.Down)
	}
	var saved int64
	if err := db.Model(model.Stats{}).Select("sum(traffic)").Scan(&saved).Error; err != nil {
		t.Fatal(err)
	}
	if saved != 600 || held() != 0 {
		t.Fatalf("expected 600 bytes in the statistics and nothing held, got %d and %d rows held", saved, held())
	}
}

// Traffic is counted inside the core instance and the stats job reads only a
// running core, so what a client moved after the job's last run must be charged
// when the core is stopped. Otherwise every restart gives that traffic away.
func TestStopCoreChargesTrafficSinceLastSave(t *testing.T) {
	s := lifecycleService(t)
	db := database.GetDB()
	alice := createClient(t, db, &model.Client{Enable: true, Name: "alice"})

	if err := corePtr.Start([]byte(`{"log":{"level":"error"}}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = corePtr.Stop() })

	client, server := net.Pipe()
	defer client.Close()
	tracked := corePtr.GetInstance().SessionTracker().RoutedConnection(t.Context(), server,
		adapter.InboundContext{Inbound: "in", User: "alice"}, nil, nil)
	go func() {
		_, _ = client.Write(make([]byte, 1000))
	}()
	if _, err := io.ReadFull(tracked, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}

	if err := s.StopCore(); err != nil {
		t.Fatalf("StopCore: %v", err)
	}
	if got := reload(t, db, alice.Id); got.Up != 1000 {
		t.Fatalf("expected the 1000 bytes alice sent before the stop to be charged, got %d", got.Up)
	}
}

// Inbounds are started in sequence and each proxies from the moment it is up.
// When a later one blocks on an ACME certificate and then fails the whole
// start, the instance is dropped without ever having been the running core,
// and the usage of the clients of the earlier inbounds is counted only in it.
// The next stats run must still charge that usage; otherwise clients proxy
// outside their quota for as long as the start keeps failing.
func TestFailedStartChargesTrafficOfStartedInbounds(t *testing.T) {
	lifecycleService(t)
	db := database.GetDB()
	alice := createClient(t, db, &model.Client{Enable: true, Name: "alice"})

	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	port := func(l net.Listener) int { return l.Addr().(*net.TCPAddr).Port }

	// Stands in for the certificate authority: connections are accepted and
	// left unanswered, then all dropped when outage is closed.
	ca := listen()
	defer ca.Close()
	outage := make(chan struct{})
	go func() {
		for {
			conn, err := ca.Accept()
			if err != nil {
				return
			}
			go func() {
				<-outage
				conn.Close()
			}()
		}
	}()

	const size = 100000
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, size))
	}))
	defer site.Close()

	free := listen()
	proxyPort := port(free)
	free.Close()
	free = listen()
	acmePort := port(free)
	free.Close()
	config := fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[
		{"type":"mixed","tag":"proxy","listen":"127.0.0.1","listen_port":%d,
		 "users":[{"username":"alice","password":"alice-key"}]},
		{"type":"mixed","tag":"with-acme","listen":"127.0.0.1","listen_port":%d,
		 "tls":{"enabled":true,"server_name":"vpn.example","acme":{"domain":["vpn.example"],
		 "email":"operator@vpn.example","data_directory":%q,"provider":"https://127.0.0.1:%d/dir"}}}]}`,
		proxyPort, acmePort, t.TempDir(), port(ca))

	started := make(chan error, 1)
	go func() { started <- corePtr.Start([]byte(config)) }()
	t.Cleanup(func() { _ = corePtr.Stop() })

	// The second inbound is stuck on its certificate; alice fetches the file
	// through the first one in the meantime.
	proxy, _ := url.Parse(fmt.Sprintf("http://alice:alice-key@127.0.0.1:%d", proxyPort))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}}
	var downloaded int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		response, err := client.Get(site.URL)
		if err == nil {
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			downloaded = len(body)
			break
		}
		select {
		case err := <-started:
			t.Fatalf("the start ended before the first inbound served anybody: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the first inbound does not serve while the second one starts: %v", err)
		}
	}
	if downloaded != size {
		t.Fatalf("expected to download %d bytes through the starting core, got %d", size, downloaded)
	}

	close(outage)
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("expected the start to fail without a certificate")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the start did not end")
	}
	if corePtr.IsRunning() {
		t.Fatal("the core runs after a failed start")
	}
	if err := (&StatsService{}).SaveStats(false, 0); err != nil {
		t.Fatalf("SaveStats: %v", err)
	}
	if got := reload(t, db, alice.Id); got.Down < size {
		t.Fatalf("expected the %d bytes alice downloaded before the start failed to be charged, got %d", size, got.Down)
	}
}
