package git_test

// Benchmarks that compare the git clone model of two versions of this package, for example main
// (one clone per identity) against the shared-clone change (one clone per repository with
// per-identity refs). The file uses only API present on both, so hack/bench-shared-clone.sh can copy
// it unchanged into a worktree of either version.
//
// One "op" is one round in which every identity of the fixture does the work of one reconcile. See
// hack/bench-shared-clone.sh for how to run and compare. Tunables (environment variables):
//
//	BENCH_IDS        identities per fixture, comma separated (default "10,50,200")
//	BENCH_CONC       concurrent reconciles, comma separated (default "1,10")
//	BENCH_FILES      files in the hydrated tree (default 2000)
//	BENCH_HISTORY    commits of shared history (default 200)
//	BENCH_TRANSPORT  "file" (default) or "http" (git http-backend in-process)
//	BENCH_LATENCY    extra delay per HTTP request in http mode, e.g. "20ms"
//	BENCH_GIT_CALLS  log file the git wrapper appends one subcommand per line to (set by the script)

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

func BenchmarkSharedClone(b *testing.B) {
	// Without a logger controller-runtime prints a warning with a stack trace into the middle of a
	// result line, which benchstat then drops.
	if os.Getenv("BENCH_TRACE_LOG") != "" {
		ctrllog.SetLogger(logr.New(benchLogCounter))
	} else {
		ctrllog.SetLogger(logr.Discard())
	}
	scenarios := []struct {
		name string
		fn   func(b *testing.B, f *benchFixture, conc int)
	}{
		{"ColdStart", benchColdStart},
		{"SteadyNoChange", benchSteadyNoChange},
		{"RemoteAdvance", benchRemoteAdvance},
		{"HistoryNotes", benchHistoryNotes},
		{"ManyRefs", benchManyRefs},
	}
	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			for _, ids := range benchEnvInts("BENCH_IDS", []int{10, 50, 200}) {
				b.Run("ids="+strconv.Itoa(ids), func(b *testing.B) {
					for _, conc := range benchEnvInts("BENCH_CONC", []int{1, 10}) {
						b.Run("conc="+strconv.Itoa(conc), func(b *testing.B) {
							f := newBenchFixture(b, ids)
							sc.fn(b, f, conc)
						})
					}
				})
			}
		})
	}
}

// ---------------------------------------------------------------------------------------------
// Scenarios

// benchColdStart: no clone exists yet. Every identity clones and does one full first reconcile.
func benchColdStart(b *testing.B, f *benchFixture, conc int) {
	ctx := b.Context()
	m := newBenchMeter()
	var disk, clones int64
	for range b.N {
		b.StopTimer()
		envs := f.newEnvs()
		b.StartTimer()
		m.start()
		f.reconcileAll(b, ctx, envs, conc, true)
		m.stop()
		b.StopTimer()
		d, c := benchDisk(envs)
		disk += d
		clones += int64(c)
		f.removeClones(envs)
		b.StartTimer()
	}
	m.report(b)
	b.ReportMetric(float64(disk)/float64(b.N)/(1<<20), "disk-MB")
	b.ReportMetric(float64(clones)/float64(b.N), "clones")
}

// benchSteadyNoChange: clones are warm and the remote has not moved. Every identity reconciles again
// with a fresh EnvironmentOperations, as the controllers create one per reconcile.
func benchSteadyNoChange(b *testing.B, f *benchFixture, conc int) {
	ctx := b.Context()
	f.reconcileAll(b, ctx, f.newEnvs(), conc, true)
	b.Cleanup(func() { f.removeClones(f.newEnvs()) })
	m := newBenchMeter()
	b.ResetTimer()
	for range b.N {
		m.start()
		f.reconcileAll(b, ctx, f.newEnvs(), conc, false)
		m.stop()
	}
	m.report(b)
}

// benchRemoteAdvance: clones are warm; before each op every pair's proposed branch gets a new
// hydrated commit and its active branch a promotion commit (outside the timer). The CTP and CTPH
// identity of a pair both read the moved active branch.
func benchRemoteAdvance(b *testing.B, f *benchFixture, conc int) {
	ctx := b.Context()
	f.reconcileAll(b, ctx, f.newEnvs(), conc, true)
	b.Cleanup(func() { f.removeClones(f.newEnvs()) })
	m := newBenchMeter()
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		f.advanceAll(b, i)
		b.StartTimer()
		m.start()
		f.reconcileAll(b, ctx, f.newEnvs(), conc, false)
		m.stop()
	}
	m.report(b)
}

