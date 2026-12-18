package api

import (
	"net"
	"net/http"
	"sync/atomic"

	"github.com/alireza0/s-ui/core"

	"github.com/gin-gonic/gin"
)

// trustedProxyNets are the peers whose X-Forwarded-* headers the panel
// believes. Nothing is trusted until SetTrustedProxies runs.
var trustedProxyNets atomic.Pointer[[]*net.IPNet]

// SetTrustedProxies makes these peers, and only these, the ones whose
// forwarded headers count: X-Forwarded-For and X-Real-IP through gin's
// ClientIP, which the login log and the login limiter key on, and
// X-Forwarded-Proto in requestIsHTTPS. An empty list trusts none.
func SetTrustedProxies(engine *gin.Engine, nets []*net.IPNet) error {
	cidrs := make([]string, len(nets))
	for i, n := range nets {
		cidrs[i] = n.String()
	}
	if err := engine.SetTrustedProxies(cidrs); err != nil {
		return err
	}
	trustedProxyNets.Store(&nets)
	return nil
}

// isTrustedProxy reports whether the request came from one of those peers, and
// not from the core, which can have the address of one.
func isTrustedProxy(c *gin.Context) bool {
	ip := net.ParseIP(c.RemoteIP())
	nets := trustedProxyNets.Load()
	if ip == nil || nets == nil {
		return false
	}
	for _, n := range *nets {
		if n.Contains(ip) {
			return !fromCore(c)
		}
	}
	return false
}

// fromCore reports whether the request arrived over a connection the core
// dialed.
//
// A peer's address does not make it a proxy. The core dials from this host, so
// a proxy client who asks an inbound for 127.0.0.1:<panel port> comes in from
// loopback just as a reverse proxy would. Its X-Forwarded-For used to be
// believed, which let the client pick the address the login limiter counted
// against. Such a peer is never a proxy, whichever address it has.
func fromCore(c *gin.Context) bool {
	local, ok := c.Request.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && core.Dialed(c.Request.RemoteAddr, local.String())
}
