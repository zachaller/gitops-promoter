//go:build rrcperf

// Performance harness for the git work a ReleaseRestoredCommit (RRC) reconcile does.
//
// It replays, call for call, what ReleaseRestoredCommitReconciler.release does against a real
// smart-HTTP remote (git http-backend, protocol v2), on synthetic repositories of varying shape:
//
//	NewEnvironmentOperations -> CloneRepo -> FetchNotes -> GetBranchSha(active, "")
//	  -> RestoreBlockState(tip, active, activePath, proposed) -> UnblockRestore -> RemoveClone
//
// and reports per-phase wall time, HTTP round trips and bytes, git subprocess counts and clone size.
//
// Run with:
//
//	go test -tags rrcperf -run TestRRCPerf -v -timeout 60m ./internal/git/
//
// RRC_PERF_OUT=<file> writes the results as JSON as well. RRC_PERF_ONLY=<substring> runs only matching scenarios.
package git_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// ---------------------------------------------------------------------------------------------
// Remote: git http-backend over net/http/cgi, with request/byte counters and optional latency.
// ---------------------------------------------------------------------------------------------

type countingRemote struct {
	root     string
	srv      *httptest.Server
	requests atomic.Int64
	bytesIn  atomic.Int64 // request bodies (client -> server: pushes, wants)
	bytesOut atomic.Int64 // response bodies (server -> client: packs, advertisements)
	rtt      atomic.Int64 // added latency per request, ns
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n.Add(int64(n))
	return n, err
}

type countingReader struct {
	io.ReadCloser
	n *atomic.Int64
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n.Add(int64(n))
	return n, err
}

func newCountingRemote(t *testing.T) *countingRemote {
	t.Helper()
	root := t.TempDir()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=perf", // lets http-backend accept receive-pack
		},
	}
	r := &countingRemote{root: root}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		if d := r.rtt.Load(); d > 0 {
			time.Sleep(time.Duration(d))
		}
		req.Body = countingReader{ReadCloser: req.Body, n: &r.bytesIn}
		backend.ServeHTTP(countingWriter{ResponseWriter: w, n: &r.bytesOut}, req)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

type remoteCounters struct{ requests, bytesIn, bytesOut int64 }

func (r *countingRemote) snapshot() remoteCounters {
	return remoteCounters{r.requests.Load(), r.bytesIn.Load(), r.bytesOut.Load()}
}

func (a remoteCounters) sub(b remoteCounters) remoteCounters {
	return remoteCounters{a.requests - b.requests, a.bytesIn - b.bytesIn, a.bytesOut - b.bytesOut}
}

// perfGitProvider implements scms.GitOperationsProvider for the local http remote.
type perfGitProvider struct{ url string }

func (p perfGitProvider) GetGitHttpsRepoUrl(v1alpha1.GitRepository) string { return p.url }
func (perfGitProvider) GetUser(context.Context) (string, error)            { return "perf", nil }
func (perfGitProvider) GetToken(context.Context) (string, error)           { return "perf", nil }

// ---------------------------------------------------------------------------------------------
// Synthetic repository
// ---------------------------------------------------------------------------------------------

type repoShape struct {
	depth      int    // promotions on each environment's active branch before the rollback
	width      int    // other apps' directories on the branch (tree width); 0 for a dedicated branch
	interleave int    // other apps' commits after each promotion (shared branch traffic below the rollback)
	onTop      int    // other apps' commits on top of the rollback (shared branch traffic above it)
	notes      int    // extra notes in each notes ref (hydrator + promoter.history), besides the per-promotion ones
	activePath string // "" (dedicated branch) or "apps/app0" (shared branch)
	kind       string // marked | unmarked | released | none
	envs       int    // environment branches in the repo
	fileKB     int    // size of each manifest, KiB
}

type builtRepo struct {
	url          string
	bare         string
	branches     []string
	restoreShas  []string // per env; "" when kind == none
	targetShas   []string
	historyNotes string // refs/notes/promoter.history as built, to reset between iterations
}

func gitRun(t testing.TB, dir string, stdin io.Reader, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

func pad(kb int, seed string) string {
	if kb <= 0 {
		return ""
	}
	line := "# " + seed + " " + strings.Repeat("x", 60) + "\n"
	var b strings.Builder
	for b.Len() < kb*1024 {
		b.WriteString(line)
	}
	return b.String()
}

type fiWriter struct {
	w    *bufio.Writer
	ts   int64
	mark int
}

func (f *fiWriter) data(s string) {
	fmt.Fprintf(f.w, "data %d\n%s\n", len(s), s)
}

func (f *fiWriter) nextMark() int { f.mark++; return f.mark }

func (f *fiWriter) commitHeader(ref string, mark int, msg string) {
	f.ts++
	fmt.Fprintf(f.w, "commit %s\nmark :%d\ncommitter Perf <perf@example.com> %d +0000\n", ref, mark, f.ts)
	f.data(msg)
}

func (f *fiWriter) file(path, content string) {
	fmt.Fprintf(f.w, "M 100644 inline %s\n", path)
	f.data(content)
}

func drySha(env, i int) string {
	return fmt.Sprintf("%08x%032x", env+1, i+1)
}

func appFiles(f *fiWriter, env, version, kb int) {
	f.file("apps/app0/hydrator.metadata", fmt.Sprintf(`{"drySha":"%s","author":"perf","subject":"version %d"}`, drySha(env, version), version))
	f.file("apps/app0/manifest.yaml", fmt.Sprintf("env: %d\nversion: %d\n", env, version)+pad(kb, fmt.Sprintf("app0-%d-%d", env, version)))
}

func readMarks(t testing.TB, path string) map[int]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	marks := map[int]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(parts[0], ":"))
		marks[n] = parts[1]
	}
	return marks
}

