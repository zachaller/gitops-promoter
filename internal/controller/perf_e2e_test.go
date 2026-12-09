package controller

// End-to-end performance spec: the real controllers in this suite, against scmserver (or the fake
// provider), with K PromotionStrategies of three environments each sharing one monorepo. It measures
// how long the controllers take to bring every strategy up (cold start) and to promote one dry
// commit through every environment (rounds), and what git, SCM and reconcile work that took.
//
// It is skipped unless PROMOTER_PERF=1. hack/bench-shared-clone.sh (mode e2e) copies it into two
// versions of the repository and compares the results. Knobs:
//
//	PROMOTER_PERF=1          enable
//	PROMOTER_PERF_K          strategies per run, comma separated (default "5,20,50")
//	PROMOTER_PERF_ROUNDS     promotion rounds per run (default 3)
//	PROMOTER_PERF_OUT        file to append one JSON line per measurement to
//	PROMOTER_PERF_TIMEOUT    per-phase timeout (default 10m)
//	PROMOTER_PERF_PHASES     phases after cold start, comma separated: "rounds", "burst" (default "rounds")
//	PROMOTER_PERF_LATENCY    delay scmserver adds to every request, git included, e.g. "30ms" (default 0)
//	PROMOTER_PERF_BURST      dry commits pushed back to back in the burst phase (default 5)
//	PROMOTER_PERF_BURST_GAP  time between those pushes (default 2s)

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

var perfEnvNames = []string{"dev", "staging", "prod"}

var _ = Describe("Performance (end to end)", Label("perf"), Ordered, func() {
	BeforeAll(func(ctx SpecContext) {
		if os.Getenv("PROMOTER_PERF") != "1" {
			Skip("set PROMOTER_PERF=1 to run the end-to-end performance spec")
		}
		if path := os.Getenv("PROMOTER_PERF_ERRLOG"); path != "" {
			// Keep the controllers' error lines, which Ginkgo drops for passing specs.
			out, err := os.Create(path)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.TeeTo(perfErrorLines{out})
			DeferCleanup(func() {
				GinkgoWriter.ClearTeeWriters()
				_ = out.Close()
			})
		}
		if d := perfEnvDuration("PROMOTER_PERF_LATENCY", 0); d > 0 {
			Expect(scmTarget.isFake()).To(BeFalse(), "PROMOTER_PERF_LATENCY needs scmserver")
			all, err := scmTarget.admin.Behavior(ctx)
			Expect(err).NotTo(HaveOccurred())
			previous := all[scmTarget.provider]
			b := previous
			b.Latency = scmserver.D(d)
			Expect(scmTarget.admin.SetBehavior(ctx, scmTarget.provider, b)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(scmTarget.admin.SetBehavior(ctx, scmTarget.provider, previous)).To(Succeed())
			})
		}
	})

	for _, k := range perfEnvInts("PROMOTER_PERF_K", []int{5, 20, 50}) {
		It(fmt.Sprintf("promotes through %d strategies x 3 environments on one repository", k), func(ctx SpecContext) {
			runPerfScenario(ctx, k, perfEnvInt("PROMOTER_PERF_ROUNDS", 3))
		}, SpecTimeout(2*time.Hour))
	}
})

// perfErrorLines passes on only the writes that look like error log lines.
type perfErrorLines struct{ w *os.File }

func (p perfErrorLines) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "ERROR") || strings.Contains(string(b), "Reconciler error") {
		_, _ = p.w.Write(b)
	}
	return len(b), nil
}

// perfFixture is one monorepo with k PromotionStrategies on it.
type perfFixture struct {
	k          int
	stem       string
	gitRepo    *promoterv1alpha1.GitRepository
	strategies []*promoterv1alpha1.PromotionStrategy
	workDir    string
	defaultBr  string
}

func (f *perfFixture) branch(app, env int) string {
	return fmt.Sprintf("env/a%d-%s", app, perfEnvNames[env])
}

func (f *perfFixture) envCount() int { return f.k * len(perfEnvNames) }