// benchHistoryNotes: clones are warm; every CTP identity writes a history note on its active tip at
// the same time. Errors are counted, not fatal: they are part of what is measured.
func benchHistoryNotes(b *testing.B, f *benchFixture, conc int) {
	ctx := b.Context()
	f.reconcileAll(b, ctx, f.newEnvs(), conc, true)
	b.Cleanup(func() { f.removeClones(f.newEnvs()) })
	m := newBenchMeter()
	var errs, busy atomic.Int64
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		envs := f.newEnvs()
		writers := make([]int, 0, len(envs))
		for j := range envs {
			if envs[j].kind == "ctp" {
				writers = append(writers, j)
			}
		}
		b.StartTimer()
		m.start()
		benchPool(len(writers), conc, func(k int) {
			e := envs[writers[k]]
			sha := f.activeSha(e.pair)
			if _, err := e.ops.GetBranchSha(ctx, f.active(e.pair), sha); err != nil {
				b.Errorf("GetBranchSha: %v", err)
				return
			}
			err := e.ops.SetHistoryNote(ctx, sha, map[string][]string{"Bench": {strconv.Itoa(i), e.identity}})
			if err != nil {
				errs.Add(1)
				if strings.Contains(err.Error(), "still in progress") {
					busy.Add(1)
				}
			}
		})
		m.stop()
	}
	m.report(b)
	b.ReportMetric(float64(errs.Load())/float64(b.N), "note-errors/op")
	b.ReportMetric(float64(busy.Load())/float64(b.N), "note-busy/op")
}

// benchManyRefs: every identity is warm (so a shared clone holds every identity's refs); then one
// identity reconciles repeatedly. Exposes any per-call cost that grows with refs in the clone.
func benchManyRefs(b *testing.B, f *benchFixture, conc int) {
	ctx := b.Context()
	f.reconcileAll(b, ctx, f.newEnvs(), conc, true)
	b.Cleanup(func() { f.removeClones(f.newEnvs()) })
	const rounds = 20
	m := newBenchMeter()
	b.ResetTimer()
	for range b.N {
		m.start()
		for range rounds {
			e := f.newEnvs()[0]
			f.reconcile(b, ctx, e, false)
		}
		m.stop()
	}
	m.report(b)
}

// ---------------------------------------------------------------------------------------------
// Fixture

type benchEnv struct {
	ops      *git.EnvironmentOperations
	identity string
	kind     string // "ctp" or "ctph"
	pair     int
}

type benchFixture struct {
	remote  string // bare repository on disk
	url     string // what the provider hands git: the path, or an http URL
	workDir string
	pairs   int
	ids     int
	repo    *v1alpha1.GitRepository
	gap     *fakeGitProvider

	mu   sync.Mutex
	tips map[string]string // branch -> current remote sha
}

