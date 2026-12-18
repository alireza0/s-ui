package network

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// firstReadTimeout bounds the peek that decides between a plaintext HTTP
// request and a TLS handshake. Without it a peer that connects and sends
// nothing pins a goroutine and a file descriptor for the life of the process.
const firstReadTimeout = 20 * time.Second

type AutoHttpsConn struct {
	net.Conn

	firstBuf []byte
	firstErr error
	bufStart int

	readRequestOnce sync.Once
}

func NewAutoHttpsConn(conn net.Conn) net.Conn {
	return &AutoHttpsConn{
		Conn: conn,
	}
}

func (c *AutoHttpsConn) readRequest() bool {
	buf := make([]byte, 2048)
	_ = c.Conn.SetReadDeadline(time.Now().Add(firstReadTimeout))
	n, err := c.Conn.Read(buf)
	// The deadline is left in place on purpose. This read is already part of
	// the TLS handshake, and http.Server removes it once the handshake is done.
	// Removing it here let a peer send a single byte and then stall forever.

	if n > 0 {
		c.firstBuf = buf[:n]
	}
	if err != nil {
		// Held rather than dropped. Reporting it as a short read let the
		// caller retry against a connection that was already gone.
		c.firstErr = err
		return false
	}

	reader := bytes.NewReader(c.firstBuf)
	bufReader := bufio.NewReader(reader)
	request, err := http.ReadRequest(bufReader)
	if err != nil {
		return false
	}
	// The version fields have to be filled in. A zero-valued http.Response
	// serialises as "HTTP/0.0 307 Temporary Redirect", which curl rejects with
	// "unsupported HTTP version" and browsers treat as a broken connection --
	// so the redirect from http:// to https:// on the TLS port never actually
	// worked. Close tells the client not to wait for another response on a
	// connection that is about to go away.
	resp := http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Close:      true,
	}
	location := fmt.Sprintf("https://%v%v", request.Host, request.RequestURI)
	resp.Header.Set("Location", location)
	_ = resp.Write(c.Conn)
	c.Close()
	c.firstBuf = nil
	return true
}

func (c *AutoHttpsConn) Read(buf []byte) (int, error) {
	c.readRequestOnce.Do(func() {
		c.readRequest()
	})

	if c.firstBuf != nil {
		n := copy(buf, c.firstBuf[c.bufStart:])
		c.bufStart += n
		if c.bufStart >= len(c.firstBuf) {
			c.firstBuf = nil
		}
		return n, nil
	}

	if c.firstErr != nil {
		err := c.firstErr
		c.firstErr = nil
		return 0, err
	}

	return c.Conn.Read(buf)
}
