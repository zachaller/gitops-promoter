package scmserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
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
	ctx         context.Context
	cancel      context.CancelFunc
	logger      *slog.Logger
	tlsConfig   *tls.Config
	listen      map[Provider]string
	addrs       map[Provider]string
	repos       map[int64]*repo
	prs         map[int64]*pullRequest
	azureNums   map[string]int
	projUUIDs   map[string]string
	labelGUIDs  map[string]int64
	tokens      map[Provider]map[string]bool
	users       map[Provider]map[string]string
	apps        map[int64]*githubApp
	instTokens  map[string]*installationToken
	behavior    map[Provider]Behavior
	rateWindows map[Provider]map[string]*rateWindow
	bbTasks     map[string]*bbTask
	adminListen string
	adminAddr   string
	dataDir     string
	publicHost  string
	gitPath     string
	caPEM       []byte
	statuses    []*commitStatus
	webhooks    []WebhookSubscription
	deliveries  []WebhookDelivery
	faults      []*FaultRule
	requests    []RequestRecord
	servers     []*http.Server
	loopWG      sync.WaitGroup
	deliveryWG  sync.WaitGroup
	mu          sync.Mutex
	nextID      int64
	nextHookID  int64
	nextFaultID int64
	tempDataDir bool
	started     bool
	closing     bool
}

// New creates a server. Nothing listens until Start.
func New(_ context.Context, opts Options) (*Server, error) {
	gitPath, err := checkGit()
	if err != nil {
		return nil, err
	}
	s := &Server{
		logger:      opts.Logger,
		listen:      map[Provider]string{},
		addrs:       map[Provider]string{},
		adminListen: opts.AdminListen,
		publicHost:  opts.PublicHost,
		gitPath:     gitPath,
		nextID:      1000,
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if s.logger == nil {
		s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.publicHost == "" {
		s.publicHost = "localhost"
	}
	if s.adminListen == "" {
		s.adminListen = "127.0.0.1:0"
	}
	for p, addr := range opts.Listen {
		s.listen[p] = addr
	}
	if opts.DataDir == "" {
		dir, err := os.MkdirTemp("", "scmserver-*")
		if err != nil {
			return nil, fmt.Errorf("create data directory: %w", err)
		}
		s.dataDir, s.tempDataDir = dir, true
	} else {
		if err := os.MkdirAll(opts.DataDir, 0o755); err != nil {
			return nil, fmt.Errorf("create data directory: %w", err)
		}
		s.dataDir = opts.DataDir
	}

	certPEM, keyPEM, caPEM := opts.CertPEM, opts.KeyPEM, opts.CAPEM
	if len(certPEM) == 0 {
		caCert, caKey, err := GenerateCA("scmserver test CA")
		if err != nil {
			s.cleanupTemp()
			return nil, err
		}
		hosts := dedupeHosts([]string{s.publicHost, "localhost", "127.0.0.1", "::1"})
		certPEM, keyPEM, err = GenerateServingCert(caCert, caKey, hosts)
		if err != nil {
			s.cleanupTemp()
			return nil, err
		}
		caPEM = caCert
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		s.cleanupTemp()
		return nil, fmt.Errorf("load serving certificate: %w", err)
	}
	s.caPEM = caPEM
	s.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	s.resetStateLocked()
	return s, nil
}

// resetStateLocked initializes (or clears) all in-memory state. Callers hold s.mu or own s exclusively.
func (s *Server) resetStateLocked() {
	s.repos = map[int64]*repo{}
	s.prs = map[int64]*pullRequest{}
	s.azureNums = map[string]int{}
	s.projUUIDs = map[string]string{}
	s.labelGUIDs = map[string]int64{}
	s.tokens = map[Provider]map[string]bool{}
	s.users = map[Provider]map[string]string{}
	s.apps = map[int64]*githubApp{}
	s.instTokens = map[string]*installationToken{}
	s.bbTasks = map[string]*bbTask{}
	s.statuses = nil
	s.webhooks = nil
	s.deliveries = nil
	s.faults = nil
	s.requests = nil
	s.resetBehaviorLocked()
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

func (s *Server) cleanupTemp() {
	if s.tempDataDir {
		_ = os.RemoveAll(s.dataDir)
	}
}

// now is the server's single time source.
func (s *Server) now() time.Time { return time.Now() }

// CAPEM returns the CA certificate clients must trust (nil if unknown).
func (s *Server) CAPEM() []byte { return s.caPEM }

// Start binds every provider listener and the admin API and starts background work.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("server already started")
	}
	s.started = true
	s.mu.Unlock()
	_ = ctx
	errLog := log.New(io.Discard, "", 0)

	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			_ = l.Close()
		}
	}
	for _, p := range AllProviders {
		addr := s.listen[p]
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			closeAll()
			return fmt.Errorf("listen for %s on %s: %w", p, addr, err)
		}
		listeners = append(listeners, l)
		s.mu.Lock()
		s.addrs[p] = l.Addr().String()
		s.mu.Unlock()
		srv := &http.Server{
			Handler:           s.providerHandler(p),
			TLSConfig:         s.tlsConfig.Clone(),
			TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
			ReadHeaderTimeout: 30 * time.Second,
			ErrorLog:          errLog,
		}
		s.servers = append(s.servers, srv)
	}
	al, err := net.Listen("tcp", s.adminListen)
	if err != nil {
		closeAll()
		return fmt.Errorf("listen for admin API on %s: %w", s.adminListen, err)
	}
	s.mu.Lock()
	s.adminAddr = al.Addr().String()
	s.mu.Unlock()
	adminSrv := &http.Server{Handler: s.adminHandler(), ReadHeaderTimeout: 30 * time.Second, ErrorLog: errLog}

	for i, srv := range s.servers {
		l := listeners[i]
		s.loopWG.Go(func() {
			if err := srv.ServeTLS(l, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("provider listener stopped", "error", err)
			}
		})
	}
	s.servers = append(s.servers, adminSrv)
	s.loopWG.Go(func() {
		if err := adminSrv.Serve(al); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("admin listener stopped", "error", err)
		}
	})
	s.loopWG.Go(s.scheduler)
	s.logger.Info("scmserver started", "admin", s.AdminURL(), "dataDir", s.dataDir)
	return nil
}