func newBenchFixture(b *testing.B, ids int) *benchFixture {
	b.Helper()
	b.StopTimer()
	defer b.StartTimer()
	if ids < 2 {
		ids = 2
	}
	root := b.TempDir()
	f := &benchFixture{
		remote:  filepath.Join(root, "remote.git"),
		workDir: filepath.Join(root, "work"),
		pairs:   ids / 2,
		ids:     ids,
		tips:    map[string]string{},
	}
	benchGit(b, root, "init", "--bare", "-b", "main", f.remote)
	benchGit(b, f.remote, "config", "http.receivepack", "true")
	benchGit(b, root, "init", "-b", "main", f.workDir)
	for _, kv := range [][2]string{{"user.name", "Bench"}, {"user.email", "bench@example.com"}, {"commit.gpgsign", "false"}, {"gc.auto", "0"}} {
		benchGit(b, f.workDir, "config", kv[0], kv[1])
	}
	benchGit(b, f.workDir, "remote", "add", "origin", f.remote)

	// Shared history: a hydrated tree of many manifests, then commits that each touch a few of them.
	files := benchEnvInt("BENCH_FILES", 2000)
	history := benchEnvInt("BENCH_HISTORY", 200)
	for i := range files {
		benchWrite(b, f.workDir, benchManifestPath(i), benchManifest(i, 0))
	}
	benchGit(b, f.workDir, "add", "-A")
	benchGit(b, f.workDir, "commit", "-q", "-m", "initial hydration")
	for c := 1; c < history; c++ {
		for k := range 10 {
			i := (c*37 + k*101) % files
			benchWrite(b, f.workDir, benchManifestPath(i), benchManifest(i, c))
		}
		benchGit(b, f.workDir, "commit", "-q", "-a", "-m", fmt.Sprintf("hydrate %d", c))
	}

	// One active and one proposed branch per pair, both on top of the shared history.
	for p := range f.pairs {
		benchGit(b, f.workDir, "checkout", "-q", "-B", f.active(p), "main")
		benchWrite(b, f.workDir, fmt.Sprintf("envs/%d/hydrator.metadata", p), fmt.Sprintf(`{"drySha":"dry-%d-0"}`, p))
		benchGit(b, f.workDir, "add", "-A")
		benchGit(b, f.workDir, "commit", "-q", "-m", fmt.Sprintf("promote pair %d", p))
		benchGit(b, f.workDir, "checkout", "-q", "-B", f.proposed(p))
		benchWrite(b, f.workDir, fmt.Sprintf("envs/%d/app.yaml", p), benchManifest(p, -1))
		benchGit(b, f.workDir, "add", "-A")
		benchGit(b, f.workDir, "commit", "-q", "-m", fmt.Sprintf("hydrate pair %d", p))
	}
	benchGit(b, f.workDir, "push", "-q", "origin", "--all")
	f.refreshTips(b)

	f.url = f.remote
	if os.Getenv("BENCH_TRANSPORT") == "http" {
		f.url = benchHTTPServer(b, filepath.Dir(f.remote)) + "/remote.git"
	}
	f.gap = &fakeGitProvider{tempDirPath: f.url}
	f.repo = newTestGitRepository()
	return f
}

func (f *benchFixture) active(p int) string   { return fmt.Sprintf("env/p%d", p) }
func (f *benchFixture) proposed(p int) string { return fmt.Sprintf("env/p%d-next", p) }

func (f *benchFixture) activeSha(p int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tips[f.active(p)]
}

func (f *benchFixture) tip(branch string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tips[branch]
}

func (f *benchFixture) refreshTips(b *testing.B) {
	out := benchGit(b, f.remote, "for-each-ref", "--format=%(objectname) %(refname:strip=2)", "refs/heads/")
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if sha, branch, ok := strings.Cut(line, " "); ok {
			f.tips[branch] = sha
		}
	}
}

// newEnvs returns a fresh EnvironmentOperations per identity: a CTP and a CTPH identity per pair.
// By default the two identities of a pair are adjacent, so with concurrency they reconcile at the
// same moment. BENCH_ORDER=grouped lists every CTP first and then every CTPH.
func (f *benchFixture) newEnvs() []benchEnv {
	envs := make([]benchEnv, 0, f.pairs*2)
	type slot struct {
		p    int
		kind string
	}
	var slots []slot
	if os.Getenv("BENCH_ORDER") == "grouped" {
		for _, kind := range []string{"ctp", "ctph"} {
			for p := range f.pairs {
				slots = append(slots, slot{p, kind})
			}
		}
	} else {
		for p := range f.pairs {
			slots = append(slots, slot{p, "ctp"}, slot{p, "ctph"})
		}
	}
	for _, sl := range slots {
		p := sl.p
		for _, kind := range []string{sl.kind} {
			id := fmt.Sprintf("bench/pair-%d", p)
			if kind == "ctph" {
				id += "-history"
			}
			envs = append(envs, benchEnv{ops: git.NewEnvironmentOperations(f.repo, f.gap, id), identity: id, kind: kind, pair: p})
		}
	}
	return envs
}

