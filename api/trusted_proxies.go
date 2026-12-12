package api

import (
	"net"
	"sync/atomic"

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

func isTrustedProxy(remoteIP string) bool {
	ip := net.ParseIP(remoteIP)
	nets := trustedProxyNets.Load()
	if ip == nil || nets == nil {
		return false
	}
	for _, n := range *nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