func buildRepo(t testing.TB, remote *countingRemote, name string, s repoShape) builtRepo {
	t.Helper()
	bare := filepath.Join(remote.root, name+".git")
	gitRun(t, "", nil, "init", "--bare", "-q", bare)
	for _, kv := range [][2]string{
		{"uploadpack.allowFilter", "true"},
		{"uploadpack.allowAnySHA1InWant", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"http.receivepack", "true"},
		{"protocol.version", "2"},
	} {
		gitRun(t, bare, nil, "config", kv[0], kv[1])
	}
	envs := max(s.envs, 1)
	branches := make([]string, envs)
	for e := range envs {
		branches[e] = fmt.Sprintf("environment/env-%d", e)
	}

	// Phase 1: every environment's promotion history, other apps' traffic, and the notes.
	marksFile := filepath.Join(t.TempDir(), "marks")
	var buf bytes.Buffer
	f := &fiWriter{w: bufio.NewWriter(&buf), ts: 1_700_000_000}
	promoMarks := make([][]int, envs)
	var allPromo []int
	for e := range envs {
		ref := "refs/heads/" + branches[e]
		prev := 0
		for i := range s.depth {
			m := f.nextMark()
			f.commitHeader(ref, m, fmt.Sprintf("Promote %s\n\nPull-request-id: %d\nSha-dry-active: %s\n", drySha(e, i), i+1, drySha(e, i)))
			if prev != 0 {
				fmt.Fprintf(f.w, "from :%d\n", prev)
			}
			if i == 0 {
				for k := 1; k <= s.width; k++ {
					f.file(fmt.Sprintf("apps/app%d/manifest.yaml", k), fmt.Sprintf("app: %d\nversion: 0\n", k)+pad(s.fileKB, fmt.Sprintf("app%d-0", k)))
				}
			}
			appFiles(f, e, i, s.fileKB)
			prev = m
			promoMarks[e] = append(promoMarks[e], m)
			allPromo = append(allPromo, m)
			for j := 0; j < s.interleave && s.width > 0; j++ {
				om := f.nextMark()
				app := 1 + (i*s.interleave+j)%s.width
				f.commitHeader(ref, om, fmt.Sprintf("Promote other app %d\n", app))
				fmt.Fprintf(f.w, "from :%d\n", prev)
				f.file(fmt.Sprintf("apps/app%d/manifest.yaml", app), fmt.Sprintf("app: %d\nversion: %d-%d\n", app, i, j)+pad(s.fileKB, fmt.Sprintf("app%d-%d-%d", app, i, j)))
				prev = om
			}
		}
	}
	// Extra noted objects so the notes refs reach the requested size.
	// fast-import only notes commits, so they are a chain of empty commits on a side ref (in a real
	// repository they are the hydrated commits of other environments and older promotions).
	var extra []int
	for i := range s.notes {
		m := f.nextMark()
		f.commitHeader("refs/perf/noted", m, fmt.Sprintf("noted commit %d\n", i))
		if i > 0 {
			fmt.Fprintf(f.w, "from :%d\n", extra[i-1])
		}
		extra = append(extra, m)
	}
	for _, ref := range []string{git.PromoterHistoryNotesRef, git.HydratorNotesRef} {
		f.commitHeader(ref, f.nextMark(), "notes")
		for i, m := range allPromo {
			fmt.Fprintf(f.w, "N inline :%d\n", m)
			if ref == git.PromoterHistoryNotesRef {
				f.data(fmt.Sprintf(`{"Pull-request-id":["%d"],"Pull-request-merge-time":["2024-01-01T00:00:00Z"]}`, i+1))
			} else {
				f.data(fmt.Sprintf(`{"drySha":"%040x"}`, i+1))
			}
		}
		for i, m := range extra {
			fmt.Fprintf(f.w, "N inline :%d\n", m)
			f.data(fmt.Sprintf(`{"Pull-request-id":["x%d"]}`, i))
		}
	}
	if err := f.w.Flush(); err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, &buf, "fast-import", "--quiet", "--export-marks="+marksFile)
	marks := readMarks(t, marksFile)

	out := builtRepo{url: remote.srv.URL + "/" + name + ".git", bare: bare, branches: branches,
		restoreShas: make([]string, envs), targetShas: make([]string, envs)}

	// Phase 2: the rollback in force on each environment, other apps on top, and its note.
	if s.kind != "none" && s.depth >= 2 {
		buf.Reset()
		f.w = bufio.NewWriter(&buf)
		f.mark = 0
		restoreMarks := make([]int, envs)
		for e := range envs {
			ref := "refs/heads/" + branches[e]
			tip := gitRun(t, bare, nil, "rev-parse", ref)
			target := marks[promoMarks[e][s.depth-2]]
			out.targetShas[e] = target
			msg := fmt.Sprintf("Revert to version %d\n", s.depth-2)
			if s.kind == "marked" || s.kind == "released" {
				msg = fmt.Sprintf("Restore apps/app0 to %s\n\n%s: %s\n", target, constants.TrailerRestoredFrom, target)
			}
			m := f.nextMark()
			restoreMarks[e] = m
			f.commitHeader(ref, m, msg)
			fmt.Fprintf(f.w, "from %s\n", tip)
			appFiles(f, e, s.depth-2, s.fileKB)
			prev := m
			for j := 0; j < s.onTop && s.width > 0; j++ {
				om := f.nextMark()
				app := 1 + j%s.width
				f.commitHeader(ref, om, fmt.Sprintf("Promote other app %d on top\n", app))
				fmt.Fprintf(f.w, "from :%d\n", prev)
				f.file(fmt.Sprintf("apps/app%d/manifest.yaml", app), fmt.Sprintf("app: %d\nversion: top-%d\n", app, j)+pad(s.fileKB, fmt.Sprintf("app%d-top-%d", app, j)))
				prev = om
			}
		}
		if s.kind == "marked" || s.kind == "released" {
			notesTip := gitRun(t, bare, nil, "rev-parse", git.PromoterHistoryNotesRef)
			f.commitHeader(git.PromoterHistoryNotesRef, f.nextMark(), "restore notes")
			fmt.Fprintf(f.w, "from %s\n", notesTip)
			for e := range envs {
				payload := map[string][]string{
					constants.TrailerRestoredFrom:  {out.targetShas[e]},
					constants.TrailerPullRequestID: {strconv.Itoa(s.depth - 1)},
				}
				if s.kind == "released" {
					payload[constants.TrailerRestoreUnblockedAt] = []string{"2024-01-02T00:00:00Z"}
				}
				b, _ := json.Marshal(payload)
				fmt.Fprintf(f.w, "N inline :%d\n", restoreMarks[e])
				f.data(string(b))
			}
		}
		if err := f.w.Flush(); err != nil {
			t.Fatal(err)
		}
		marks2File := filepath.Join(t.TempDir(), "marks2")
		gitRun(t, bare, &buf, "fast-import", "--quiet", "--export-marks="+marks2File)
		marks2 := readMarks(t, marks2File)
		for e := range envs {
			out.restoreShas[e] = marks2[restoreMarks[e]]
		}
	}
	gitRun(t, bare, nil, "gc", "-q", "--aggressive", "--prune=now")
	out.historyNotes = gitRun(t, bare, nil, "rev-parse", git.PromoterHistoryNotesRef)
	return out
}

