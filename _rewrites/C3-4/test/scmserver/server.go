package scmserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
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
	ctx    context.Context
	cancel context.CancelFunc
	logger *slog.Logger

	listen      map[Provider]string
	adminListen string
	dataDir     string
	tempDataDir bool
	publicHost  string
	cert        tls.Certificate
	caPEM       []byte

	// Listener state, guarded by lmu. Never take another lock while holding lmu.
	lmu       sync.Mutex
	listeners map[Provider]net.Listener
	adminLn   net.Listener
	servers   []*http.Server
	started   bool

	wg sync.WaitGroup // scheduler, servers and webhook deliveries

	// Store state, guarded by mu.
	mu              sync.Mutex
	nextID          int64
	repos           map[int64]*repo
	prs             map[int64]*pullRequest
	statuses        []*commitStatus
	tokens          map[Provider]map[string]bool
	users           map[Provider]map[string]string
	apps            map[int64]*githubApp
	instTokens      map[string]*installationToken
	azureProjectIDs map[string]string
	azureNumbers    map[string]int
	bbTasks         map[string]*bbTask
	behavior        map[Provider]Behavior
	rateWindows     map[Provider]map[string]*rateWindow

	faultMu     sync.Mutex
	faults      []*FaultRule
	nextFaultID int64

	logMu  sync.Mutex
	reqlog []RequestRecord

	hookMu     sync.Mutex
	webhooks   []WebhookSubscription
	nextHookID int64
	deliveries []*WebhookDelivery
	hookClient *http.Client
}

// now is the single time source of the server.
func (s *Server) now() time.Time { return time.Now() }

// New creates a server. Nothing listens until Start.
func New(ctx context.Context, opts Options) (*Server, error) {
	if err := checkGitVersion(ctx); err != nil {
		return nil, err
	}
	s := &Server{
		logger:          opts.Logger,
		listen:          map[Provider]string{},
		adminListen:     opts.AdminListen,
		dataDir:         opts.DataDir,
		publicHost:      opts.PublicHost,
		listeners:       map[Provider]net.Listener{},
		nextID:          1000,
		repos:           map[int64]*repo{},
		prs:             map[int64]*pullRequest{},
		tokens:          map[Provider]map[string]bool{},
		users:           map[Provider]map[string]string{},
		apps:            map[int64]*githubApp{},
		instTokens:      map[string]*installationToken{},
		azureProjectIDs: map[string]string{},
		azureNumbers:    map[string]int{},
		bbTasks:         map[string]*bbTask{},
		hookClient:      &http.Client{Timeout: 15 * time.Second},
	}
	if s.logger == nil {
		s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	for p, addr := range opts.Listen {
		s.listen[p] = addr
	}
	if s.adminListen == "" {
		s.adminListen = "127.0.0.1:0"
	}
	if s.publicHost == "" {
		s.publicHost = "localhost"
	}
	if s.dataDir == "" {
		dir, err := os.MkdirTemp("", "scmserver-*")
		if err != nil {
			return nil, fmt.Errorf("create data directory: %w", err)
		}
		s.dataDir = dir
		s.tempDataDir = true
	} else if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	certPEM, keyPEM, caPEM := opts.CertPEM, opts.KeyPEM, opts.CAPEM
	if len(certPEM) == 0 {
		ca, caKey, err := GenerateCA("scmserver test CA")
		if err != nil {
			return nil, err
		}
		hosts := dedupeHosts([]string{s.publicHost, "localhost", "127.0.0.1", "::1"})
		certPEM, keyPEM, err = GenerateServingCert(ca, caKey, hosts)
		if err != nil {
			return nil, err
		}
		caPEM = ca
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load serving certificate: %w", err)
	}
	s.cert = cert
	if len(caPEM) > 0 {
		s.caPEM = append([]byte(nil), caPEM...)
	}
	s.resetBehaviorLocked()
	return s, nil
}

func dedupeHosts(hosts []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// CAPEM returns the CA certificate clients must trust (nil when unknown).
func (s *Server) CAPEM() []byte {
	if len(s.caPEM) == 0 {
		return nil
	}
	return append([]byte(nil), s.caPEM...)
}

// Start binds every provider listener and the admin API and starts serving.
func (s *Server) Start(ctx context.Context) error {
	s.lmu.Lock()
	if s.started {
		s.lmu.Unlock()
		return errors.New("server already started")
	}
	s.started = true
	s.lmu.Unlock()

	bgCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.ctx, s.cancel = bgCtx, cancel

	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{s.cert},
		NextProtos:   []string{"http/1.1"},
	}
	var lc net.ListenConfig
	listeners := map[Provider]net.Listener{}
	closeAll := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	for _, p := range AllProviders {
		addr := s.listen[p]
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		ln, err := lc.Listen(ctx, "tcp", addr)
		if err != nil {
			closeAll()
			return fmt.Errorf("listen for %s on %s: %w", p, addr, err)
		}
		listeners[p] = ln
	}
	adminLn, err := lc.Listen(ctx, "tcp", s.adminListen)
	if err != nil {
		closeAll()
		return fmt.Errorf("listen for admin API on %s: %w", s.adminListen, err)
	}

	var servers []*http.Server
	for _, p := range AllProviders {
		srv := &http.Server{
			Handler:           s.providerHandler(p),
			ReadHeaderTimeout: 30 * time.Second,
			TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
			ErrorLog:          nil,
			BaseContext:       func(net.Listener) context.Context { return bgCtx },
		}
		servers = append(servers, srv)
		tlsLn := tls.NewListener(listeners[p], tlsConfig)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := srv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("provider server stopped", "provider", p, "error", err)
			}
		}()
	}
	adminSrv := &http.Server{
		Handler:           s.adminHandler(),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return bgCtx },
	}
	servers = append(servers, adminSrv)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("admin server stopped", "error", err)
		}
	}()

	s.lmu.Lock()
	s.listeners = listeners
	s.adminLn = adminLn
	s.servers = servers
	s.lmu.Unlock()

	s.wg.Add(1)
	go s.scheduler(bgCtx)

	for _, p := range AllProviders {
		s.logger.Info("serving provider", "provider", p, "address", s.Addr(p))
	}
	s.logger.Info("serving admin API", "url", s.AdminURL())
	return nil
}