func runPerfScenario(ctx context.Context, k, rounds int) {
	GinkgoHelper()
	timeout := perfEnvDuration("PROMOTER_PERF_TIMEOUT", 10*time.Minute)
	phases := strings.Split(perfEnvString("PROMOTER_PERF_PHASES", "rounds"), ",")

	f := newPerfFixture(ctx, k)

	By(fmt.Sprintf("cold start: creating %d strategies and waiting until every environment is reconciled", k))
	snap := takePerfSnapshot(f)
	perfMemReset()
	stopProf := perfProfStart(k, "cold-start")
	diag := perfDiagStart(f)
	start := time.Now()
	for _, ps := range f.strategies {
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, ps)
	}
	// The seed branches carry no hydrator.metadata, so a reconciled environment has hydrated SHAs but
	// no dry SHA yet.
	envTimes := f.waitForEnvs(ctx, start, timeout, func(env promoterv1alpha1.EnvironmentStatus) bool {
		return env.Active.Hydrated.Sha != "" && env.Proposed.Hydrated.Sha != ""
	})
	perfReport(f, "cold-start", 0, start, envTimes, snap)
	stopProf()
	diag.finish(ctx, f, "cold-start")

	seq := 0
	if slices.Contains(phases, "rounds") {
		for round := 1; round <= rounds; round++ {
			By(fmt.Sprintf("round %d: hydrating one dry commit into all %d environments", round, f.envCount()))
			seq++
			snap := takePerfSnapshot(f)
			perfMemReset()
			stopProf := perfProfStart(k, fmt.Sprintf("round%d", round))
			diag := perfDiagStart(f)
			drySha, pushed := f.hydrateAll(ctx, seq)
			envTimes := f.waitForEnvs(ctx, pushed, timeout, func(env promoterv1alpha1.EnvironmentStatus) bool {
				return env.Active.Dry.Sha == drySha
			})
			perfReport(f, "round", round, pushed, envTimes, snap)
			stopProf()
			diag.finish(ctx, f, "round")
		}
	}
	if slices.Contains(phases, "burst") {
		n := perfEnvInt("PROMOTER_PERF_BURST", 5)
		gap := perfEnvDuration("PROMOTER_PERF_BURST_GAP", 2*time.Second)
		By(fmt.Sprintf("burst: %d dry commits %s apart, each hydrated into all %d environments, without waiting", n, gap, f.envCount()))
		snap := takePerfSnapshot(f)
		perfMemReset()
		stopProf := perfProfStart(k, "burst")
		diag := perfDiagStart(f)
		var first, last time.Time
		var drySha string
		for i := range n {
			if i > 0 {
				time.Sleep(time.Until(last.Add(gap)))
			}
			seq++
			drySha, last = f.hydrateAll(ctx, seq)
			if i == 0 {
				first = last
			}
		}
		// Time from the first push; the last push is (n-1)*gap later, and its time is reported separately.
		envTimes := f.waitForEnvs(ctx, first, timeout, func(env promoterv1alpha1.EnvironmentStatus) bool {
			return env.Active.Dry.Sha == drySha
		})
		perfReport(f, "burst", n, first, envTimes, snap, perfExtra{"last_push_ms": float64(last.Sub(first).Microseconds()) / 1000})
		stopProf()
		diag.finish(ctx, f, "burst")
	}

	By("cleaning up")
	for _, ps := range f.strategies {
		_ = k8sClient.Delete(ctx, ps)
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{Name: ps.Name, Namespace: ps.Namespace})
	}
	// Let the deletes settle so the next run does not measure this one's teardown.
	time.Sleep(5 * time.Second)
}

