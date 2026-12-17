package scmserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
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

// Server is a test SCM server impersonating every supported provider.
type Server struct {
	ctx         context.Context
	cancel      context.CancelFunc
	logger      *slog.Logger
	tlsCert     tls.Certificate
	listen      map[Provider]string
	adminListen string
	dataDir     string
	publicHost  string
	gitPath     string
	caPEM       []byte
	tempDataDir bool

	// Listener state, guarded by lnMu. Never acquire s.mu while holding lnMu.
	lnMu      sync.RWMutex
	addrs     map[Provider]string
	adminAddr string
	servers   []*http.Server
	started   bool
	stopped   bool

	serveWG sync.WaitGroup // listener goroutines
	bgWG    sync.WaitGroup // scheduler and webhook deliveries

	routers map[Provider]*router

	// Store state, guarded by mu. Never acquire a repo's gitMu while holding mu.
	mu            sync.Mutex
	repos         map[int64]*repo
	prs           map[int64]*pullRequest
	statuses      []*commitStatus
	tokens        map[Provider]map[string]bool
	passwords     map[Provider]map[string]string
	githubApps    map[int64]*githubApp
	installTokens map[string]*installationToken
	behavior      map[Provider]Behavior
	rateWindows   map[Provider]map[string]*rateWindow
	faults        []*FaultRule
	requests      []RequestRecord
	webhooks      []*WebhookSubscription
	deliveries    []*WebhookDelivery
	azureNumbers  map[string]int
	azureLabelIDs map[string]int64
	projectUUIDs  map[string]string
	mergeTasks    map[string]*mergeTask
	nextID        int64
	nextFaultID   int64
	nextHookID    int64
}

var gitVersionRe = regexp.MustCompile(`(\d+)\.(\d+)`)

