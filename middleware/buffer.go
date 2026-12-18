package middleware

import (
	"bytes"

	"github.com/gin-gonic/gin"
)

// bufferedWriter holds back the body of a response while its handlers run.
// The first write still fixes status and headers, as on the writer below it.
type bufferedWriter struct {
	gin.ResponseWriter
	body bytes.Buffer
}

func (w *bufferedWriter) Write(b []byte) (int, error) {
	w.WriteHeaderNow()
	return w.body.Write(b)
}

func (w *bufferedWriter) WriteString(s string) (int, error) {
	w.WriteHeaderNow()
	return w.body.WriteString(s)
}

func (w *bufferedWriter) Size() int {
	if n := w.body.Len(); n > 0 {
		return n
	}
	return w.ResponseWriter.Size()
}

func (w *bufferedWriter) Flush() {}

// BufferResponse has to run before the gzip middleware, so that the compressor
// has returned to its pool by the time the first byte is sent. Left alone, the
// gzip middleware compresses directly into the connection and holds on to its
// compressor, close to a megabyte, until its last write has returned. A write
// to the connection waits for the client: until the request body it announced
// has arrived, or until it reads the response. With requests of about a
// hundred bytes a subscriber could pin as many compressors as connections.
// What a stalled connection holds now is its own response, a few kilobytes.
func BufferResponse(c *gin.Context) {
	w := &bufferedWriter{ResponseWriter: c.Writer}
	c.Writer = w
	c.Next()
	// Put back first: gin sends its own 404 once the handlers have returned.
	c.Writer = w.ResponseWriter
	if w.body.Len() > 0 {
		_, _ = c.Writer.Write(w.body.Bytes())
	}
}
