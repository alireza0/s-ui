package middleware

import (
	"net"
	"net/http"
	"strings"
)

// DomainValidator answers 403 to a request for any other host, and only then
// lets next see it. It wraps the whole handler and is not gin middleware on
// purpose: gin sends a trailing-slash redirect without running any
// middleware, so a request for another host got a 301 in place of the 403
// whenever its path was one slash away from a route.
func DomainValidator(domain string, next http.Handler) http.Handler {
	// A domain saved as "[2001:db8::1]" must match the unbracketed host below.
	domain = strings.TrimSuffix(strings.TrimPrefix(domain, "["), "]")
	// An address matches in any spelling of it, as in the TLS server name check.
	domainIP := net.ParseIP(domain)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		// An IPv6 host on the default port has no port and keeps its brackets.
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")

		// Host names are case-insensitive, as in the TLS server name check.
		ok := strings.EqualFold(host, domain)
		if domainIP != nil {
			ok = domainIP.Equal(net.ParseIP(host))
		}
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}