// New creates a server. Nothing listens until Start.
func New(ctx context.Context, opts Options) (*Server, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("git is required on PATH")
	}
	out, err := exec.CommandContext(ctx, gitPath, "version").Output()
	if err != nil {
		return nil, fmt.Errorf("run git version: %w", err)
	}
	m := gitVersionRe.FindStringSubmatch(string(out))
	if m == nil {
		return nil, fmt.Errorf("cannot parse git version %q", strings.TrimSpace(string(out)))
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 2 || (major == 2 && minor < 38) {
		return nil, fmt.Errorf("git %d.%d or newer is required, found %s.%s", 2, 38, m[1], m[2])
	}

	s := &Server{
		logger:      opts.Logger,
		listen:      map[Provider]string{},
		adminListen: opts.AdminListen,
		publicHost:  opts.PublicHost,
		gitPath:     gitPath,
		addrs:       map[Provider]string{},
	}
	if s.logger == nil {
		s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.publicHost == "" {
		s.publicHost = "localhost"
	}
	if s.adminListen == "" {
		s.adminListen = "127.0.0.1:0"
	}
	for p, a := range opts.Listen {
		s.listen[p] = a
	}

	if opts.DataDir == "" {
		dir, err := os.MkdirTemp("", "scmserver-*")
		if err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
		s.dataDir = dir
		s.tempDataDir = true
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

	certPEM, keyPEM, caPEM := opts.CertPEM, opts.KeyPEM, opts.CAPEM
	if len(certPEM) == 0 {
		ca, caKey, err := GenerateCA("scmserver test CA")
		if err != nil {
			s.cleanupTemp()
			return nil, err
		}
		hosts := dedupeStrings([]string{s.publicHost, "localhost", "127.0.0.1", "::1"})
		certPEM, keyPEM, err = GenerateServingCert(ca, caKey, hosts)
		if err != nil {
			s.cleanupTemp()
			return nil, err
		}
		caPEM = ca
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		s.cleanupTemp()
		return nil, fmt.Errorf("load serving certificate: %w", err)
	}
	s.tlsCert = cert
	s.caPEM = caPEM

	s.resetStateLocked()
	s.routers = map[Provider]*router{}
	for _, p := range AllProviders {
		s.routers[p] = s.buildRouter(p)
	}
	return s, nil
}

func (s *Server) cleanupTemp() {
	if s.tempDataDir {
		_ = os.RemoveAll(s.dataDir)
	}
}

func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// now is the server's single time source.
func (s *Server) now() time.Time { return time.Now() }

// CAPEM returns the PEM of the CA clients must trust (nil if unknown).
func (s *Server) CAPEM() []byte { return s.caPEM }

// Start binds every provider listener and the admin API and starts serving.
func (s *Server) Start(ctx context.Context) error {
	s.lnMu.Lock()
	if s.started {
		s.lnMu.Unlock()
		return errors.New("server already started")
	}
	s.started = true
	s.lnMu.Unlock()

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{s.tlsCert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
	}
	type bound struct {
		srv *http.Server
		ln  net.Listener
	}
	var all []bound
	closeAll := func() {
		for _, b := range all {
			_ = b.ln.Close()
		}
	}
	addrs := map[Provider]string{}
	errLog := log.New(io.Discard, "", 0)
	for _, p := range AllProviders {
		addr := s.listen[p]
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			closeAll()
			return fmt.Errorf("listen for %s on %s: %w", p, addr, err)
		}
		addrs[p] = ln.Addr().String()
		srv := &http.Server{
			Handler:           s.providerHandler(p),
			ReadHeaderTimeout: 30 * time.Second,
			ErrorLog:          errLog,
		}
		all = append(all, bound{srv: srv, ln: tls.NewListener(ln, tlsConfig)})
	}
	adminLn, err := net.Listen("tcp", s.adminListen)
	if err != nil {
		closeAll()
		return fmt.Errorf("listen for admin API on %s: %w", s.adminListen, err)
	}
	adminSrv := &http.Server{Handler: s.adminHandler(), ReadHeaderTimeout: 30 * time.Second, ErrorLog: errLog}
	all = append(all, bound{srv: adminSrv, ln: adminLn})

	bgCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.lnMu.Lock()
	s.ctx, s.cancel = bgCtx, cancel
	s.addrs = addrs
	s.adminAddr = adminLn.Addr().String()
	for _, b := range all {
		s.servers = append(s.servers, b.srv)
	}
	s.lnMu.Unlock()

	for _, b := range all {
		s.serveWG.Add(1)
		go func(b bound) {
			defer s.serveWG.Done()
			if err := b.srv.Serve(b.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("serve", "error", err)
			}
		}(b)
	}

	s.bgWG.Add(1)
	go s.scheduler(bgCtx)

	for _, p := range AllProviders {
		s.logger.Info("provider listening", "provider", p, "address", s.Addr(p))
	}
	s.logger.Info("admin API listening", "url", s.AdminURL())
	return nil
}

// Shutdown stops every listener, waits for background work and removes a temporary data directory.
func (s *Server) Shutdown(ctx context.Context) error {
	s.lnMu.Lock()
	if s.stopped {
		s.lnMu.Unlock()
		return nil
	}
	s.stopped = true
	cancel := s.cancel
	servers := append([]*http.Server(nil), s.servers...)
	s.lnMu.Unlock()

	if cancel != nil {
		cancel()
	}
	var errs []error
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			_ = srv.Close()
		}
	}
	s.serveWG.Wait()
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
	}
	if s.tempDataDir {
		if err := os.RemoveAll(s.dataDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Addr returns the bound host:port of p's listener.
func (s *Server) Addr(p Provider) string {
	s.lnMu.RLock()
	defer s.lnMu.RUnlock()
	return s.addrs[p]
}

// Domain returns "localhost:<port>" of p's listener, the value for an ScmProvider's domain.
func (s *Server) Domain(p Provider) string {
	return "localhost:" + portOf(s.Addr(p))
}

// AdminURL returns "http://<admin addr>", or "" before Start.
func (s *Server) AdminURL() string {
	s.lnMu.RLock()
	defer s.lnMu.RUnlock()
	if s.adminAddr == "" {
		return ""
	}
	return "http://" + s.adminAddr
}

// publicBaseURL returns "https://<PublicHost>:<port>" of p.
func (s *Server) publicBaseURL(p Provider) string {
	return "https://" + net.JoinHostPort(s.publicHost, portOf(s.Addr(p)))
}

func portOf(addr string) string {
	if addr == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return port
}

// scheduler lands due Azure DevOps completions and Bitbucket Cloud async merges.
func (s *Server) scheduler(ctx context.Context) {
	defer s.bgWG.Done()
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.runScheduled()
		}
	}
}