// Shutdown stops every listener and background goroutine and removes a temporary data directory.
func (s *Server) Shutdown(ctx context.Context) error {
	var errs []error
	if s.cancel != nil {
		s.cancel()
	}
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.loopWG.Wait()
		s.deliveryWG.Wait()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrs[p]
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
func (s *Server) Domain(p Provider) string { return "localhost:" + s.port(p) }

// baseURL returns p's public base URL, "https://<PublicHost>:<port>".
func (s *Server) baseURL(p Provider) string {
	return "https://" + net.JoinHostPort(s.publicHost, s.port(p))
}

// AdminURL returns "http://<admin addr>", or "" before Start.
func (s *Server) AdminURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adminAddr == "" {
		return ""
	}
	return "http://" + s.adminAddr
}

type ctxKey struct{}

// reqState returns the request's log state.
func reqState(r *http.Request) *requestState {
	if st, ok := r.Context().Value(ctxKey{}).(*requestState); ok {
		return st
	}
	return &requestState{}
}

// providerHandler builds p's request pipeline (B19).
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
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		sw := &statusWriter{ResponseWriter: w}
		st := &requestState{}
		defer func() {
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			s.recordRequest(RequestRecord{
				Time: start, Provider: p, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
				Principal: st.principal, Duration: D(s.now().Sub(start)), StatusCode: status, Fault: st.fault, Git: st.git,
			})
		}()
		b := s.Behavior(p)
		if delay := b.Latency.Duration + jitter(b.LatencyJitter.Duration); delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-r.Context().Done():
				t.Stop()
			}
		}
		if rule, ok := s.matchFault(p, r); ok {
			st.fault = true
			if s.applyFault(sw, r, p, rule) {
				return
			}
		}
		if prefix, suffix, ok := splitGitPath(r.URL.Path); ok {
			s.serveGit(sw, r, p, prefix, suffix, st)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, st))
		if _, pattern := mux.Handler(r); pattern == "" {
			writeProviderError(sw, p, http.StatusNotFound, "Not Found")
			return
		}
		mux.ServeHTTP(sw, r)
	})
}

func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

// authedHandler is a REST handler with an authenticated principal.
type authedHandler func(w http.ResponseWriter, r *http.Request, pr *principal)

// handle registers an authenticated, rate-limited REST route (B20).
func (s *Server) handle(mux *http.ServeMux, p Provider, pattern string, h authedHandler) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		pr, ok := s.authenticate(p, r)
		if !ok {
			writeUnauthorized(w, p)
			return
		}
		reqState(r).principal = pr.name
		if !s.applyRateLimit(w, p, pr) {
			return
		}
		h(w, r, pr)
	})
}

// pathInt parses a numeric path value.
func pathInt(r *http.Request, name string) (int, bool) {
	n, err := strconv.Atoi(r.PathValue(name))
	return n, err == nil
}

// scheduler lands due Azure DevOps completions and Bitbucket Cloud async merges every 20ms.
func (s *Server) scheduler() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.runDueCompletions()
			s.runDueAsyncMerges()
		}
	}
}