// reconcile does the git work of one reconcile of the identity's controller. CTP: snapshot both
// branches, resolve both tips, fetch notes, check for conflicts, read active history. CTPH: snapshot
// and resolve the active branch, fetch notes, read active history.
func (f *benchFixture) reconcile(b *testing.B, ctx context.Context, e benchEnv, first bool) {
	ops := e.ops
	if err := ops.CloneRepo(ctx); err != nil {
		b.Errorf("%s CloneRepo: %v", e.identity, err)
		return
	}
	active, proposed := f.active(e.pair), f.proposed(e.pair)
	branches := []string{active}
	if e.kind == "ctp" {
		branches = append(branches, proposed)
	}
	if err := ops.SnapshotRemoteRefs(ctx, branches...); err != nil {
		b.Errorf("%s SnapshotRemoteRefs: %v", e.identity, err)
		return
	}
	var activeSha string
	for _, br := range branches {
		last := ""
		if !first {
			last = f.tip(br)
		}
		sha, err := ops.GetBranchSha(ctx, br, last)
		if err != nil {
			b.Errorf("%s GetBranchSha(%s): %v", e.identity, br, err)
			return
		}
		if want := f.tip(br); sha != want {
			b.Errorf("%s GetBranchSha(%s) = %s, remote has %s", e.identity, br, sha, want)
			return
		}
		if br == active {
			activeSha = sha
		}
	}
	if err := ops.FetchNotes(ctx); err != nil {
		b.Errorf("%s FetchNotes: %v", e.identity, err)
		return
	}
	if e.kind == "ctp" {
		if _, err := ops.HasConflict(ctx, proposed, active); err != nil {
			b.Errorf("%s HasConflict: %v", e.identity, err)
			return
		}
	}
	if _, err := ops.GetRevListFirstParent(ctx, activeSha, 10); err != nil {
		b.Errorf("%s GetRevListFirstParent: %v", e.identity, err)
	}
}

func (f *benchFixture) reconcileAll(b *testing.B, ctx context.Context, envs []benchEnv, conc int, first bool) {
	benchPool(len(envs), conc, func(i int) { f.reconcile(b, ctx, envs[i], first) })
	if b.Failed() {
		b.FailNow()
	}
}

// advanceAll gives every proposed branch a new hydrated commit and every active branch a promotion
// commit. The same manifest change goes to every pair, as one dry commit hydrates every environment.
func (f *benchFixture) advanceAll(b *testing.B, round int) {
	for p := range f.pairs {
		benchGit(b, f.workDir, "checkout", "-q", f.proposed(p))
		benchWrite(b, f.workDir, "shared/config.yaml", benchManifest(0, 1000+round))
		benchWrite(b, f.workDir, fmt.Sprintf("envs/%d/app.yaml", p), benchManifest(p, 1000+round))
		benchGit(b, f.workDir, "add", "-A")
		benchGit(b, f.workDir, "commit", "-q", "-m", fmt.Sprintf("hydrate round %d", round))
		benchGit(b, f.workDir, "checkout", "-q", f.active(p))
		benchWrite(b, f.workDir, "shared/config.yaml", benchManifest(0, 1000+round))
		benchWrite(b, f.workDir, fmt.Sprintf("envs/%d/hydrator.metadata", p), fmt.Sprintf(`{"drySha":"dry-%d-%d"}`, p, round+1))
		benchGit(b, f.workDir, "add", "-A")
		benchGit(b, f.workDir, "commit", "-q", "-m", fmt.Sprintf("promote round %d", round))
	}
	benchGit(b, f.workDir, "push", "-q", "-f", "origin", "--all")
	f.refreshTips(b)
}

func (f *benchFixture) removeClones(envs []benchEnv) {
	for _, e := range envs {
		_ = e.ops.RemoveClone()
	}
}

// ---------------------------------------------------------------------------------------------
// Measurement

type benchMeter struct {
	cpu          time.Duration
	procs, fetch int64
	push, lsRem  int64
	t0           time.Duration
	skipOwn      int64
	adopted      int64
	calls        string
}

func newBenchMeter() *benchMeter { return &benchMeter{calls: os.Getenv("BENCH_GIT_CALLS")} }

func childCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func (m *benchMeter) start() {
	benchLogCounter.reset()
	if m.calls != "" {
		_ = os.Truncate(m.calls, 0)
	}
	m.t0 = childCPU()
}

func (m *benchMeter) stop() {
	m.cpu += childCPU() - m.t0
	m.skipOwn += benchLogCounter.get("local branch already matches remote")
	m.adopted += benchLogCounter.get("remote tip already in the shared clone")
	if m.calls == "" {
		return
	}
	data, err := os.ReadFile(m.calls)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		m.procs++
		switch line {
		case "fetch":
			m.fetch++
		case "push":
			m.push++
		case "ls-remote":
			m.lsRem++
		}
	}
}

