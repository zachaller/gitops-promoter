package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	eventsv1 "k8s.io/api/events/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// perfDiag explains where a phase's reconciles and SCM calls went. It is written, one JSON line per phase, to
// PROMOTER_PERF_DIAG_OUT when that is set:
//   - reconciles by controller and result (process-wide, so a previous spec's teardown can show up);
//   - SCM API calls of this fixture's GitRepository by api, operation and response code;
//   - pull requests at scmserver for this fixture's repository: opened, merged and closed during the phase,
//     per target branch;
//   - Kubernetes events created during the phase, by reason, and how many distinct client-side keys they have.
type perfDiag struct {
	start      time.Time
	reconciles map[string]float64
	scmCalls   map[string]float64
}

type perfDiagResult struct {
	Version    string             `json:"version"`
	K          int                `json:"k"`
	Phase      string             `json:"phase"`
	Seconds    float64            `json:"seconds"`
	Reconciles map[string]float64 `json:"reconciles"`
	ScmCalls   map[string]float64 `json:"scm_calls"`
	PRs        map[string]int     `json:"prs"`
	PRsByEnv   map[string]int     `json:"prs_merged_by_env"`
	PRsOpenEnv map[string]int     `json:"prs_opened_by_env"`
	Events     map[string]int     `json:"events"`
	EventKeys  int                `json:"event_keys"`
	EventCount int                `json:"event_series_total"`
}

func perfDiagEnabled() bool { return os.Getenv("PROMOTER_PERF_DIAG_OUT") != "" }

func perfMetricGroups(name string, keep func(map[string]string) bool, labels ...string) map[string]float64 {
	GinkgoHelper()
	families, err := crmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	out := map[string]float64{}
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, lp := range m.GetLabel() {
				l[lp.GetName()] = lp.GetValue()
			}
			if keep != nil && !keep(l) {
				continue
			}
			parts := make([]string, 0, len(labels))
			for _, n := range labels {
				parts = append(parts, l[n])
			}
			out[strings.Join(parts, "/")] += perfMetricValue(m)
		}
	}
	return out
}

func perfMetricValue(m *dto.Metric) float64 {
	if c := m.GetCounter(); c != nil {
		return c.GetValue()
	}
	return 0
}

func perfDiagStart(f *perfFixture) *perfDiag {
	if !perfDiagEnabled() {
		return nil
	}
	return &perfDiag{
		start:      time.Now(),
		reconciles: perfMetricGroups("controller_runtime_reconcile_total", nil, "controller", "result"),
		scmCalls:   perfMetricGroups("scm_calls_total", f.ownsScmCall, "api", "operation", "response_code"),
	}
}

func (f *perfFixture) ownsScmCall(l map[string]string) bool {
	return l["git_repository"] == f.gitRepo.Name
}

func perfDelta(after, before map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for k, v := range after {
		if d := v - before[k]; d != 0 {
			out[k] = d
		}
	}
	return out
}

func (d *perfDiag) finish(ctx context.Context, f *perfFixture, phase string) {
	if d == nil {
		return
	}
	GinkgoHelper()
	res := perfDiagResult{
		Version:    os.Getenv("PROMOTER_PERF_VERSION"),
		K:          f.k,
		Phase:      phase,
		Seconds:    time.Since(d.start).Seconds(),
		Reconciles: perfDelta(perfMetricGroups("controller_runtime_reconcile_total", nil, "controller", "result"), d.reconciles),
		ScmCalls:   perfDelta(perfMetricGroups("scm_calls_total", f.ownsScmCall, "api", "operation", "response_code"), d.scmCalls),
		PRs:        map[string]int{},
		PRsByEnv:   map[string]int{},
		PRsOpenEnv: map[string]int{},
		Events:     map[string]int{},
	}

	if !scmTarget.isFake() {
		owner, name := scmTarget.repoOwnerName(f.gitRepo)
		prs, err := scmTarget.admin.PullRequests(ctx, 0, "")
		Expect(err).NotTo(HaveOccurred())
		for _, pr := range prs {
			if !strings.HasSuffix(pr.Repo, owner+"/"+name) {
				continue
			}
			env := perfEnvOfBranch(pr.Target)
			if !pr.CreatedAt.Before(d.start) {
				res.PRs["opened"]++
				res.PRsOpenEnv[env]++
			}
			if pr.MergedAt != nil && !pr.MergedAt.Before(d.start) {
				res.PRs["merged"]++
				res.PRsByEnv[env]++
			} else if pr.ClosedAt != nil && !pr.ClosedAt.Before(d.start) {
				res.PRs["closed_unmerged"]++
			}
		}
	}

	var events eventsv1.EventList
	Expect(k8sClient.List(ctx, &events, client.InNamespace("default"))).To(Succeed())
	keys := map[string]bool{}
	for _, e := range events.Items {
		t := e.EventTime.Time
		if t.IsZero() {
			t = e.CreationTimestamp.Time
		}
		if t.Before(d.start) {
			continue
		}
		if !strings.Contains(e.Regarding.Name, f.stem) {
			res.Events["unmatched-name"]++
			continue
		}
		res.Events[e.Regarding.Kind+"/"+e.Reason]++
		count := 1
		if e.Series != nil {
			count = int(e.Series.Count)
		}
		res.EventCount += count
		keys[fmt.Sprintf("%s|%s|%s|%s|%s|%s", e.Type, e.Action, e.Reason, e.Regarding.UID, e.Regarding.ResourceVersion, e.Regarding.FieldPath)] = true
	}
	res.EventKeys = len(keys)

	out, err := os.OpenFile(os.Getenv("PROMOTER_PERF_DIAG_OUT"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	Expect(err).NotTo(HaveOccurred())
	defer out.Close()
	b, err := json.Marshal(res)
	Expect(err).NotTo(HaveOccurred())
	_, err = out.Write(append(b, '\n'))
	Expect(err).NotTo(HaveOccurred())
}

// perfEnvOfBranch maps an environment branch to its environment name, for per-environment counts.
func perfEnvOfBranch(branch string) string {
	names := append([]string(nil), perfEnvNames...)
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, n := range names {
		if strings.HasSuffix(branch, "-"+n) {
			return n
		}
	}
	return branch
}