func newPerfFixture(ctx context.Context, k int) *perfFixture {
	GinkgoHelper()
	stem := fmt.Sprintf("perf-k%d-%s", k, strings.ToLower(randomString(5)))
	grName := stem + "-gr"
	repo := scmTarget.newRepo(ctx, grName)

	secret := &v1.Secret{Name: stem + "-sec", Namespace: "default", Data: scmTarget.secretData(repo)}
	scmProvider := &promoterv1alpha1.ScmProvider{
		Name: stem + "-scm", Namespace: "default",
		Spec: scmTarget.scmProviderSpec(repo, secret.Name),
	}
	gitRepo := &promoterv1alpha1.GitRepository{
		Name: grName, Namespace: "default",
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind, Name: scmProvider.Name,
		}),
	}
	f := &perfFixture{k: k, stem: stem, gitRepo: gitRepo}
	f.seed(ctx)

	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, secret)
		_ = os.RemoveAll(f.workDir)
	})

	for app := range k {
		ps := &promoterv1alpha1.PromotionStrategy{
			Name: fmt.Sprintf("%s-a%d", stem, app), Namespace: "default",
			Spec: promoterv1alpha1.PromotionStrategySpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: grName},
			},
		}
		for env := range perfEnvNames {
			ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{Branch: f.branch(app, env)})
		}
		declareDependentsSuccessfulGate(ps)
		f.strategies = append(f.strategies, ps)
	}
	return f
}

// seed pushes the dry branch (two commits, the second with a real dry SHA in hydrator.metadata, as
// setupInitialTestGitRepoOnServer does) and, for every environment, an orphan -next branch with one
// empty commit and an active branch at the same commit. Everything goes out in one push.
func (f *perfFixture) seed(ctx context.Context) {
	GinkgoHelper()
	dir, err := os.MkdirTemp("", "perf-fixture-*")
	Expect(err).NotTo(HaveOccurred())
	f.workDir = dir
	perfGit(ctx, dir, nil, "", "clone", testGitRepoCloneURL(f.gitRepo), ".")
	perfGit(ctx, dir, nil, "", "config", "user.name", "testuser")
	perfGit(ctx, dir, nil, "", "config", "user.email", "testemail@test.com")
	Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), []byte(`{"drySHA": "n/a"}`), 0o644)).To(Succeed())
	perfGit(ctx, dir, nil, "", "add", "hydrator.metadata")
	perfGit(ctx, dir, nil, "", "commit", "-m", "init commit dry side n/a dry sha")
	f.defaultBr = strings.TrimSpace(perfGit(ctx, dir, nil, "", "rev-parse", "--abbrev-ref", "HEAD"))
	sha := strings.TrimSpace(perfGit(ctx, dir, nil, "", "rev-parse", "HEAD"))
	Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), []byte(fmt.Sprintf(`{"drySHA": %q}`, sha)), 0o644)).To(Succeed())
	perfGit(ctx, dir, nil, "", "add", "hydrator.metadata")
	perfGit(ctx, dir, nil, "", "commit", "-m", "second commit with real dry sha")

	emptyTree := strings.TrimSpace(perfGit(ctx, dir, nil, "", "mktree"))
	refspecs := []string{"HEAD:refs/heads/" + f.defaultBr}
	for app := range f.k {
		for env := range perfEnvNames {
			br := f.branch(app, env)
			c := strings.TrimSpace(perfGit(ctx, dir, nil, "", "commit-tree", emptyTree, "-m", "initial empty commit for "+br+"-next"))
			refspecs = append(refspecs, c+":refs/heads/"+br+"-next", c+":refs/heads/"+br)
		}
	}
	perfGit(ctx, dir, nil, "", append([]string{"push", "-q", "origin"}, refspecs...)...)
}

