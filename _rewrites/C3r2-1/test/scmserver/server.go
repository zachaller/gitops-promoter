package scmserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configures a Server.
type Options struct {
	Logger      *slog.Logger        // default: discards everything
	Listen      map[Provider]string // provider -> listen address; missing => "127.0.0.1:0"
	AdminListen string              // default "127.0.0.1:0"
	DataDir     string              // default: new temp dir "scmserver-*", removed by Shutdown
	PublicHost  string              // default "localhost"; host used in URLs generated outside a request
	CertPEM     []byte              // serving cert; when empty a CA + serving cert are generated
	KeyPEM      []byte
	CAPEM       []byte // CA served at /ca.pem
}

// addrSet holds the bound listener addresses. It is published once by Start and read without locks (S4).
type addrSet struct {
	providers map[Provider]string
	admin     string
}

// Server is a test SCM server impersonating every supported provider.
type Server struct {
	opts       Options
	logger     *slog.Logger
	dataDir    string
	tempData   bool
	publicHost string
	caPEM      []byte
	tlsCert    tls.Certificate

	// mu guards all repository, pull request and status state (S1).
	mu           sync.Mutex
	nextID       int64
	repos        map[int64]*repo
	statuses     []*commitStatus
	azureNumbers map[string]int
	projectUUIDs map[string]string
	labelNums    map[string]int64
	mergeTasks   map[string]*mergeTask

	// authMu guards credentials, GitHub Apps and installation tokens.
	authMu        sync.Mutex
	tokens        map[Provider]map[string]bool
	basics        map[Provider]map[string]string
	apps          map[int64]*githubApp
	installTokens map[string]*installationToken

	// behMu guards behaviors and rate-limit windows.
	behMu     sync.Mutex
	behaviors map[Provider]Behavior
	rlWindows map[Provider]map[string]*rateWindow

	// faultMu guards fault rules.
	faultMu     sync.Mutex
	faults      []*FaultRule
	nextFaultID int64

	// logMu guards the request log.
	logMu  sync.Mutex
	reqLog []RequestRecord

	// whMu guards webhook subscriptions and deliveries.
	whMu          sync.Mutex
	webhooks      []WebhookSubscription
	nextWebhookID int64
	deliveries    []*WebhookDelivery

	addrs atomic.Pointer[addrSet]

	lifeMu  sync.Mutex
	started bool
	stopped bool
	servers []*http.Server
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	whWG    sync.WaitGroup
}

var gitVersionRe = regexp.MustCompile(`(\d+)\.(\d+)`)

const minGitMajor, minGitMinor = 2, 38