// report adds the metrics. CPU includes the fixture's own git calls made with the timer stopped only
// where noted by the scenario; every scenario measures them between start and stop only.
func (m *benchMeter) report(b *testing.B) {
	n := float64(b.N)
	b.ReportMetric(float64(m.cpu.Milliseconds())/n, "git-cpu-ms/op")
	if os.Getenv("BENCH_TRACE_LOG") != "" {
		b.ReportMetric(float64(m.skipOwn)/n, "skip-own/op")
		b.ReportMetric(float64(m.adopted)/n, "adopted/op")
	}
	if m.calls != "" {
		b.ReportMetric(float64(m.procs)/n, "git-procs/op")
		b.ReportMetric(float64(m.fetch)/n, "fetches/op")
		b.ReportMetric(float64(m.push)/n, "pushes/op")
		b.ReportMetric(float64(m.lsRem)/n, "ls-remotes/op")
	}
}

// benchDisk returns the bytes on disk of the distinct clones of envs, and how many there are.
func benchDisk(envs []benchEnv) (int64, int) {
	seen := map[string]bool{}
	var total int64
	for _, e := range envs {
		p := e.ops.ClonePath()
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok {
					total += st.Blocks * 512
				} else {
					total += info.Size()
				}
			}
			return nil
		})
	}
	return total, len(seen)
}

// ---------------------------------------------------------------------------------------------
// Helpers (private to this file so it does not depend on helpers that differ between versions)

func benchPool(n, conc int, fn func(i int)) {
	if conc < 1 {
		conc = 1
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(conc, n) {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
}

func benchGit(b *testing.B, dir string, args ...string) string {
	b.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// The fixture's own git calls must not be counted by the wrapper; call the real git directly.
	if real := os.Getenv("BENCH_REAL_GIT"); real != "" {
		cmd.Path = real
		cmd.Err = nil
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func benchWrite(b *testing.B, dir, rel, content string) {
	b.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		b.Fatal(err)
	}
}

func benchManifestPath(i int) string {
	return fmt.Sprintf("apps/app-%03d/%s-%d.yaml", i%100, []string{"deployment", "service", "configmap", "ingress"}[i%4], i)
}

func benchManifest(i, version int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app-%d\n  labels:\n    version: \"%d\"\nspec:\n  replicas: 3\n  template:\n    spec:\n      containers:\n", i, version)
	for c := range 4 {
		fmt.Fprintf(&sb, "      - name: c%d\n        image: registry.example.com/app-%d/c%d:v%d\n        env:\n", c, i, c, version)
		for e := range 6 {
			fmt.Fprintf(&sb, "        - name: VAR_%d_%d\n          value: \"value-%d-%d-%d\"\n", c, e, i, e, version)
		}
	}
	return sb.String()
}

func benchEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func benchEnvInts(name string, def []int) []int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	var out []int
	for _, s := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

// benchHTTPServer serves the bare repositories under root with git http-backend (smart HTTP, push
// enabled), with an optional delay per request to approximate network round trips.
func benchHTTPServer(b *testing.B, root string) string {
	b.Helper()
	execPath := strings.TrimSpace(benchGit(b, root, "--exec-path"))
	var latency time.Duration
	if v := os.Getenv("BENCH_LATENCY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			b.Fatalf("BENCH_LATENCY: %v", err)
		}
		latency = d
	}
	handler := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=bench"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if latency > 0 {
			time.Sleep(latency)
		}
		handler.ServeHTTP(w, r)
	}))
	b.Cleanup(srv.Close)
	return srv.URL
}

// benchLogCounter counts log messages by prefix, to see which path GetBranchSha took. Only the version
// that logs a message can count it; the other reports 0.
var benchLogCounter = &benchLogSink{counts: map[string]int64{}}

type benchLogSink struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (s *benchLogSink) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.counts)
}

func (s *benchLogSink) get(prefix string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, v := range s.counts {
		if strings.HasPrefix(k, prefix) {
			n += v
		}
	}
	return n
}

func (s *benchLogSink) Init(logr.RuntimeInfo)       {}
func (s *benchLogSink) Enabled(int) bool            { return true }
func (s *benchLogSink) Error(error, string, ...any) {}
func (s *benchLogSink) Info(_ int, msg string, _ ...any) {
	s.mu.Lock()
	s.counts[msg]++
	s.mu.Unlock()
}
func (s *benchLogSink) WithValues(...any) logr.LogSink { return s }
func (s *benchLogSink) WithName(string) logr.LogSink   { return s }