// hydrateAll makes one dry commit and hydrates it into every -next branch, with a hydrator note per
// hydrated commit, all in one push, as one hydrator run would. It returns the dry SHA and the time the
// push completed (scmserver sends the push webhooks after receive-pack, so the controllers can start
// only then).
func (f *perfFixture) hydrateAll(ctx context.Context, round int) (string, time.Time) {
	GinkgoHelper()
	dir := f.workDir
	for attempt := 1; ; attempt++ {
		perfGit(ctx, dir, nil, "", "fetch", "-q", "origin", "+refs/heads/*:refs/remotes/origin/*")
		// The notes ref does not exist until the first round pushes it.
		_, _ = perfGitErr(ctx, dir, nil, "", "fetch", "-q", "origin", "+"+git.HydratorNotesRef+":"+git.HydratorNotesRef)
		perfGit(ctx, dir, nil, "", "checkout", "-q", "-B", f.defaultBr, "origin/"+f.defaultBr)
		Expect(os.WriteFile(filepath.Join(dir, "manifests-fake.yaml"), []byte(fmt.Sprintf("{\"round\": %d, \"time\": %q}", round, time.Now().Format(time.RFC3339Nano))), 0o644)).To(Succeed())
		perfGit(ctx, dir, nil, "", "add", "manifests-fake.yaml")
		subject := fmt.Sprintf("perf round %d", round)
		perfGit(ctx, dir, nil, "", "commit", "-q", "-m", subject)
		drySha := strings.TrimSpace(perfGit(ctx, dir, nil, "", "rev-parse", "HEAD"))

		meta, err := json.MarshalIndent(git.HydratorMetadata{
			DrySha: drySha, Author: "testuser <testmail@test.com>", Date: metav1.Now(), Subject: subject,
		}, "", "\t")
		Expect(err).NotTo(HaveOccurred())
		metaBlob := strings.TrimSpace(perfGit(ctx, dir, nil, string(meta), "hash-object", "-w", "--stdin"))

		parents := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(perfGit(ctx, dir, nil, "", "for-each-ref", "--format=%(refname:strip=3) %(objectname)", "refs/remotes/origin/")), "\n") {
			if name, sha, ok := strings.Cut(line, " "); ok {
				parents[name] = sha
			}
		}

		refspecs := []string{"HEAD:refs/heads/" + f.defaultBr}
		for app := range f.k {
			for env := range perfEnvNames {
				br := f.branch(app, env) + "-next"
				manifest := strings.TrimSpace(perfGit(ctx, dir, nil, fmt.Sprintf("app: a%d\nenv: %s\nround: %d\n", app, perfEnvNames[env], round), "hash-object", "-w", "--stdin"))
				tree := strings.TrimSpace(perfGit(ctx, dir, nil,
					fmt.Sprintf("100644 blob %s\thydrator.metadata\n100644 blob %s\tmanifests-fake.yaml\n", metaBlob, manifest), "mktree"))
				parent, ok := parents[br]
				Expect(ok).To(BeTrue(), "branch %s missing on origin", br)
				c := strings.TrimSpace(perfGit(ctx, dir, nil, "", "commit-tree", tree, "-p", parent, "-m",
					"added pending commit from dry sha, "+drySha+" from environment "+f.branch(app, env)))
				perfGit(ctx, dir, nil, "", "notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", fmt.Sprintf(`{"drySha": %q}`, drySha), c)
				refspecs = append(refspecs, c+":refs/heads/"+br)
			}
		}
		refspecs = append(refspecs, git.HydratorNotesRef+":"+git.HydratorNotesRef)
		if _, err := perfGitErr(ctx, dir, nil, "", append([]string{"push", "-q", "origin"}, refspecs...)...); err != nil {
			// A controller moved a -next branch (merging active into proposed) between our fetch and
			// push. A hydrator would start over too.
			Expect(attempt).To(BeNumerically("<", 10), "hydration push kept being rejected: %v", err)
			continue
		}
		return drySha, time.Now()
	}
}

// waitForEnvs polls until done is true for every environment of every strategy, and returns, per
// environment, when that was first seen (relative to start).
func (f *perfFixture) waitForEnvs(ctx context.Context, start time.Time, timeout time.Duration, done func(promoterv1alpha1.EnvironmentStatus) bool) []time.Duration {
	GinkgoHelper()
	seen := map[string]time.Duration{}
	deadline := time.Now().Add(timeout)
	for {
		for _, want := range f.strategies {
			var ps promoterv1alpha1.PromotionStrategy
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: want.Namespace, Name: want.Name}, &ps); err != nil {
				continue
			}
			for _, env := range ps.Status.Environments {
				key := ps.Name + "/" + env.Branch
				if _, ok := seen[key]; !ok && done(env) {
					seen[key] = time.Since(start)
				}
			}
		}
		if len(seen) == f.envCount() {
			break
		}
		if time.Now().After(deadline) {
			f.dumpState(ctx)
			Fail(fmt.Sprintf("only %d of %d environments done after %s", len(seen), f.envCount(), timeout))
		}
		time.Sleep(100 * time.Millisecond)
	}
	out := make([]time.Duration, 0, len(seen))
	for _, d := range seen {
		out = append(out, d)
	}
	return out
}

