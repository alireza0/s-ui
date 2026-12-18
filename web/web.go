package web

import (
	"context"
	"crypto/tls"
	"embed"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/api"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/network"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-contrib/gzip"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

//go:embed *
var content embed.FS

type Server struct {
	httpServer     *http.Server
	listener       net.Listener
	ctx            context.Context
	cancel         context.CancelFunc
	settingService service.SettingService
}

func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

func (s *Server) initRouter() (http.Handler, error) {
	if config.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.Default()

	// gin trusts every proxy by default, so any client could set
	// X-Forwarded-For and forge the address written to the login log and the
	// one the login limiter counts against. Only the proxies the operator
	// named are believed; by default, one on the same host.
	trusted, err := s.settingService.GetTrustedProxies()
	if err != nil {
		logger.Warning("invalid trustedProxies setting, trusting only loopback: ", err)
		trusted, _ = service.ParseTrustedProxies(service.DefaultTrustedProxies)
	}
	if err := api.SetTrustedProxies(engine, trusted); err != nil {
		return nil, err
	}

	// Load the HTML template
	t := template.New("").Funcs(engine.FuncMap)
	template, err := t.ParseFS(content, "html/index.html")
	if err != nil {
		return nil, err
	}
	engine.SetHTMLTemplate(template)

	base_url, err := s.settingService.GetWebPath()
	if err != nil {
		return nil, err
	}

	webDomain, err := s.settingService.GetWebDomain()
	if err != nil {
		return nil, err
	}

	secret, err := s.settingService.GetSecret()
	if err != nil {
		return nil, err
	}

	engine.Use(middleware.BufferResponse, gzip.Gzip(gzip.DefaultCompression))
	assetsBasePath := base_url + "assets/"

	sessionMaxAge, err := s.settingService.GetSessionMaxAge()
	if err != nil {
		return nil, err
	}

	// The per-session options set at login only reach the cookie the login
	// response writes. Without the same lifetime on the store, every later
	// response rewrote the cookie as a session cookie, so "remember me" lasted
	// until the browser was closed whatever the operator configured.
	store := api.NewSessionStore(secret, sessionMaxAge)
	engine.Use(sessions.Sessions("s-ui", store))

	// The panel is an admin surface: nothing may frame it, guess its
	// content types, or learn panel URLs from a Referer. A page the
	// operator visits while logged in could otherwise embed the panel
	// and clickjack it -- the SameOrigin middleware does not stop that,
	// because a click inside a frame posts with the panel's own Origin.
	// The CSP is only frame-ancestors on purpose: a fuller policy has to
	// be fitted to the built frontend (its inline BASE_URL script,
	// Vuetify's inline styles) without breaking it, which is a frontend
	// change, not a header change.
	engine.Use(func(c *gin.Context) {
		c.Header("Content-Security-Policy", "frame-ancestors 'none'")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "same-origin")
		c.Next()
	})

	engine.Use(func(c *gin.Context) {
		uri := c.Request.RequestURI
		if strings.HasPrefix(uri, assetsBasePath) {
			c.Header("Cache-Control", "max-age=31536000")
		}
	})

	// Serve the assets folder
	assetsFS, err := fs.Sub(content, "html/assets")
	if err != nil {
		panic(err)
	}

	engine.StaticFS(assetsBasePath, http.FS(assetsFS))

	group_apiv2 := engine.Group(base_url + "apiv2")
	apiv2 := api.NewAPIv2Handler(group_apiv2)

	// Only the cookie-authenticated group. apiv2 authenticates with a Token
	// header, which a cross-site page cannot set without the panel answering a
	// CORS preflight it never answers.
	group_api := engine.Group(base_url+"api", middleware.SameOrigin())
	api.NewAPIHandler(group_api, apiv2)

	// Serve index.html as the entry point
	// Handle all other routes by serving index.html
	engine.NoRoute(func(c *gin.Context) {
		// A request for a file that assets/ does not have lands here too,
		// and by then its path has already earned it the one-year lifetime.
		// Nothing answered below is that asset; it all depends on the
		// session and on the running version. A shared cache that stored
		// the login redirect under the name of the next release's script
		// would hand it out instead of the script once the panel is updated.
		c.Header("Cache-Control", "no-store")
		if c.Request.URL.Path == strings.TrimSuffix(base_url, "/") {
			c.Redirect(http.StatusTemporaryRedirect, base_url)
			return
		}
		if !strings.HasPrefix(c.Request.URL.Path, base_url) {
			c.String(404, "")
			return
		}
		if c.Request.URL.Path != base_url+"login" && !api.IsLogin(c) {
			c.Redirect(http.StatusTemporaryRedirect, base_url+"login")
			return
		}
		if c.Request.URL.Path == base_url+"login" && api.IsLogin(c) {
			c.Redirect(http.StatusTemporaryRedirect, base_url)
			return
		}
		c.HTML(http.StatusOK, "index.html", gin.H{"BASE_URL": base_url})
	})

	if webDomain != "" {
		// Wrapped around the engine rather than added with engine.Use:
		// gin answers some requests without running any middleware.
		return middleware.DomainValidator(webDomain, engine), nil
	}

	return engine, nil
}