// resetNotes puts refs/notes/promoter.history back to the state buildRepo left it in, so every
// iteration releases the same held rollback.
func (b builtRepo) resetNotes(t testing.TB) {
	t.Helper()
	gitRun(t, b.bare, nil, "update-ref", git.PromoterHistoryNotesRef, b.historyNotes)
}

// ---------------------------------------------------------------------------------------------
// The RRC flow, mirroring ReleaseRestoredCommitReconciler.release.
// ---------------------------------------------------------------------------------------------

type phase struct {
	name string
	d    time.Duration
	rc   remoteCounters
}

type flowResult struct {
	outcome    string // released | already-released | nothing | error
	err        error
	phases     []phase
	total      time.Duration
	totalRC    remoteCounters
	cloneBytes int64
	retries    int // rejected notes pushes retried inside SetHistoryNotes
}

var flowSeq atomic.Int64

func perfGitRepo() *v1alpha1.GitRepository {
	return &v1alpha1.GitRepository{Name: "perf", Namespace: "default",
		Spec: v1alpha1.GitRepositorySpec{
			Fake:           &v1alpha1.FakeRepo{Owner: "perf", Name: "perf"},
			ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "perf"},
		}}
}

func dirSize(path string) int64 {
	var n int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			n += info.Size()
		}
		return nil
	})
	return n
}

func runRRCFlow(ctx context.Context, remote *countingRemote, repo builtRepo, env int, activePath string) flowResult {
	var res flowResult
	var retries atomic.Int64
	logger := funcr.New(func(_, args string) {
		if strings.Contains(args, "push rejected, retrying") {
			retries.Add(1)
		}
	}, funcr.Options{Verbosity: 4})
	ctx = log.IntoContext(ctx, logr.Logger(logger))

	ops := git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: repo.url}, perfIdentity("ReleaseRestoredCommit", flowSeq.Add(1)))
	branch := repo.branches[env]

	start := time.Now()
	startRC := remote.snapshot()
	step := func(name string, fn func() error) error {
		t0 := time.Now()
		rc0 := remote.snapshot()
		err := fn()
		res.phases = append(res.phases, phase{name: name, d: time.Since(t0), rc: remote.snapshot().sub(rc0)})
		return err
	}
	finish := func() flowResult {
		_ = step("cleanup", func() error { return perfRelease(ctx, ops) })
		res.total = time.Since(start)
		res.totalRC = remote.snapshot().sub(startRC)
		res.retries = int(retries.Load())
		return res
	}
	fail := func(err error) flowResult {
		res.outcome, res.err = "error", err
		if perfIsBusy(err) {
			res.outcome = "busy-requeue"
		}
		return finish()
	}

	if err := step("clone", func() error { return ops.CloneRepo(ctx) }); err != nil {
		return fail(err)
	}
	if err := step("fetchNotes", func() error { return ops.FetchNotes(ctx) }); err != nil {
		return fail(err)
	}
	var tip string
	if err := step("getBranchSha", func() (err error) { tip, err = ops.GetBranchSha(ctx, branch, ""); return }); err != nil {
		return fail(err)
	}
	var state git.RestoreBlock
	if err := step("restoreBlockState", func() (err error) {
		state, err = ops.RestoreBlockState(ctx, tip, branch, activePath, "")
		return
	}); err != nil {
		return fail(err)
	}
	switch {
	case !state.IsRestore:
		res.outcome = "nothing"
	case state.Unblocked:
		res.outcome = "already-released"
	default:
		var wrote bool
		if err := step("unblockRestore", func() (err error) {
			wrote, err = ops.UnblockRestore(ctx, state.RestoreSha, state.RestoredFrom, time.Now())
			return
		}); err != nil {
			return fail(err)
		}
		if !wrote {
			return fail(fmt.Errorf("rollback %s not marked and restored commit unknown", state.RestoreSha))
		}
		res.outcome = "released"
	}
	res.cloneBytes = dirSize(ops.ClonePath())
	return finish()
}