// dumpState writes each strategy's and change transfer policy's status to the Ginkgo log, to debug
// a phase that did not finish.
func (f *perfFixture) dumpState(ctx context.Context) {
	var list promoterv1alpha1.ChangeTransferPolicyList
	_ = k8sClient.List(ctx, &list, client.InNamespace("default"))
	for _, ctp := range list.Items {
		if !strings.HasPrefix(ctp.Name, f.stem) && !strings.Contains(ctp.Spec.ActiveBranch, "env/a") {
			continue
		}
		b, _ := json.Marshal(map[string]any{"name": ctp.Name, "active": ctp.Status.Active, "proposed": ctp.Status.Proposed, "conditions": ctp.Status.Conditions})
		_, _ = fmt.Fprintf(GinkgoWriter, "CTP %s\n", b)
	}
	for _, want := range f.strategies {
		var ps promoterv1alpha1.PromotionStrategy
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: want.Namespace, Name: want.Name}, &ps); err != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "PS %s: %v\n", want.Name, err)
			continue
		}
		b, _ := json.Marshal(map[string]any{"name": ps.Name, "conditions": ps.Status.Conditions, "envs": len(ps.Status.Environments)})
		_, _ = fmt.Fprintf(GinkgoWriter, "PS %s\n", b)
	}
}

// ---------------------------------------------------------------------------------------------
// Measurement

type perfSnapshot struct {
	counters map[string]float64
	childCPU time.Duration
}

// perfCounters are the metric families summed into the report, keyed by output name. Each is a
// family name and the label values that select its series.
var perfCounters = []struct {
	out    string
	family string
	labels map[string]string
}{
	{"git_fetch", "git_operations_total", map[string]string{"operation": "fetch"}},
	{"git_fetch_notes", "git_operations_total", map[string]string{"operation": "fetch-notes"}},
	{"git_ls_remote", "git_operations_total", map[string]string{"operation": "ls-remote"}},
	{"git_push", "git_operations_total", map[string]string{"operation": "push"}},
	{"git_push_notes", "git_operations_total", map[string]string{"operation": "push-notes"}},
	{"git_clone", "git_operations_total", map[string]string{"operation": "clone"}},
	{"git_failures", "git_operations_total", map[string]string{"result": "failure"}},
	{"git_push_notes_failures", "git_operations_total", map[string]string{"operation": "push-notes", "result": "failure"}},
	{"git_fetch_failures", "git_operations_total", map[string]string{"operation": "fetch", "result": "failure"}},
	{"git_fetch_seconds", "git_operations_duration_seconds", map[string]string{"operation": "fetch"}},
	{"git_ls_remote_seconds", "git_operations_duration_seconds", map[string]string{"operation": "ls-remote"}},
	{"scm_calls", "scm_calls_total", nil},
	{"reconciles_ctp", "controller_runtime_reconcile_total", map[string]string{"controller": "changetransferpolicy"}},
	{"reconciles_ctph", "controller_runtime_reconcile_total", map[string]string{"controller": "changetransferpolicyhistory"}},
	{"reconciles_ps", "controller_runtime_reconcile_total", map[string]string{"controller": "promotionstrategy"}},
	{"reconciles_pr", "controller_runtime_reconcile_total", map[string]string{"controller": "pullrequest"}},
	{"reconcile_errors", "controller_runtime_reconcile_total", map[string]string{"result": "error"}},
	{"reconcile_errors_ctp", "controller_runtime_reconcile_total", map[string]string{"result": "error", "controller": "changetransferpolicy"}},
	{"reconcile_errors_ctph", "controller_runtime_reconcile_total", map[string]string{"result": "error", "controller": "changetransferpolicyhistory"}},
	{"reconcile_errors_ps", "controller_runtime_reconcile_total", map[string]string{"result": "error", "controller": "promotionstrategy"}},
	{"reconcile_errors_pr", "controller_runtime_reconcile_total", map[string]string{"result": "error", "controller": "pullrequest"}},
	{"reconcile_requeues", "controller_runtime_reconcile_total", map[string]string{"result": "requeue_after"}},
	{"reconcile_seconds_ctp", "controller_runtime_reconcile_time_seconds", map[string]string{"controller": "changetransferpolicy"}},
	{"reconcile_seconds_ctph", "controller_runtime_reconcile_time_seconds", map[string]string{"controller": "changetransferpolicyhistory"}},
}

