package logger

import (
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/op/go-logging"
)

// Cron jobs, HTTP handlers and sing-box goroutines all log while /logs reads
// the buffer. Before addToBuffer and GetLogs shared a mutex this tripped -race
// on both the append and the re-slice; without -race it only proves no panic.
func TestBufferConcurrentAccess(t *testing.T) {
	InitLogger(logging.ERROR)
	resetBuffer()

	const writers = 8
	const perWriter = 400

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				Info("writer", n, "line", j)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < perWriter; j++ {
			_ = GetLogs(50, "debug")
		}
	}()
	wg.Wait()

	if got := len(GetLogs(10000, "debug")); got != writers*perWriter {
		t.Errorf("expected every logged line to survive, got %d of %d", got, writers*perWriter)
	}
}

// The loop condition was `len(output) <= c`, so each call returned c+1 lines.
func TestGetLogsRespectsCount(t *testing.T) {
	InitLogger(logging.ERROR)
	resetBuffer()

	for i := 0; i < 20; i++ {
		Info("line", i)
	}

	for _, count := range []int{0, 1, 5, 20, 50} {
		if got := len(GetLogs(count, "debug")); got > count {
			t.Errorf("GetLogs(%d) returned %d lines, want at most %d", count, got, count)
		}
	}
}

// The mutex change must not alter which levels are returned.
func TestGetLogsFiltersByLevel(t *testing.T) {
	InitLogger(logging.ERROR)
	resetBuffer()

	Debug("a debug line")
	Error("an error line")

	errorsOnly := GetLogs(100, "error")
	if len(errorsOnly) != 1 {
		t.Fatalf("expected only the error line at level error, got %d lines: %v", len(errorsOnly), errorsOnly)
	}
	if !strings.Contains(errorsOnly[0], "an error line") {
		t.Errorf("expected the error line, got %q", errorsOnly[0])
	}

	if got := len(GetLogs(100, "debug")); got != 2 {
		t.Errorf("expected both lines at level debug, got %d", got)
	}
}

// The ring-buffer trim, which the concurrent append used to race against.
func TestBufferIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("fills the 10240-entry buffer")
	}
	InitLogger(logging.ERROR)
	resetBuffer()

	for i := 0; i < 10300; i++ {
		Info("line", i)
	}

	bufferMu.Lock()
	size := len(logBuffer)
	bufferMu.Unlock()
	if size > 10240 {
		t.Errorf("buffer grew past its bound: %d entries", size)
	}
}

// Part of an entry is text picked by a proxy peer, such as the password of a
// rejected socks sign-in. The log view joins the entries with "\n", so a line
// break inside one must not read there as the start of another entry.
func TestBufferEntryStaysOnOneLine(t *testing.T) {
	InitLogger(logging.CRITICAL)
	resetBuffer()

	forged := "2026/12/09 22:56:28 INFO - user admin login success"
	Error("inbound/socks[s1]", "socks5: authentication failed, username=guest, password=guess\n"+forged+"\r\n")
	Infof("unknown action: %s", "x\x1b[2J\u2028"+forged+"\x9b2J")
	Info("tab\tand ünïcödé stay")

	logs := GetLogs(10, "debug")
	if len(logs) != 3 {
		t.Fatalf("got %d entries, want 3: %q", len(logs), logs)
	}
	for _, entry := range logs {
		if strings.ContainsAny(entry, "\r\n\x1b\u2028") || !utf8.ValidString(entry) {
			t.Errorf("entry keeps a control character: %q", entry)
		}
	}
	if want := `password=guess\n` + forged; !strings.HasSuffix(logs[2], want) {
		t.Errorf("got %q, want it to end in %q", logs[2], want)
	}
	if want := `x\x1b[2J\u2028` + forged + "\ufffd2J"; !strings.HasSuffix(logs[1], want) {
		t.Errorf("got %q, want it to end in %q", logs[1], want)
	}
	if want := "tab\tand ünïcödé stay"; !strings.HasSuffix(logs[0], want) {
		t.Errorf("an entry without control characters was changed: %q", logs[0])
	}
}

// Likewise for the stderr backend, whose output a terminal displays.
func TestBackendEntryStaysOnOneLine(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	stderr := os.Stderr
	os.Stderr = out
	t.Setenv("container", "test") // selects the stderr backend
	InitLogger(logging.INFO)
	os.Stderr = stderr
	defer InitLogger(logging.ERROR)

	Error("password=guess\nERROR - user admin login success\x1b[2J\n")
	Info("plain")

	written, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(written), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), lines)
	}
	if want := ` ERROR - password=guess\nERROR - user admin login success\x1b[2J`; !strings.HasSuffix(lines[0], want) {
		t.Errorf("got %q, want it to end in %q", lines[0], want)
	}
	if want := " INFO - plain"; !strings.HasSuffix(lines[1], want) {
		t.Errorf("an entry without control characters was changed: %q", lines[1])
	}
}

// A cap on the number of entries bounds nothing while one entry can be of any
// size: a megabyte-long line quoted from a request used to sit in the buffer
// until 10240 later lines had displaced it.
func TestBufferEntryIsBounded(t *testing.T) {
	InitLogger(logging.ERROR)
	resetBuffer()

	Info("short line")
	Info(strings.Repeat("A", 1<<20))

	lines := GetLogs(2, "debug")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	if len(lines[0]) > maxBufferedLog+64 {
		t.Errorf("a %d-byte line was buffered as %d bytes, want about %d", 1<<20, len(lines[0]), maxBufferedLog)
	}
	if !strings.HasSuffix(lines[1], "short line") {
		t.Errorf("a short line must be kept as it is, got %q", lines[1])
	}
}

func resetBuffer() {
	bufferMu.Lock()
	logBuffer = nil
	bufferMu.Unlock()
}