// background returns the server's background context (cancelled by Shutdown).
func (s *Server) background() context.Context {
	s.lnMu.RLock()
	defer s.lnMu.RUnlock()
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// ---- request pipeline and routing ----

// gitSuffixes are the URL path suffixes served by git smart HTTP.
var gitSuffixes = []string{"/info/refs", "/git-upload-pack", "/git-receive-pack", "/HEAD"}

// providerHandler returns the HTTP handler of provider p's listener.
func (s *Server) providerHandler(p Provider) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		sw := &statusWriter{ResponseWriter: w}
		state := &requestState{}
		defer func() {
			status := sw.status
			if status == 0 {
				if sw.hijacked {
					status = 0
				} else {
					status = http.StatusOK
				}
			}
			s.recordRequest(RequestRecord{
				Time:       start,
				Provider:   p,
				Method:     r.Method,
				Path:       r.URL.Path,
				Query:      r.URL.RawQuery,
				Principal:  state.principal,
				Duration:   D(time.Since(start)),
				StatusCode: status,
				Fault:      state.fault,
				Git:        state.git,
			})
			s.logger.Debug("request", "provider", p, "method", r.Method, "path", r.URL.Path,
				"status", status, "duration", time.Since(start), "principal", state.principal)
		}()

		if d := s.latencyFor(p); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-r.Context().Done():
				t.Stop()
			}
		}

		path := r.URL.Path
		for _, suffix := range gitSuffixes {
			if strings.HasSuffix(path, suffix) && len(path) > len(suffix)+1 {
				state.git = true
				break
			}
		}

		if rule, ok := s.matchFault(p, r); ok {
			state.fault = true
			if s.applyFault(sw, r, p, rule) {
				return
			}
		}

		if state.git {
			s.serveGit(sw, r, p, state)
			return
		}
		s.serveREST(sw, r, p, state)
	})
}

// authMode selects how a route authenticates.
type authMode int

const (
	authToken authMode = iota // provider credentials required
	authNone                  // no authentication
	authJWT                   // GitHub App JWT
)

// routeCtx carries a matched route's parameters and principal.
type routeCtx struct {
	params map[string]string
	pr     *principal
	app    *githubApp
	p      Provider
}

// param returns a path parameter.
func (rc *routeCtx) param(name string) string { return rc.params[name] }

type handlerFunc func(w http.ResponseWriter, r *http.Request, rc *routeCtx)

type route struct {
	h      handlerFunc
	method string
	segs   []string
	auth   authMode
}

// router matches request paths against segment patterns. Literal segments compare case-insensitively.
type router struct {
	routes []route
}

func (rt *router) handle(method, pattern string, auth authMode, h handlerFunc) {
	rt.routes = append(rt.routes, route{method: method, segs: splitPath(pattern), auth: auth, h: h})
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// match finds the first route matching r.
func (rt *router) match(r *http.Request) (route, map[string]string, bool) {
	segs := splitPath(r.URL.EscapedPath())
	for _, rte := range rt.routes {
		if rte.method != "" && rte.method != r.Method {
			continue
		}
		params, ok := matchSegs(rte.segs, segs)
		if ok {
			return rte, params, true
		}
	}
	return route{}, nil, false
}

func matchSegs(pattern, segs []string) (map[string]string, bool) {
	params := map[string]string{}
	for i, ps := range pattern {
		if strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "...}") {
			if i >= len(segs) {
				return nil, false
			}
			rest := make([]string, 0, len(segs)-i)
			for _, s := range segs[i:] {
				u, err := url.PathUnescape(s)
				if err != nil {
					return nil, false
				}
				rest = append(rest, u)
			}
			params[ps[1:len(ps)-4]] = strings.Join(rest, "/")
			return params, true
		}
		if i >= len(segs) {
			return nil, false
		}
		if strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "}") {
			u, err := url.PathUnescape(segs[i])
			if err != nil || u == "" {
				return nil, false
			}
			params[ps[1:len(ps)-1]] = u
			continue
		}
		if !strings.EqualFold(ps, segs[i]) {
			return nil, false
		}
	}
	if len(pattern) != len(segs) {
		return nil, false
	}
	return params, true
}

// serveREST routes a REST request of provider p.
func (s *Server) serveREST(w http.ResponseWriter, r *http.Request, p Provider, state *requestState) {
	rte, params, ok := s.routers[p].match(r)
	if !ok {
		writeProviderError(w, p, http.StatusNotFound, "Not Found")
		return
	}
	rc := &routeCtx{params: params, p: p}
	switch rte.auth {
	case authToken:
		pr, ok := s.authenticate(p, r)
		if !ok {
			writeUnauthorized(w, p)
			return
		}
		state.principal = pr.name
		rc.pr = pr
		if !s.applyRateLimit(w, p, pr) {
			return
		}
	case authJWT:
		pr, app, err := s.authenticateJWT(r)
		if err != nil {
			writeProviderError(w, p, http.StatusUnauthorized, err.Error())
			return
		}
		state.principal = pr.name
		rc.pr, rc.app = pr, app
		if !s.applyRateLimit(w, p, pr) {
			return
		}
	default:
		if pr, ok := s.authenticate(p, r); ok {
			state.principal = pr.name
			rc.pr = pr
		}
	}
	rte.h(w, r, rc)
}

// buildRouter registers provider p's REST routes.
func (s *Server) buildRouter(p Provider) *router {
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
	default:
	}
	return rt
}