// New creates a server. Nothing listens until Start.
func New(ctx context.Context, opts Options) (*Server, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil || gitPath == "" {
		return nil, errors.New("git is required on PATH")
	}
	out, err := exec.CommandContext(ctx, gitPath, "version").Output()
	if err != nil {
		return nil, errors.New("git is required on PATH")
	}
	m := gitVersionRe.FindStringSubmatch(string(out))
	if m == nil {
		return nil, fmt.Errorf("git %d.%d or newer is required, found %s.%s", minGitMajor, minGitMinor, "0", "0")
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return nil, fmt.Errorf("git %d.%d or newer is required, found %s.%s", minGitMajor, minGitMinor, m[1], m[2])
	}

	s := &Server{
		opts:          opts,
		logger:        opts.Logger,
		publicHost:    opts.PublicHost,
		repos:         map[int64]*repo{},
		azureNumbers:  map[string]int{},
		projectUUIDs:  map[string]string{},
		labelNums:     map[string]int64{},
		mergeTasks:    map[string]*mergeTask{},
		tokens:        map[Provider]map[string]bool{},
		basics:        map[Provider]map[string]string{},
		apps:          map[int64]*githubApp{},
		installTokens: map[string]*installationToken{},
		behaviors:     map[Provider]Behavior{},
		rlWindows:     map[Provider]map[string]*rateWindow{},
		nextID:        1000,
	}
	if s.logger == nil {
		s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.publicHost == "" {
		s.publicHost = "localhost"
	}
	for _, p := range AllProviders {
		s.behaviors[p] = DefaultBehavior(p)
	}

	certPEM, keyPEM, caPEM := opts.CertPEM, opts.KeyPEM, opts.CAPEM
	if len(certPEM) == 0 {
		caCert, caKey, err := GenerateCA("scmserver test CA")
		if err != nil {
			return nil, err
		}
		var hosts []string
		seen := map[string]bool{}
		for _, h := range []string{s.publicHost, "localhost", "127.0.0.1", "::1"} {
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
		certPEM, keyPEM, err = GenerateServingCert(caCert, caKey, hosts)
		if err != nil {
			return nil, err
		}
		caPEM = caCert
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load serving certificate: %w", err)
	}
	s.tlsCert = cert
	s.caPEM = caPEM

	if opts.DataDir == "" {
		dir, err := os.MkdirTemp("", "scmserver-*")
		if err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
		s.dataDir = dir
		s.tempData = true
	} else {
		if err := os.MkdirAll(opts.DataDir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
		abs, err := absPath(opts.DataDir)
		if err != nil {
			return nil, err
		}
		s.dataDir = abs
	}
	return s, nil
}

// CAPEM returns the PEM CA certificate clients must trust (nil when unknown).
func (s *Server) CAPEM() []byte {
	if len(s.caPEM) == 0 {
		return nil
	}
	return append([]byte(nil), s.caPEM...)
}

// Start binds every provider listener and the admin API and starts serving.
func (s *Server) Start(ctx context.Context) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.started {
		return errors.New("server already started")
	}
	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{s.tlsCert},
		NextProtos:   []string{"http/1.1"},
	}
	var lc net.ListenConfig
	listeners := map[Provider]net.Listener{}
	closeAll := func() {
		for _, l := range listeners {
			_ = l.Close()
		}
	}
	addrs := &addrSet{providers: map[Provider]string{}}
	for _, p := range AllProviders {
		addr := s.opts.Listen[p]
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		l, err := lc.Listen(ctx, "tcp", addr)
		if err != nil {
			closeAll()
			return fmt.Errorf("listen for %s on %s: %w", p, addr, err)
		}
		listeners[p] = l
		addrs.providers[p] = l.Addr().String()
	}
	adminAddr := s.opts.AdminListen
	if adminAddr == "" {
		adminAddr = "127.0.0.1:0"
	}
	adminL, err := lc.Listen(ctx, "tcp", adminAddr)
	if err != nil {
		closeAll()
		return fmt.Errorf("listen for admin API on %s: %w", adminAddr, err)
	}
	addrs.admin = adminL.Addr().String()
	s.addrs.Store(addrs)

	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	errLog := slog.NewLogLogger(s.logger.Handler(), slog.LevelDebug)
	for _, p := range AllProviders {
		srv := &http.Server{
			Handler:           s.providerHandler(p, s.providerRouter(p)),
			TLSConfig:         tlsConfig,
			ReadHeaderTimeout: 30 * time.Second,
			ErrorLog:          errLog,
			// HTTP/1.1 only: faults hijack connections and git speaks HTTP/1.1.
			TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
			BaseContext:  func(net.Listener) context.Context { return s.ctx },
		}
		s.servers = append(s.servers, srv)
		l := tls.NewListener(listeners[p], tlsConfig)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("provider listener stopped", "provider", p, "error", err)
			}
		}()
	}
	adminSrv := &http.Server{
		Handler:           s.adminHandler(),
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          errLog,
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
	}
	s.servers = append(s.servers, adminSrv)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := adminSrv.Serve(adminL); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("admin listener stopped", "error", err)
		}
	}()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runScheduler(s.ctx)
	}()
	s.started = true
	s.logger.Info("scmserver started", "admin", "http://"+addrs.admin, "dataDir", s.dataDir)
	return nil
}