// ---------------------------------------------------------------------------------------------
// Git subprocess counting: a wrapper script that logs argv[1] and execs the real git.
// ---------------------------------------------------------------------------------------------

type gitCounter struct {
	log string
}

func installGitCounter(t *testing.T) *gitCounter {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "git")
	body := fmt.Sprintf("#!/bin/sh\necho \"$1\" >> %q\nexec %q \"$@\"\n", logPath, real)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := git.SetGitBinForPerf(script)
	t.Cleanup(func() { git.SetGitBinForPerf(prev) })
	return &gitCounter{log: logPath}
}

func (c *gitCounter) reset() { _ = os.Remove(c.log) }

func (c *gitCounter) counts() (int, map[string]int) {
	b, _ := os.ReadFile(c.log)
	m := map[string]int{}
	total := 0
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		m[l]++
		total++
	}
	return total, m
}

// ---------------------------------------------------------------------------------------------
// Scenarios and reporting
// ---------------------------------------------------------------------------------------------

type scenario struct {
	group       string
	name        string
	shape       repoShape
	iters       int
	warm        bool // keep process caches between iterations (a ChangeTransferPolicy in the same process already walked this tip)
	rttMs       int
	concurrency int  // parallel RRCs; each on its own environment unless sameEnv
	sameEnv     bool // all parallel RRCs target environment 0
	writers     int  // background goroutines pushing unrelated history notes (ChangeTransferPolicies recording merges)
	extWriters  int  // writers outside this process (another replica, a person) pushing notes with plain git
	extEveryMs  int  // pause between an outside writer's pushes; 0 pushes back to back (stress)
	prewarm     bool // a ChangeTransferPolicy identity of the environment has fetched it just before (the normal case)
}

type stat struct {
	P50, P95, Max, Mean float64
}

func stats(xs []float64) stat {
	if len(xs) == 0 {
		return stat{}
	}
	s := slices.Clone(xs)
	sort.Float64s(s)
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	q := func(p float64) float64 {
		i := int(p*float64(len(s)-1) + 0.5)
		return s[i]
	}
	return stat{P50: q(0.5), P95: q(0.95), Max: s[len(s)-1], Mean: sum / float64(len(s))}
}

type scenarioResult struct {
	Group       string             `json:"group"`
	Name        string             `json:"name"`
	Shape       map[string]any     `json:"shape"`
	Iters       int                `json:"iters"`
	Concurrency int                `json:"concurrency"`
	RTTms       int                `json:"rttMs"`
	Warm        bool               `json:"warm"`
	Outcomes    map[string]int     `json:"outcomes"`
	TotalMs     stat               `json:"totalMs"`
	PhaseMs     map[string]stat    `json:"phaseMs"`
	HTTPReqs    float64            `json:"httpRequestsMean"`
	KBDown      float64            `json:"kbDownMean"`
	KBUp        float64            `json:"kbUpMean"`
	CloneKB     float64            `json:"cloneKBMean"`
	GitCalls    int                `json:"gitSubprocesses"`
	GitByCmd    map[string]int     `json:"gitSubprocessesByCommand"`
	Retries     int                `json:"notesPushRetries"`
	Errors      []string           `json:"errors,omitempty"`
	WallMs      float64            `json:"wallMs,omitempty"`
	RepoInfo    map[string]float64 `json:"repo"`
	Attempts    map[string]int     `json:"attemptsUntilReleased,omitempty"`
	DoneMs      stat               `json:"timeUntilReleasedMs"`
	StampsLost  int                `json:"stampsLost"`
	Build       string             `json:"build"`
	Prewarm     bool               `json:"prewarm"`
	BusyRequeue int                `json:"busyRequeues"`
	doneMs      []float64
}

func repoInfo(t testing.TB, bare string) map[string]float64 {
	commits, _ := strconv.Atoi(gitRun(t, bare, nil, "rev-list", "--all", "--count"))
	notes := strings.Count(gitRun(t, bare, nil, "notes", "--ref="+git.PromoterHistoryNotesRef, "list"), "\n") + 1
	return map[string]float64{"commits": float64(commits), "historyNotes": float64(notes), "packKB": float64(dirSize(filepath.Join(bare, "objects"))) / 1024}
}

