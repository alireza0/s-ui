package api

import (
	"encoding/gob"
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

const (
	loginSession = "LOGIN_SESSION"
)

func init() {
	gob.Register(model.User{})
}

// BaseSessionOptions are the cookie attributes that do not depend on the
// request, so the session store and every login share one definition.
//
// HttpOnly keeps the session out of reach of script: the panel renders
// operator-supplied strings in several places, and without it any one of them
// turning into an XSS hands over the session outright. The frontend router
// used to read this cookie to decide whether it was logged in, which is why
// this could not be set before; it now tracks that itself.
//
// SameSite=Strict is safe in both HTTP and HTTPS mode -- it has nothing to do
// with TLS -- and stops a cross-site request from carrying the session at all.
func BaseSessionOptions(maxAgeMinutes int) sessions.Options {
	o := sessions.Options{
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	if maxAgeMinutes > 0 {
		o.MaxAge = maxAgeMinutes * 60
	}
	return o
}

// NewSessionStore creates the cookie store that holds the panel's sessions.
// web.go and the tests both get theirs here, so there is one configuration.
//
// The library keeps a session's lifetime twice. The store's options turn into
// the Max-Age attribute, which only tells the browser when to forget the
// cookie. The cookie codecs compare the signed login time of every incoming
// cookie with the clock, and that is the limit the server applies itself.
// Options() changes the first only, so the codecs stayed at the library's 30
// days and a copied session cookie was accepted long after the configured age
// had passed and the browser had discarded its own.
//
// The codecs are left alone when no session age is configured: the browser
// gets no Max-Age and the server keeps the 30 days as its limit. Passing 0 to
// a codec would not mean "no age set" but "never expires".
func NewSessionStore(secret []byte, maxAgeMinutes int) sessions.Store {
	store := cookie.NewStore(secret)
	o := BaseSessionOptions(maxAgeMinutes)
	store.Options(o)
	if o.MaxAge > 0 {
		if s, ok := store.(interface{ MaxAge(age int) }); ok {
			s.MaxAge(o.MaxAge)
		}
	}
	return store
}

func sessionOptions(c *gin.Context, maxAgeMinutes int) sessions.Options {
	o := BaseSessionOptions(maxAgeMinutes)
	o.Secure = requestIsHTTPS(c)
	return o
}

// requestIsHTTPS reports whether the browser reached the panel over TLS.
//
// It must be derived per request, never hardcoded: a browser will not send a
// Secure cookie over plain HTTP, so a fixed true breaks login on every
// HTTP-only install, and a fixed false gives up the protection on HTTPS ones.
//
// Behind a reverse proxy the panel itself speaks plain HTTP, so the forwarded
// scheme is the only evidence there. It is believed only from a trusted proxy
// -- otherwise anyone able to reach an HTTP-only panel directly could set the
// header and make the browser refuse to send the cookie back, locking the
// operator out of their own panel.
func requestIsHTTPS(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	if !strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		return false
	}
	return isTrustedProxy(c.RemoteIP())
}

func SetLoginUser(c *gin.Context, userName string, maxAge int) error {
	token, err := (&service.UserService{}).NewSession(userName, maxAge)
	if err != nil {
		return err
	}
	s := sessions.Default(c)
	s.Set(loginSession, token)
	s.Options(sessionOptions(c, maxAge))
	return s.Save()
}

func SetMaxAge(c *gin.Context) error {
	s := sessions.Default(c)
	s.Options(sessionOptions(c, 0))
	return s.Save()
}

// GetLoginUser returns the name of the user this request is logged in as, or
// "" if it is not logged in.
//
// The signature on the cookie shows that the panel issued it once, and no more
// than that. While the cookie held the username and that was taken at its
// word, a copy stayed good after a logout, after the password was changed and
// even after the username was gone, for as long as the signature was accepted.
// The cookie now holds a token that is looked up for every request, in a
// record the server is able to remove.
func GetLoginUser(c *gin.Context) string {
	userName, err := sessionUser(c)
	if err != nil {
		return ""
	}
	return userName
}

func sessionUser(c *gin.Context) (string, error) {
	s := sessions.Default(c)
	token, _ := s.Get(loginSession).(string)
	return (&service.UserService{}).SessionUser(token)
}

func IsLogin(c *gin.Context) bool {
	return GetLoginUser(c) != ""
}

func ClearSession(c *gin.Context) error {
	s := sessions.Default(c)
	// The expired cookie sent below makes this browser forget its copy and
	// does nothing about any other. Ending the session is done here.
	var err error
	if token, ok := s.Get(loginSession).(string); ok {
		err = (&service.UserService{}).EndSession(token)
	}
	s.Clear()
	// Same attributes as the cookie being replaced. A browser matches the
	// deletion against Path and Secure, so an expiry written with different
	// attributes leaves the original cookie in place.
	o := sessionOptions(c, 0)
	o.MaxAge = -1
	s.Options(o)
	s.Save()
	return err
}