// Shutdown stops every listener and background goroutine and removes a temporary DataDir.
func (s *Server) Shutdown(ctx context.Context) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.stopped {
		return nil
	}
	s.stopped = true
	var errs []error
	if s.cancel != nil {
		s.cancel()
	}
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			_ = srv.Close()
		}
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		s.whWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
	}
	if s.tempData {
		if err := os.RemoveAll(s.dataDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Addr returns the bound host:port of p's listener ("" before Start).
func (s *Server) Addr(p Provider) string {
	a := s.addrs.Load()
	if a == nil {
		return ""
	}
	return a.providers[p]
}

// port returns the bound port of p's listener.
func (s *Server) port(p Provider) string {
	_, port, err := net.SplitHostPort(s.Addr(p))
	if err != nil {
		return ""
	}
	return port
}

// Domain returns "localhost:<port>" for p's listener.
func (s *Server) Domain(p Provider) string {
	return "localhost:" + s.port(p)
}

// AdminURL returns the admin API base URL, or "" before Start.
func (s *Server) AdminURL() string {
	a := s.addrs.Load()
	if a == nil || a.admin == "" {
		return ""
	}
	return "http://" + a.admin
}

// baseURL is the public base URL of p's listener, used outside requests.
func (s *Server) baseURL(p Provider) string {
	return "https://" + net.JoinHostPort(s.publicHost, s.port(p))
}

// Info describes the listeners and the data directory.
func (s *Server) Info() ServerInfo {
	info := ServerInfo{Providers: map[Provider]ProviderInfo{}, DataDir: s.dataDir}
	for _, p := range AllProviders {
		info.Providers[p] = ProviderInfo{Address: s.Addr(p), Domain: s.Domain(p), BaseURL: s.baseURL(p)}
	}
	return info
}

// now is the single time source (S3).
func (s *Server) now() time.Time { return time.Now() }

// ---- request pipeline ----

// reqState is per-request information for the request log.
type reqState struct {
	principal string
	fault     bool
	git       bool
}

// statusWriter records the status code and supports hijacking and flushing.
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		return n, fmt.Errorf("write response: %w", err)
	}
	return n, nil
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	w.hijacked = true
	conn, rw, err := h.Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("hijack: %w", err)
	}
	return conn, rw, nil
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func isGitPath(path string) bool {
	for _, suffix := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack", "/HEAD"} {
		if strings.HasSuffix(path, suffix) && len(strings.Trim(strings.TrimSuffix(path, suffix), "/")) > 0 {
			return true
		}
	}
	return false
}

// providerHandler implements the request pipeline of B19.
func (s *Server) providerHandler(p Provider, rt *router) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		st := &reqState{}
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			status := sw.status
			if status == 0 && !sw.hijacked {
				status = http.StatusOK
			}
			s.recordRequest(RequestRecord{
				Time:       start,
				Provider:   p,
				Method:     r.Method,
				Path:       r.URL.Path,
				Query:      r.URL.RawQuery,
				Principal:  st.principal,
				Duration:   D(s.now().Sub(start)),
				StatusCode: status,
				Fault:      st.fault,
				Git:        st.git,
			})
		}()
		b := s.Behavior(p)
		if delay := b.Latency.Duration + jitter(b.LatencyJitter.Duration); delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if s.applyFaults(p, sw, r, st) {
			return
		}
		if isGitPath(r.URL.Path) {
			st.git = true
			s.serveGit(p, sw, r, st)
			return
		}
		rt.serve(s, p, sw, r, st)
	})
}

func jitter(limit time.Duration) time.Duration {
	if limit <= 0 {
		return 0
	}
	return rand.N(limit)
}

// ---- router ----

type handlerFunc func(c *reqCtx)

// routeOpts controls authentication of a route.
type routeAuth int

const (
	authRequired routeAuth = iota
	authNone
	authGitHubApp
)

type route struct {
	method  string
	segs    []string
	auth    routeAuth
	handler handlerFunc
}

type router struct {
	routes []route
}

func (rt *router) add(method, pattern string, auth routeAuth, h handlerFunc) {
	rt.routes = append(rt.routes, route{method: method, segs: splitPattern(pattern), auth: auth, handler: h})
}