func runScenario(t *testing.T, sc scenario, counter *gitCounter) scenarioResult {
	remote := newCountingRemote(t)
	repo := buildRepo(t, remote, "perf", sc.shape)
	remote.rtt.Store(int64(time.Duration(sc.rttMs) * time.Millisecond))
	res := scenarioResult{
		Group: sc.group, Name: sc.name, Iters: sc.iters, Concurrency: max(sc.concurrency, 1), RTTms: sc.rttMs, Warm: sc.warm,
		Outcomes: map[string]int{}, PhaseMs: map[string]stat{}, Attempts: map[string]int{},
		Shape: map[string]any{"depth": sc.shape.depth, "width": sc.shape.width, "interleave": sc.shape.interleave,
			"onTop": sc.shape.onTop, "extraNotes": sc.shape.notes, "activePath": sc.shape.activePath, "kind": sc.shape.kind,
			"envs": max(sc.shape.envs, 1), "fileKB": sc.shape.fileKB, "writers": sc.writers, "sameEnv": sc.sameEnv},
		RepoInfo: repoInfo(t, repo.bare), Build: perfBuild, Prewarm: sc.prewarm,
	}
	ctps := map[int]*git.EnvironmentOperations{}
	// prepare puts the process in the state the scenario names before a timed flow: either a policy
	// of each environment has just fetched it (prewarm), or nothing has (cold: no clone, empty caches).
	prepare := func(envs ...int) {
		if !sc.prewarm {
			perfDropSharedClones(git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: repo.url}, perfIdentity("Probe", 0)))
			git.ResetProcessCachesForPerf()
			return
		}
		for _, env := range envs {
			ops := ctps[env]
			if ops == nil {
				ops = git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: repo.url}, perfIdentity("ChangeTransferPolicy", int64(1000+env)))
				ctps[env] = ops
			}
			prewarmCTP(t, ops, repo, env, sc.shape.activePath)
		}
	}
	ctx := t.Context()

	var totals []float64
	phaseMs := map[string][]float64{}
	var reqs, down, up, clone []float64
	record := func(r flowResult) {
		res.Outcomes[r.outcome]++
		if r.err != nil && len(res.Errors) < 5 {
			res.Errors = append(res.Errors, r.err.Error())
		}
		totals = append(totals, float64(r.total.Microseconds())/1000)
		for _, p := range r.phases {
			phaseMs[p.name] = append(phaseMs[p.name], float64(p.d.Microseconds())/1000)
		}
		reqs = append(reqs, float64(r.totalRC.requests))
		down = append(down, float64(r.totalRC.bytesOut)/1024)
		up = append(up, float64(r.totalRC.bytesIn)/1024)
		clone = append(clone, float64(r.cloneBytes)/1024)
		res.Retries += r.retries
	}

	conc := max(sc.concurrency, 1)
	if conc == 1 {
		// One untimed warm-up so the OS page cache and http-backend binary are hot.
		prepare(0)
		_ = runRRCFlow(ctx, remote, repo, 0, sc.shape.activePath)
		repo.resetNotes(t)
		for i := range sc.iters {
			if !sc.warm {
				prepare(0)
			}
			if counter != nil && i == sc.iters-1 {
				counter.reset()
			}
			r := runRRCFlow(ctx, remote, repo, 0, sc.shape.activePath)
			if counter != nil && i == sc.iters-1 {
				res.GitCalls, res.GitByCmd = counter.counts()
			}
			record(r)
			repo.resetNotes(t)
		}
	} else {
		var wall []float64
		for range sc.iters {
			var envs []int
			for k := range conc {
				envs = append(envs, k%len(repo.branches))
			}
			prepare(envs...)
			stop := make(chan struct{})
			var wwg sync.WaitGroup
			for w := range sc.writers {
				wwg.Add(1)
				go func() {
					defer wwg.Done()
					backgroundNoteWriter(ctx, remote, repo, w, stop)
				}()
			}
			for w := range sc.extWriters {
				wwg.Add(1)
				go func() {
					defer wwg.Done()
					externalNoteWriter(t, repo, w, stop, time.Duration(sc.extEveryMs)*time.Millisecond)
				}()
			}
			results := make([]flowResult, conc)
			envOf := make([]int, conc)
			attempts := make([]int, conc)
			doneMs := make([]float64, conc)
			busy := make([]int, conc)
			var wg sync.WaitGroup
			t0 := time.Now()
			for k := range conc {
				wg.Add(1)
				go func() {
					defer wg.Done()
					env := k % len(repo.branches)
					if sc.sameEnv {
						env = 0
					}
					envOf[k] = env
					// The first attempt's numbers go into the per-reconcile stats. Failed attempts are then
					// retried the way the default releaseRestoredCommit rate limiter would: 1s apart for
					// maxFastAttempts=3, after which the next retry is 5 minutes out (not simulated).
					results[k] = runRRCFlow(ctx, remote, repo, env, sc.shape.activePath)
					attempts[k] = 1
					last := results[k]
					for last.err != nil && attempts[k] <= 3 {
						if perfIsBusy(last.err) && busy[k] < 30 {
							// A note write that waited too long: the controllers requeue after 1–2 s
							// without an error, so it does not count toward maxFastAttempts.
							busy[k]++
							time.Sleep(time.Second + time.Duration(rand.Int64N(int64(time.Second))))
							last = runRRCFlow(ctx, remote, repo, env, sc.shape.activePath)
							continue
						}
						time.Sleep(time.Second)
						last = runRRCFlow(ctx, remote, repo, env, sc.shape.activePath)
						attempts[k]++
					}
					if last.err == nil {
						doneMs[k] = float64(time.Since(t0).Microseconds()) / 1000
					}
				}()
			}
			wg.Wait()
			wall = append(wall, float64(time.Since(t0).Microseconds())/1000)
			close(stop)
			wwg.Wait()
			for k, r := range results {
				record(r)
				res.BusyRequeue += busy[k]
				res.Attempts[strconv.Itoa(attempts[k])+map[bool]string{true: "", false: "+slow(5m)"}[doneMs[k] > 0]]++
				if doneMs[k] > 0 {
					res.doneMs = append(res.doneMs, doneMs[k])
				}
			}
			verifyStamped(t, repo, envOf, doneMs, &res)
			repo.resetNotes(t)
		}
		res.WallMs = stats(wall).P50
		res.DoneMs = stats(res.doneMs)
	}

	res.TotalMs = stats(totals)
	for k, v := range phaseMs {
		res.PhaseMs[k] = stats(v)
	}
	res.HTTPReqs = stats(reqs).Mean
	res.KBDown = stats(down).Mean
	res.KBUp = stats(up).Mean
	res.CloneKB = stats(clone).Mean
	return res
}