func (s *Server) Start() (err error) {
	//This is an anonymous function, no function name
	defer func() {
		if err != nil {
			s.Stop()
		}
	}()

	engine, err := s.initRouter()
	if err != nil {
		return err
	}

	certFile, err := s.settingService.GetCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.settingService.GetKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.settingService.GetListen()
	if err != nil {
		return err
	}
	port, err := s.settingService.GetPort()
	if err != nil {
		return err
	}
	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	// Both or neither. This was an OR, so setting only one of the two put the
	// server into TLS mode with half a configuration and failed to start with
	// an error that named neither setting.
	switch {
	case certFile != "" && keyFile != "":
		webDomain, err := s.settingService.GetWebDomain()
		if err != nil {
			listener.Close()
			return err
		}
		c, err := network.NewTLSConfig(certFile, keyFile, webDomain)
		if err != nil {
			listener.Close()
			return err
		}
		listener = network.NewAutoHttpsListener(listener)
		listener = tls.NewListener(listener, c)
		logger.Info("web server run https on", listener.Addr())
	case certFile != "" || keyFile != "":
		listener.Close()
		missing, set := "webKeyFile", "webCertFile"
		if certFile == "" {
			missing, set = "webCertFile", "webKeyFile"
		}
		return common.NewError("TLS needs both a certificate and a key: ", set,
			" is set but ", missing, " is empty. Set both to serve HTTPS, or clear both to serve HTTP.")
	default:
		logger.Info("web server run http on", listener.Addr())
	}
	s.listener = listener

	s.httpServer = &http.Server{
		Handler: engine,
		// Without a header deadline a connection that never finishes its
		// request headers holds a goroutine and a file descriptor for good.
		// The body and response limits are deliberately generous: a database
		// import uploads a file, and checkOutbound runs a 15s probe.
		ReadHeaderTimeout: 20 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	go func() {
		s.httpServer.Serve(listener)
	}()

	return nil
}

func (s *Server) Stop() error {
	var err error
	if s.httpServer != nil {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
		err = s.httpServer.Shutdown(shutdownCtx)
		cancelShutdown()
		if err != nil {
			// Shutdown only stops waiting at its deadline; connections with a
			// request in progress stay open. Close them here, or such a request
			// keeps running in the old handlers after an in-process restart,
			// admitted by a session secret and API tokens that may since be gone.
			_ = s.httpServer.Close()
			s.cancel()
			if s.listener != nil {
				_ = s.listener.Close()
			}
			return err
		}
	} else if s.listener != nil {
		err = s.listener.Close()
		if err != nil {
			s.cancel()
			return err
		}
	}
	s.cancel()
	return nil
}

func (s *Server) GetCtx() context.Context {
	return s.ctx
}