func (rt *router) handle(method, pattern string, h handlerFunc) {
	rt.add(method, pattern, authRequired, h)
}

func splitPattern(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// splitPath splits an escaped URL path into unescaped segments; a trailing slash is ignored.
func splitPath(escaped string) []string {
	escaped = strings.Trim(escaped, "/")
	if escaped == "" {
		return nil
	}
	raw := strings.Split(escaped, "/")
	out := make([]string, len(raw))
	for i, seg := range raw {
		if u, err := url.PathUnescape(seg); err == nil {
			out[i] = u
		} else {
			out[i] = seg
		}
	}
	return out
}

func (r route) match(segs []string) (map[string]string, bool) {
	params := map[string]string{}
	for i, ps := range r.segs {
		if strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "...}") {
			if i >= len(segs) {
				return nil, false
			}
			params[ps[1:len(ps)-4]] = strings.Join(segs[i:], "/")
			return params, true
		}
		if i >= len(segs) {
			return nil, false
		}
		if strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "}") {
			params[ps[1:len(ps)-1]] = segs[i]
			continue
		}
		if !strings.EqualFold(ps, segs[i]) {
			return nil, false
		}
	}
	if len(segs) != len(r.segs) {
		return nil, false
	}
	return params, true
}

// reqCtx is the context passed to REST handlers.
type reqCtx struct {
	s         *Server
	p         Provider
	w         http.ResponseWriter
	r         *http.Request
	params    map[string]string
	principal *principal
	st        *reqState
}

func (c *reqCtx) param(name string) string { return c.params[name] }

func (c *reqCtx) query(name string) string { return c.r.URL.Query().Get(name) }

// base returns "https://" + the request's Host (B20).
func (c *reqCtx) base() string { return "https://" + c.r.Host }

func (c *reqCtx) json(status int, v any) { writeJSON(c.w, status, v) }

func (c *reqCtx) err(status int, msg string) { writeProviderError(c.w, c.p, status, msg) }

func (c *reqCtx) empty(status int) { writeEmpty(c.w, status) }

// decode decodes the JSON body into v, answering 400 on failure.
func (c *reqCtx) decode(v any) bool { return decodeJSONBody(c.w, c.r, c.p, v) }

func (rt *router) serve(s *Server, p Provider, w http.ResponseWriter, r *http.Request, st *reqState) {
	segs := splitPath(r.URL.EscapedPath())
	for _, rte := range rt.routes {
		if rte.method != r.Method {
			continue
		}
		params, ok := rte.match(segs)
		if !ok {
			continue
		}
		c := &reqCtx{s: s, p: p, w: w, r: r, params: params, st: st}
		switch rte.auth {
		case authRequired:
			pr := s.authenticate(p, r)
			if pr == nil {
				writeUnauthorized(w, p)
				return
			}
			c.principal = pr
			st.principal = pr.name
			if s.rateLimited(c) {
				return
			}
		case authGitHubApp:
			pr, msg := s.authenticateApp(r)
			if pr == nil {
				writeGitHubError(w, http.StatusUnauthorized, msg, nil)
				return
			}
			c.principal = pr
			st.principal = pr.name
			if s.rateLimited(c) {
				return
			}
		case authNone:
		}
		rte.handler(c)
		return
	}
	writeProviderError(w, p, http.StatusNotFound, "Not Found")
}

// providerRouter builds the REST router of provider p.
func (s *Server) providerRouter(p Provider) *router {
	rt := &router{}
	switch p {
	case GitHub:
		s.githubRoutes(rt)
	case GitLab:
		s.gitlabRoutes(rt)
	case AzureDevOps:
		s.azureRoutes(rt)
	case BitbucketCloud:
		s.bitbucketRoutes(rt)
	case Gitea, Forgejo:
		s.giteaRoutes(rt, p)
	case BitbucketDataCenter:
		s.bbdcRoutes(rt)
	}
	return rt
}
