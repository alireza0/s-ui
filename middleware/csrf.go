package middleware

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// SameOrigin rejects state-changing requests that did not come from the panel's
// own pages.
//
// The session is a cookie, so without this any page the operator visits while
// logged in can post to the panel in their name -- adding a client, changing
// the password, importing a database. SameSite=Strict on the cookie already
// covers current browsers; this is the half that does not depend on the
// browser being current.
//
// The scheme is compared too, but never as a hardcoded https://. The panel has
// to work on plain HTTP as well as HTTPS, and behind a TLS-terminating proxy
// the scheme the browser used and the one the panel sees differ anyway, so
// demanding https:// unconditionally would reject every legitimate request in
// two of the three deployments. It is demanded only where the request is known
// to have arrived over HTTPS.
func SameOrigin() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}

		if !FromOwnPage(c) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Next()
	}
}

// FromOwnPage tells whether the request was sent by one of the panel's own
// pages. This is the test SameOrigin runs, minus its exemption for reads. A
// GET handler that does something with the request rather than just answering
// it is not a read, so it has to call this on its own.
func FromOwnPage(c *gin.Context) bool {
	// A browser that sends Sec-Fetch-Site has already judged how the page
	// behind the request relates to the panel, and it judges by the whole
	// origin -- scheme included -- using the scheme it really spoke, which a
	// proxy that forwards none cannot hide. Anything but the panel's own
	// origin is turned away; "none" marks a request that no page made. The
	// header is absent from older browsers and, as a rule, from requests to
	// plain-HTTP targets, so the checks below stand on their own and still
	// run for the two values let through here.
	if site := c.GetHeader("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}

	origin := c.GetHeader("Origin")
	if origin == "" {
		origin = c.GetHeader("Referer")
	}
	if origin == "" {
		// Neither header. A form post or an image load on a foreign page
		// cannot add a custom header, so the XHR marker the panel sends is
		// enough to tell them apart -- and checkLogin already answers on it.
		return c.GetHeader("X-Requested-With") == "XMLHttpRequest"
	}

	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || !strings.EqualFold(u.Host, c.Request.Host) {
		return false
	}
	// A matching host is not yet a matching origin. http://host and
	// https://host both drop their default port, and on any other port they
	// are written identically, so the host alone cannot tell them apart. When
	// the panel is reached over HTTPS, a page on http:// is not one of its own
	// -- it is some other service on that host, or someone on the network path
	// answering for it.
	return u.Scheme == "https" || !overHTTPS(c)
}

// overHTTPS reports whether the browser is known to have reached the panel
// over TLS, either terminated by the panel itself or by a reverse proxy that
// announces it in X-Forwarded-Proto. The cookie's Secure flag takes that
// header from trusted proxies only; here any peer is believed, on purpose.
// Nothing is granted on the strength of it -- claiming HTTPS can only get the
// very request that carries the claim refused -- and a web page cannot set it
// on a form post.
func overHTTPS(c *gin.Context) bool {
	return c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}