// Shutdown stops every server, waits for background work and in-flight webhook deliveries, and removes a
// temporary data directory.
func (s *Server) Shutdown(ctx context.Context) error {
	s.lmu.Lock()
	servers := s.servers
	s.servers = nil
	s.lmu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	var errs []error
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			_ = srv.Close()
		}
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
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
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if ln, ok := s.listeners[p]; ok {
		return ln.Addr().String()
	}
	return ""
}

// port returns the bound port of p's listener.
func (s *Server) port(p Provider) string {
	_, port, err := net.SplitHostPort(s.Addr(p))
	if err != nil {
		return ""
	}
	return port
}

// Domain returns "localhost:<port>", the value for an ScmProvider's domain.
func (s *Server) Domain(p Provider) string {
	return "localhost:" + s.port(p)
}

// AdminURL returns "http://<admin addr>", or "" before Start.
func (s *Server) AdminURL() string {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if s.adminLn == nil {
		return ""
	}
	return "http://" + s.adminLn.Addr().String()
}

// publicBaseURL returns "https://<PublicHost>:<port>" for p.
func (s *Server) publicBaseURL(p Provider) string {
	return "https://" + net.JoinHostPort(s.publicHost, s.port(p))
}

// Info describes every provider listener and the data directory.
func (s *Server) Info() ServerInfo {
	info := ServerInfo{Providers: map[Provider]ProviderInfo{}, DataDir: s.dataDir}
	for _, p := range AllProviders {
		info.Providers[p] = ProviderInfo{
			Address: s.Addr(p),
			Domain:  s.Domain(p),
			BaseURL: s.publicBaseURL(p),
		}
	}
	return info
}