// verifyStamped checks that every environment whose RRC finished carries the stamp on its rollback:
// a notes push that lost a race must not have dropped another RRC's stamp.
func verifyStamped(t *testing.T, repo builtRepo, envOf []int, doneMs []float64, res *scenarioResult) {
	t.Helper()
	seen := map[int]bool{}
	for k, env := range envOf {
		if doneMs[k] == 0 || seen[env] || repo.restoreShas[env] == "" {
			continue
		}
		seen[env] = true
		cmd := exec.Command("git", "notes", "--ref="+git.PromoterHistoryNotesRef, "show", repo.restoreShas[env])
		cmd.Dir = repo.bare
		out, err := cmd.Output()
		if err != nil || !strings.Contains(string(out), constants.TrailerRestoreUnblockedAt) {
			res.StampsLost++
		}
	}
}

// backgroundNoteWriter emulates ChangeTransferPolicies recording merge notes on the same notes ref
// while RRCs run: fetch, add a note to a fresh blob, push, repeat.
func backgroundNoteWriter(ctx context.Context, remote *countingRemote, repo builtRepo, id int, stop <-chan struct{}) {
	ops := git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: repo.url}, perfIdentity("ChangeTransferPolicyHistory", flowSeq.Add(1)))
	if err := ops.CloneRepo(ctx); err != nil {
		return
	}
	defer func() { _ = perfRelease(context.WithoutCancel(ctx), ops) }()
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		default:
		}
		obj := strings.TrimSpace(mustOutput(ops.ClonePath(), strings.NewReader(fmt.Sprintf("writer %d %d %d", id, i, time.Now().UnixNano())), "hash-object", "-w", "--stdin"))
		_ = ops.SetHistoryNote(ctx, obj, map[string][]string{constants.TrailerPullRequestID: {strconv.Itoa(i)}})
	}
}

func mustOutput(dir string, stdin io.Reader, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	out, _ := cmd.Output()
	return string(out)
}