// takePerfSnapshot reads the metrics for f's repository (git operations are labelled with it) and
// process-wide ones (reconciles, SCM calls), plus the CPU time of git subprocesses that have exited.
func takePerfSnapshot(f *perfFixture) perfSnapshot {
	GinkgoHelper()
	families, err := crmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	byName := map[string]*dto.MetricFamily{}
	for _, mf := range families {
		byName[mf.GetName()] = mf
	}
	s := perfSnapshot{counters: map[string]float64{}, childCPU: perfChildCPU() - time.Duration(perfFixtureCPU.Load())}
	owner, name := scmTarget.repoOwnerName(f.gitRepo)
	for k, v := range perfScmBytes("/" + owner + "/" + name) {
		s.counters[k] = v
	}
	for _, c := range perfCounters {
		mf := byName[c.family]
		if mf == nil {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if repo, ok := labels["git_repository"]; ok && repo != f.gitRepo.Name {
				continue
			}
			match := true
			for k, v := range c.labels {
				if labels[k] != v {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			switch {
			case m.GetCounter() != nil:
				s.counters[c.out] += m.GetCounter().GetValue()
			case m.GetHistogram() != nil:
				s.counters[c.out] += m.GetHistogram().GetSampleSum()
			}
		}
	}
	return s
}

func perfChildCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// perfCloneDisk returns the disk used by the controllers' clones of f's repository, and how many
// there are. Clones are temp directories whose git config names the GitOps Promoter user and whose
// origin is the repository.
func perfCloneDisk(f *perfFixture) (int64, int) {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return 0, 0
	}
	owner, name := scmTarget.repoOwnerName(f.gitRepo)
	var total int64
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(os.TempDir(), e.Name())
		cfg, err := os.ReadFile(filepath.Join(dir, "config"))
		if err != nil || !strings.Contains(string(cfg), "GitOps Promoter") || !strings.Contains(string(cfg), owner+"/"+name) {
			continue
		}
		n++
		_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok {
					total += st.Blocks * 512
				}
			}
			return nil
		})
	}
	return total, n
}

type perfResult struct {
	Phase      string             `json:"phase"`
	Round      int                `json:"round"`
	K          int                `json:"k"`
	Envs       int                `json:"envs"`
	WallMs     float64            `json:"wall_ms"`
	EnvP50Ms   float64            `json:"env_p50_ms"`
	EnvP95Ms   float64            `json:"env_p95_ms"`
	SettleMs   float64            `json:"settle_ms"`
	GitCPUMs   float64            `json:"git_cpu_ms"`
	DiskMB     float64            `json:"disk_mb"`
	Clones     int                `json:"clones"`
	Counters   map[string]float64 `json:"counters"`
	Provider   string             `json:"provider"`
	LatencyMs  float64            `json:"latency_ms"`
	Extra      map[string]float64 `json:"extra,omitempty"`
	RecordedAt string             `json:"recorded_at"`
}

// perfQuiesce waits until the git operation and reconcile counters stop moving for quiet (at most
// limit), so the work that follows a promotion, such as history notes, is counted in this phase and
// not the next.
// It returns the final snapshot and when the counters last moved.
func perfQuiesce(f *perfFixture, quiet, limit time.Duration) (perfSnapshot, time.Time) {
	GinkgoHelper()
	sum := func(s perfSnapshot) float64 {
		var t float64
		for k, v := range s.counters {
			if strings.HasPrefix(k, "git_") && !strings.HasSuffix(k, "_seconds") || strings.HasPrefix(k, "reconciles_") {
				t += v
			}
		}
		return t
	}
	deadline := time.Now().Add(limit)
	last := takePerfSnapshot(f)
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		cur := takePerfSnapshot(f)
		if sum(cur) != sum(last) {
			stableSince = time.Now()
		}
		last = cur
		if time.Since(stableSince) >= quiet {
			break
		}
	}
	return last, stableSince
}