// providerHandler is the request pipeline of p's listener (B19).
func (s *Server) providerHandler(p Provider) http.Handler {
	mux := http.NewServeMux()
	switch p {
	case GitHub:
		s.registerGitHub(mux)
	case GitLab:
		s.registerGitLab(mux)
	case AzureDevOps:
		s.registerAzure(mux)
	case BitbucketCloud:
		s.registerBitbucket(mux)
	case Gitea, Forgejo:
		s.registerGitea(mux, p)
	case BitbucketDataCenter:
		s.registerBBDC(mux)
	default:
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		rec := &statusRecorder{ResponseWriter: w}
		info := &requestInfo{}
		defer func() {
			s.recordRequest(RequestRecord{
				Time:       start,
				Provider:   p,
				Method:     r.Method,
				Path:       r.URL.Path,
				Query:      r.URL.RawQuery,
				Principal:  info.principal,
				Duration:   D(s.now().Sub(start)),
				StatusCode: rec.code(),
				Fault:      info.fault,
				Git:        info.git,
			})
		}()
		if d := s.Behavior(p).latency(); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		if s.applyFault(p, rec, r, info) {
			return
		}
		if _, _, ok := gitServicePath(r.URL.Path); ok {
			s.serveGit(p, rec, r, info)
			return
		}
		ctx := context.WithValue(r.Context(), requestInfoKey{}, info)
		r = r.WithContext(ctx)
		if _, pattern := mux.Handler(r); pattern == "" {
			writeProviderError(rec, p, http.StatusNotFound, "Not Found")
			return
		}
		mux.ServeHTTP(rec, r)
	})
}

type requestInfoKey struct{}

// setPrincipal records the principal of a request in its request log entry.
func setPrincipal(r *http.Request, name string) {
	if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
		info.principal = name
	}
}

// restHandler is a provider REST handler that runs with an authenticated principal.
type restHandler func(w http.ResponseWriter, r *http.Request, pr principal)

// rest wraps a REST handler with authentication (B-AUTH) and rate limiting (B-RL) for provider p.
func (s *Server) rest(p Provider, h restHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pr, ok := s.restPrincipal(p, r)
		if !ok {
			writeUnauthorized(w, p)
			return
		}
		setPrincipal(r, pr.name)
		if !s.applyRateLimit(p, w, pr) {
			return
		}
		h(w, r, pr)
	}
}

// applyRateLimit counts a request and writes the provider's rate-limit headers; it answers an exceeded request
// and returns false.
func (s *Server) applyRateLimit(p Provider, w http.ResponseWriter, pr principal) bool {
	st := s.countRequest(p, pr.key)
	if !st.counted {
		return true
	}
	h := w.Header()
	resetUnix := strconv.FormatInt(st.reset.Unix(), 10)
	switch p {
	case GitHub:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("X-Ratelimit-Reset", resetUnix)
		h.Set("X-Ratelimit-Used", strconv.Itoa(st.used))
		h.Set("X-Ratelimit-Resource", "core")
		if st.exceeded {
			msg := fmt.Sprintf("API rate limit exceeded for user ID %d.", stableUserID(pr.key))
			if pr.installationID != 0 {
				msg = fmt.Sprintf("API rate limit exceeded for installation ID %d.", pr.installationID)
			}
			writeJSON(w, http.StatusForbidden, map[string]any{
				"message":           msg,
				"documentation_url": "https://docs.github.com/rest/overview/rate-limits-for-the-rest-api",
			})
			return false
		}
	case GitLab:
		h.Set("Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("Ratelimit-Observed", strconv.Itoa(st.used))
		h.Set("Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("Ratelimit-Reset", resetUnix)
		h.Set("Ratelimit-Resettime", st.reset.UTC().Format(http.TimeFormat))
		if st.exceeded {
			h.Set("Retry-After", retryAfter(st.reset, s.now()))
			h.Set("Content-Type", "text/plain; charset=utf-8")
			writeRaw(w, http.StatusTooManyRequests, []byte("Retry later\n"))
			return false
		}
	case BitbucketCloud:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Resource", "api")
		nearLimit := st.remaining*20 < st.limit
		h.Set("X-Ratelimit-Nearlimit", strconv.FormatBool(nearLimit))
		if st.exceeded {
			writeBitbucketError(w, http.StatusTooManyRequests, "Rate limit for this resource has been exceeded", nil)
			return false
		}
	case AzureDevOps:
		if st.exceeded {
			h.Set("Retry-After", retryAfter(st.reset, s.now()))
			h.Set("X-Ratelimit-Resource", "ATCPU")
			writeAzureError(w, http.StatusTooManyRequests, "Request was blocked due to exceeding usage of resource 'ATCPU'.", "")
			return false
		}
	default:
		if st.exceeded {
			writeProviderError(w, p, http.StatusTooManyRequests, "rate limit exceeded")
			return false
		}
	}
	return true
}

func retryAfter(reset, now time.Time) string {
	secs := int(reset.Sub(now).Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}
