package sub

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// connWrites stands in for the connection and keeps each write made to it.
type connWrites struct {
	*httptest.ResponseRecorder
	writes [][]byte
}

func (w *connWrites) Write(b []byte) (int, error) {
	w.writes = append(w.writes, bytes.Clone(b))
	return w.ResponseRecorder.Write(b)
}

func (w *connWrites) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

// The gzip middleware used to compress into the connection, and a write to the
// connection waits for the client. A subscriber who stalled that write kept
// the compressor, close to a megabyte, for as long as the timeouts allow, on
// every connection they opened. So the compressor must be finished before the
// first write, and the response must arrive as one complete gzip stream.
func TestSubResponseIsCompressedBeforeItIsSent(t *testing.T) {
	antiProbingDB(t)
	engine, _ := antiProbingSubEngine(t)

	plain := strings.Repeat("  - DOMAIN-SUFFIX,example.com,DIRECT\n", 1000)
	engine.(*gin.Engine).GET("/big", func(c *gin.Context) { c.String(http.StatusOK, plain) })

	req := httptest.NewRequest(http.MethodGet, "/big", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := &connWrites{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(rec, req)

	if len(rec.writes) != 1 {
		t.Fatalf("the response was written to the connection in %d writes, want 1 after the compressor is done", len(rec.writes))
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.writes[0]))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("the single write is not a complete gzip stream: %v", err)
	}
	if string(got) != plain {
		t.Fatalf("decompressed %d bytes that differ from the %d written", len(got), len(plain))
	}

	// gin's own answer, written after the handlers, must still get through.
	rec = &connWrites{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/no-such-route", nil))
	if rec.Code != http.StatusNotFound || rec.Body.String() != "404 page not found" {
		t.Fatalf("unrouted request: %d %q, want gin's 404", rec.Code, rec.Body.String())
	}
}