// perfExtra holds phase-specific numbers added to a result.
type perfExtra map[string]float64

func perfReport(f *perfFixture, phase string, round int, start time.Time, envTimes []time.Duration, before perfSnapshot, extra ...perfExtra) {
	GinkgoHelper()
	wall := time.Since(start)
	after, lastActivity := perfQuiesce(f, 3*time.Second, time.Minute)
	extra = append(extra, perfMemRead())
	settle := max(0, lastActivity.Sub(start)-wall)
	slices.Sort(envTimes)
	pct := func(p float64) float64 {
		if len(envTimes) == 0 {
			return 0
		}
		i := int(p * float64(len(envTimes)-1))
		return float64(envTimes[i].Microseconds()) / 1000
	}
	disk, clones := perfCloneDisk(f)
	r := perfResult{
		Phase: phase, Round: round, K: f.k, Envs: f.envCount(),
		WallMs:   float64(wall.Microseconds()) / 1000,
		EnvP50Ms: pct(0.5), EnvP95Ms: pct(0.95),
		SettleMs: float64(settle.Microseconds()) / 1000,
		GitCPUMs: float64((after.childCPU - before.childCPU).Microseconds()) / 1000,
		DiskMB:   float64(disk) / (1 << 20), Clones: clones,
		Counters: map[string]float64{}, Provider: os.Getenv("PROMOTER_TEST_SCM_PROVIDER"),
		LatencyMs:  float64(perfEnvDuration("PROMOTER_PERF_LATENCY", 0).Microseconds()) / 1000,
		RecordedAt: time.Now().UTC().Format(time.RFC3339),
	}
	keys := make([]string, 0, len(after.counters))
	for k := range after.counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r.Counters[k] = after.counters[k] - before.counters[k]
	}
	for _, e := range extra {
		if r.Extra == nil {
			r.Extra = map[string]float64{}
		}
		for k, v := range e {
			r.Extra[k] = v
		}
	}
	line, err := json.Marshal(r)
	Expect(err).NotTo(HaveOccurred())
	_, _ = fmt.Fprintf(GinkgoWriter, "PERF %s\n", line)
	AddReportEntry("perf", string(line))
	if out := os.Getenv("PROMOTER_PERF_OUT"); out != "" {
		fh, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		Expect(err).NotTo(HaveOccurred())
		w := bufio.NewWriter(fh)
		_, _ = w.Write(append(line, '\n'))
		Expect(w.Flush()).To(Succeed())
		Expect(fh.Close()).To(Succeed())
	}
}

// ---------------------------------------------------------------------------------------------
// Helpers

// perfGit runs git like runGitCmd (same environment, so fixture traffic is exempt from scmserver
// faults) with extra environment variables and optional stdin, and fails the spec on error.
func perfGit(ctx context.Context, dir string, extraEnv []string, stdin string, args ...string) string {
	GinkgoHelper()
	out, err := perfGitErr(ctx, dir, extraEnv, stdin, args...)
	Expect(err).NotTo(HaveOccurred())
	return out
}

func perfGitErr(ctx context.Context, dir string, extraEnv []string, stdin string, args ...string) (string, error) {
	cmd := perfGitCommand(ctx, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, extraEnv...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ps := cmd.ProcessState; ps != nil {
		perfFixtureCPU.Add(int64(ps.UserTime() + ps.SystemTime()))
	}
	if err != nil {
		return stdout.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// perfFixtureCPU is the CPU time of the fixture's own git commands, which takePerfSnapshot subtracts
// so that git CPU counts only the controllers' git.
var perfFixtureCPU atomic.Int64

// perfGitCommand builds the command with runGitCmd's environment.
func perfGitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=" + scmserver.NoFaultHeader + ": 1",
	}
	for _, k := range []string{"GIT_SSL_CAINFO", "SSL_CERT_FILE"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd
}

func perfEnvString(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func perfEnvDuration(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	Expect(err).NotTo(HaveOccurred(), "%s", name)
	return d
}

func perfEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func perfEnvInts(name string, def []int) []int {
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