func TestRRCPerf(t *testing.T) {
	base := repoShape{depth: 200, kind: "marked", envs: 1, fileKB: 2}
	shared := repoShape{depth: 200, width: 20, interleave: 2, onTop: 0, kind: "marked", activePath: "apps/app0", envs: 1, fileKB: 2}
	with := func(s repoShape, f func(*repoShape)) repoShape { f(&s); return s }

	scenarios := []scenario{
		// Baseline: dedicated branch, 200 promotions, marked restore at the tip.
		{group: "baseline", name: "dedicated/depth=200/cold", shape: base, iters: 15},
		{group: "baseline", name: "dedicated/depth=200/warm", shape: base, iters: 15, warm: true},

		// History depth on the active branch (full first-parent history is fetched into a fresh clone).
		{group: "depth", name: "depth=50", shape: with(base, func(s *repoShape) { s.depth = 50 }), iters: 10},
		{group: "depth", name: "depth=1000", shape: with(base, func(s *repoShape) { s.depth = 1000 }), iters: 10},
		{group: "depth", name: "depth=5000", shape: with(base, func(s *repoShape) { s.depth = 5000 }), iters: 8},
		{group: "depth", name: "depth=20000", shape: with(base, func(s *repoShape) { s.depth = 20000 }), iters: 5},

		// Notes volume: both notes refs are fetched in full, and SetHistoryNotes re-fetches promoter.history.
		{group: "notes", name: "extraNotes=0", shape: base, iters: 10},
		{group: "notes", name: "extraNotes=5000", shape: with(base, func(s *repoShape) { s.notes = 5000 }), iters: 10},
		{group: "notes", name: "extraNotes=50000", shape: with(base, func(s *repoShape) { s.notes = 50000 }), iters: 5},

		// Shared active branch (activePath set): other apps' commits below and above the rollback.
		{group: "shared", name: "shared/onTop=0", shape: shared, iters: 10},
		{group: "shared", name: "shared/onTop=10", shape: with(shared, func(s *repoShape) { s.onTop = 10 }), iters: 10},
		{group: "shared", name: "shared/onTop=200", shape: with(shared, func(s *repoShape) { s.onTop = 200 }), iters: 10},
		{group: "shared", name: "shared/onTop=2000", shape: with(shared, func(s *repoShape) { s.onTop = 2000 }), iters: 5},
		{group: "shared", name: "shared/width=200,interleave=10,onTop=200", shape: with(shared, func(s *repoShape) { s.width = 200; s.interleave = 10; s.onTop = 200 }), iters: 5},

		// Outcome paths.
		{group: "outcome", name: "marked (stamp)", shape: base, iters: 10},
		{group: "outcome", name: "unmarked git revert (full restore note + stamp, X2)", shape: with(base, func(s *repoShape) { s.kind = "unmarked" }), iters: 10},
		{group: "outcome", name: "already released (no write)", shape: with(base, func(s *repoShape) { s.kind = "released" }), iters: 10},
		{group: "outcome", name: "nothing in force (no write)", shape: with(base, func(s *repoShape) { s.kind = "none" }), iters: 10},

		// Blob sizes: manifests are never read except hydrator.metadata (lazy blob fetch).
		{group: "blobs", name: "fileKB=64", shape: with(base, func(s *repoShape) { s.fileKB = 64 }), iters: 10},

		// Network latency per HTTP request (emulates a hosted SCM).
		{group: "latency", name: "rtt=0ms", shape: base, iters: 10},
		{group: "latency", name: "rtt=25ms", shape: base, iters: 10, rttMs: 25},
		{group: "latency", name: "rtt=100ms", shape: base, iters: 5, rttMs: 100},

		// Concurrency: many RRCs at once on different environments of one repo, all pushing the
		// same notes ref (default maxConcurrentReconciles is 10).
		{group: "concurrency", name: "parallel=1", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 3, concurrency: 1},
		{group: "concurrency", name: "parallel=2", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 5, concurrency: 2},
		{group: "concurrency", name: "parallel=5", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 5, concurrency: 5},
		{group: "concurrency", name: "parallel=10", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 5, concurrency: 10},
		{group: "concurrency", name: "parallel=10,rtt=25ms", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 3, concurrency: 10, rttMs: 25},
		{group: "concurrency", name: "parallel=10 + 4 background note writers", shape: with(base, func(s *repoShape) { s.envs = 10 }), iters: 3, concurrency: 10, writers: 4},
		{group: "concurrency", name: "parallel=5 same environment (duplicate RRCs)", shape: base, iters: 5, concurrency: 5, sameEnv: true},
	}

	only := os.Getenv("RRC_PERF_ONLY")
	var counter *gitCounter
	if os.Getenv("RRC_PERF_COUNT_GIT") != "0" {
		counter = installGitCounter(t)
	}
	var results []scenarioResult
	for _, sc := range scenarios {
		full := sc.group + "/" + sc.name
		if only != "" && !strings.Contains(full, only) {
			continue
		}
		t.Run(full, func(t *testing.T) {
			// The counting wrapper adds a shell exec per git call; only count on single-flow runs,
			// and compare timings within a run, never across counted vs uncounted runs.
			var c *gitCounter
			if max(sc.concurrency, 1) == 1 {
				c = counter
			}
			r := runScenario(t, sc, c)
			results = append(results, r)
			phases := []string{"clone", "fetchNotes", "getBranchSha", "restoreBlockState", "unblockRestore", "cleanup"}
			var ps []string
			for _, p := range phases {
				if s, ok := r.PhaseMs[p]; ok {
					ps = append(ps, fmt.Sprintf("%s=%.1f", p, s.P50))
				}
			}
			t.Logf("%-70s total p50=%7.1fms p95=%7.1fms | %s | http=%.0f down=%.0fKB up=%.1fKB clone=%.0fKB git=%d retries=%d outcomes=%v wall=%.0fms attempts=%v released p50=%.0fms max=%.0fms lost=%d busy=%d errs=%.200v",
				full, r.TotalMs.P50, r.TotalMs.P95, strings.Join(ps, " "), r.HTTPReqs, r.KBDown, r.KBUp, r.CloneKB, r.GitCalls, r.Retries, r.Outcomes, r.WallMs, r.Attempts, r.DoneMs.P50, r.DoneMs.Max, r.StampsLost, r.BusyRequeue, r.Errors)
		})
	}
	if out := os.Getenv("RRC_PERF_OUT"); out != "" {
		b, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// prewarmCTP does what a ChangeTransferPolicy reconcile of the environment does before an RRC arrives:
// fetch the notes and the active branch, and work out the restore state. Untimed.
func prewarmCTP(t *testing.T, ops *git.EnvironmentOperations, repo builtRepo, env int, activePath string) {
	t.Helper()
	ctx := t.Context()
	if err := ops.CloneRepo(ctx); err != nil {
		t.Fatalf("prewarm clone: %v", err)
	}
	if err := ops.FetchNotes(ctx); err != nil {
		t.Fatalf("prewarm notes: %v", err)
	}
	tip, err := ops.GetBranchSha(ctx, repo.branches[env], "")
	if err != nil {
		t.Fatalf("prewarm branch: %v", err)
	}
	if _, err := ops.RestoreBlockState(ctx, tip, repo.branches[env], activePath, ""); err != nil {
		t.Fatalf("prewarm restore state: %v", err)
	}
}

// externalNoteWriter pushes notes from outside the process (another controller replica, or a person
// with git): its own plain clone, fetch, notes add, push, in a loop. No batching applies to it.
func externalNoteWriter(t *testing.T, repo builtRepo, id int, stop <-chan struct{}, every time.Duration) {
	dir, err := os.MkdirTemp("", "perf-ext-*")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		return cmd.Run()
	}
	if run("init", "-q", "--bare") != nil || run("config", "remote.origin.url", repo.url) != nil {
		return
	}
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		default:
		}
		_ = run("fetch", "-q", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		obj := strings.TrimSpace(mustOutput(dir, strings.NewReader(fmt.Sprintf("ext %d %d %d", id, i, time.Now().UnixNano())), "hash-object", "-w", "--stdin"))
		_ = run("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", "{}", obj)
		_ = run("push", "-q", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		if every > 0 {
			select {
			case <-stop:
				return
			case <-time.After(every):
			}
		}
	}
}

// TestRRCPerfCompare is the scenario set run on both builds (see the rrc_perf_adapter_*_test.go files):
//
//	go test -tags rrcperf        -run TestRRCPerfCompare ./internal/git/   # RRC branch as is
//	go test -tags 'rrcperf combo' -run TestRRCPerfCompare ./internal/git/   # merged with #2513
func TestRRCPerfCompare(t *testing.T) {
	base := repoShape{depth: 200, kind: "marked", envs: 1, fileKB: 2}
	shared := repoShape{depth: 200, width: 20, interleave: 2, onTop: 200, kind: "marked", activePath: "apps/app0", envs: 1, fileKB: 2}
	with := func(s repoShape, f func(*repoShape)) repoShape { f(&s); return s }
	ten := with(base, func(s *repoShape) { s.envs = 10 })

	scenarios := []scenario{
		{group: "single", name: "depth=200 cold", shape: base, iters: 12},
		{group: "single", name: "depth=200 warm", shape: base, iters: 12, prewarm: true},
		{group: "single", name: "depth=5000 cold", shape: with(base, func(s *repoShape) { s.depth = 5000 }), iters: 6},
		{group: "single", name: "depth=5000 warm", shape: with(base, func(s *repoShape) { s.depth = 5000 }), iters: 6, prewarm: true},
		{group: "single", name: "depth=20000 cold", shape: with(base, func(s *repoShape) { s.depth = 20000 }), iters: 4},
		{group: "single", name: "depth=20000 warm", shape: with(base, func(s *repoShape) { s.depth = 20000 }), iters: 4, prewarm: true},
		{group: "single", name: "notes=50000 warm", shape: with(base, func(s *repoShape) { s.notes = 50000 }), iters: 4, prewarm: true},
		{group: "single", name: "shared onTop=200 warm", shape: shared, iters: 8, prewarm: true},
		{group: "single", name: "unmarked revert warm", shape: with(base, func(s *repoShape) { s.kind = "unmarked" }), iters: 8, prewarm: true},
		{group: "single", name: "nothing in force warm", shape: with(base, func(s *repoShape) { s.kind = "none" }), iters: 8, prewarm: true},
		{group: "single", name: "rtt=25ms warm", shape: base, iters: 6, rttMs: 25, prewarm: true},
		{group: "single", name: "rtt=100ms warm", shape: base, iters: 4, rttMs: 100, prewarm: true},

		{group: "concurrency", name: "parallel=5 warm", shape: ten, iters: 4, concurrency: 5, prewarm: true},
		{group: "concurrency", name: "parallel=10 warm", shape: ten, iters: 4, concurrency: 10, prewarm: true},
		{group: "concurrency", name: "parallel=10 cold", shape: ten, iters: 3, concurrency: 10},
		{group: "concurrency", name: "parallel=10 rtt=25ms warm", shape: ten, iters: 3, concurrency: 10, rttMs: 25, prewarm: true},
		{group: "concurrency", name: "parallel=10 + 4 in-process note writers warm", shape: ten, iters: 3, concurrency: 10, writers: 4, prewarm: true},
		{group: "concurrency", name: "parallel=10 + 2 out-of-process note writers warm", shape: ten, iters: 3, concurrency: 10, extWriters: 2, prewarm: true},
		{group: "concurrency", name: "parallel=10 + 2 out-of-process writers 1 push/s warm", shape: ten, iters: 4, concurrency: 10, extWriters: 2, extEveryMs: 1000, prewarm: true},
		{group: "concurrency", name: "parallel=10 + 4 out-of-process writers 1 push/s warm", shape: ten, iters: 4, concurrency: 10, extWriters: 4, extEveryMs: 1000, prewarm: true},
		{group: "concurrency", name: "parallel=5 same environment warm", shape: base, iters: 4, concurrency: 5, sameEnv: true, prewarm: true},
	}
	only := os.Getenv("RRC_PERF_ONLY")
	var results []scenarioResult
	for _, sc := range scenarios {
		full := sc.group + "/" + sc.name
		if only != "" && !strings.Contains(full, only) {
			continue
		}
		t.Run(full, func(t *testing.T) {
			r := runScenario(t, sc, nil)
			results = append(results, r)
			var ps []string
			for _, p := range []string{"clone", "fetchNotes", "getBranchSha", "restoreBlockState", "unblockRestore", "cleanup"} {
				if s, ok := r.PhaseMs[p]; ok {
					ps = append(ps, fmt.Sprintf("%s=%.1f", p, s.P50))
				}
			}
			t.Logf("[%s] %-55s total p50=%7.1fms p95=%7.1fms | %s | http=%.0f down=%.0fKB up=%.1fKB | retries=%d busy=%d outcomes=%v attempts=%v released p50=%.0fms max=%.0fms lost=%d",
				perfBuild, full, r.TotalMs.P50, r.TotalMs.P95, strings.Join(ps, " "), r.HTTPReqs, r.KBDown, r.KBUp, r.Retries, r.BusyRequeue, r.Outcomes, r.Attempts, r.DoneMs.P50, r.DoneMs.Max, r.StampsLost)
		})
	}
	if out := os.Getenv("RRC_PERF_OUT"); out != "" {
		b, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
