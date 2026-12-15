//go:build rrcperf

// End-to-end latency harness for ReleaseRestoredCommit (RRC), run in the envtest controller suite.
//
// Each sample builds a held rollback (setupRestoredPromotionStrategy: two promotions, a
// RestoreActiveCommit back to the first), hydrates a fix forward whose development pull request
// stays open while the rollback holds, then releases it one of three ways and times what follows:
//
//	rrc          create a ReleaseRestoredCommit (the feature under test)
//	hand+wake    push Promoter-restore-unblocked-at by hand, then enqueue the ChangeTransferPolicy
//	hand         push the stamp by hand and nothing else (what a user without RRC gets today)
//
// Run with:
//
//	KUBEBUILDER_ASSETS=... go tool ginkgo -tags rrcperf --label-filter=rrc-perf -v ./internal/controller/
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

type rrcPerfSample struct {
	Mode            string  `json:"mode"`
	RRCGoneMs       float64 `json:"rrcGoneMs,omitempty"`
	UnheldMs        float64 `json:"unheldMs"`
	DevMergedMs     float64 `json:"devMergedMs"`
	AllEnvsMs       float64 `json:"allEnvsMs"`
	TimedOut        bool    `json:"timedOut"`
	RRCReconciles   float64 `json:"rrcReconciles"`
	RRCReconcileMs  float64 `json:"rrcReconcileMsTotal"`
	RRCErrors       float64 `json:"rrcReconcileErrors"`
	CTPReconciles   float64 `json:"ctpReconcilesUntilDevMerged"`
	GitOpsByOp      map[string]float64 `json:"gitOpsByOperation,omitempty"`
}

// metricSum adds up a counter (or a histogram's sample count/sum) across the series whose labels
// include every pair in match.
func metricSum(name string, match map[string]string, histSum bool) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	total := 0.0
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if !labelsMatch(m, match) {
				continue
			}
			switch {
			case m.Counter != nil:
				total += m.GetCounter().GetValue()
			case m.Histogram != nil && histSum:
				total += m.GetHistogram().GetSampleSum()
			case m.Histogram != nil:
				total += float64(m.GetHistogram().GetSampleCount())
			}
		}
	}
	return total
}

func labelsMatch(m *dto.Metric, match map[string]string) bool {
	for k, v := range match {
		found := false
		for _, l := range m.GetLabel() {
			if l.GetName() == k && l.GetValue() == v {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// gitOpCounts returns the promoter git operation histogram sample counts, keyed by operation label.
func gitOpCounts() map[string]float64 {
	families, err := ctrlmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	out := map[string]float64{}
	for _, mf := range families {
		if !strings.Contains(mf.GetName(), "git_operation") || mf.GetType() != dto.MetricType_HISTOGRAM {
			continue
		}
		for _, m := range mf.GetMetric() {
			op := ""
			for _, l := range m.GetLabel() {
				if l.GetName() == "operation" {
					op = l.GetValue()
				}
			}
			out[op] += float64(m.GetHistogram().GetSampleCount())
		}
	}
	return out
}

func runRRCPerfSample(mode string, hardLimit time.Duration) rrcPerfSample {
	GinkgoHelper()
	ctx := context.Background()
	s := setupRestoredPromotionStrategy()

	By("Hydrating a fix forward, which opens a development pull request that stays open while held")
	laterDrySha := s.hydrate("fix forward " + mode)
	prKey := s.developmentPRKey()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
		g.Expect(s.ctpDev.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		g.Expect(s.ctpDev.Status.Restore).NotTo(BeNil())
		g.Expect(s.ctpDev.Status.Restore.Held).To(BeTrue())
	}, constants.EventuallyTimeout).Should(Succeed())
	// Let the policies settle so the counters below measure the release, not the PR creation.
	time.Sleep(2 * time.Second)

	rrcMatch := map[string]string{"controller": "releaserestoredcommit"}
	ctpMatch := map[string]string{"controller": "changetransferpolicy"}
	rrcCount0 := metricSum("controller_runtime_reconcile_time_seconds", rrcMatch, false)
	rrcSum0 := metricSum("controller_runtime_reconcile_time_seconds", rrcMatch, true)
	rrcErr0 := metricSum("controller_runtime_reconcile_errors_total", rrcMatch, false)
	ctp0 := metricSum("controller_runtime_reconcile_total", ctpMatch, false)
	ops0 := gitOpCounts()

	sample := rrcPerfSample{Mode: mode}
	var rrcKey types.NamespacedName
	t0 := time.Now()
	switch mode {
	case "rrc":
		rrc := &promoterv1alpha1.ReleaseRestoredCommit{
			Name: utils.KubeSafeUniqueName(s.promotionStrategy.Name + "-perf-" + randomString(5)), Namespace: "default",
			Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: s.promotionStrategy.Name},
				Branch:               testBranchDevelopment,
			},
		}
		Expect(k8sClient.Create(ctx, rrc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, rrc) })
		rrcKey = ctrlclient.ObjectKeyFromObject(rrc)
	case "hand+wake", "hand":
		unblockRestoreViaGit(ctx, s.gitPath, s.restoreSha, time.Now())
		if mode == "hand+wake" {
			enqueueCTP(s.devKey.Namespace, s.devKey.Name)
		}
		// The stamp push is part of the user's action; time from when it is on the remote.
		t0 = time.Now()
	default:
		Fail("unknown mode " + mode)
	}

	ms := func() float64 { return float64(time.Since(t0).Microseconds()) / 1000 }
	deadline := time.Now().Add(hardLimit)
	var ctp promoterv1alpha1.ChangeTransferPolicy
	var ps promoterv1alpha1.PromotionStrategy
	for time.Now().Before(deadline) {
		if rrcKey.Name != "" && sample.RRCGoneMs == 0 {
			var live promoterv1alpha1.ReleaseRestoredCommit
			if err := k8sClient.Get(ctx, rrcKey, &live); errors.IsNotFound(err) {
				sample.RRCGoneMs = ms()
			}
		}
		if err := k8sClient.Get(ctx, s.devKey, &ctp); err == nil {
			if sample.UnheldMs == 0 && (ctp.Status.Restore == nil || !ctp.Status.Restore.Held) {
				sample.UnheldMs = ms()
			}
			if sample.DevMergedMs == 0 && ctp.Status.Active.Dry.Sha == laterDrySha {
				sample.DevMergedMs = ms()
				sample.CTPReconciles = metricSum("controller_runtime_reconcile_total", ctpMatch, false) - ctp0
			}
		}
		if sample.DevMergedMs != 0 {
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: s.promotionStrategy.Name, Namespace: "default"}, &ps); err == nil {
				all := len(ps.Status.Environments) == 3
				for _, env := range ps.Status.Environments {
					all = all && env.Active.Dry.Sha == laterDrySha
				}
				if all {
					sample.AllEnvsMs = ms()
					break
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	sample.TimedOut = sample.AllEnvsMs == 0
	sample.RRCReconciles = metricSum("controller_runtime_reconcile_time_seconds", rrcMatch, false) - rrcCount0
	sample.RRCReconcileMs = (metricSum("controller_runtime_reconcile_time_seconds", rrcMatch, true) - rrcSum0) * 1000
	sample.RRCErrors = metricSum("controller_runtime_reconcile_errors_total", rrcMatch, false) - rrcErr0
	ops1 := gitOpCounts()
	sample.GitOpsByOp = map[string]float64{}
	for k, v := range ops1 {
		if d := v - ops0[k]; d > 0 {
			sample.GitOpsByOp[k] = d
		}
	}
	GinkgoWriter.Printf("RRC-PERF %s\n", mustJSON(sample))
	return sample
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func pctl(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	sort.Float64s(s)
	return s[int(p*float64(len(s)-1)+0.5)]
}

var _ = Describe("ReleaseRestoredCommit end-to-end latency", Label("rrc-perf"), Ordered, func() {
	var samples []rrcPerfSample

	runs := map[string]int{"rrc": 6, "hand+wake": 3, "hand": 2}
	for _, mode := range []string{"rrc", "hand+wake", "hand"} {
		for i := range runs[mode] {
			It(fmt.Sprintf("measures %s release #%d", mode, i+1), func() {
				limit := 60 * time.Second
				if mode == "hand" {
					// Without a wake the policy only sees the stamp on its periodic requeue or another event.
					limit = 150 * time.Second
				}
				samples = append(samples, runRRCPerfSample(mode, limit))
			})
		}
	}

	AfterAll(func() {
		by := map[string][]rrcPerfSample{}
		for _, s := range samples {
			by[s.Mode] = append(by[s.Mode], s)
		}
		var report strings.Builder
		for _, mode := range []string{"rrc", "hand+wake", "hand"} {
			ss := by[mode]
			col := func(f func(rrcPerfSample) float64) []float64 {
				var xs []float64
				for _, s := range ss {
					if v := f(s); v > 0 {
						xs = append(xs, v)
					}
				}
				return xs
			}
			timeouts := 0
			for _, s := range ss {
				if s.TimedOut {
					timeouts++
				}
			}
			gone, unheld, merged, all := col(func(s rrcPerfSample) float64 { return s.RRCGoneMs }), col(func(s rrcPerfSample) float64 { return s.UnheldMs }),
				col(func(s rrcPerfSample) float64 { return s.DevMergedMs }), col(func(s rrcPerfSample) float64 { return s.AllEnvsMs })
			fmt.Fprintf(&report, "RRC-PERF-SUMMARY mode=%-9s n=%d timeouts=%d rrcGone p50=%.0fms max=%.0fms | unheld p50=%.0fms max=%.0fms | devMerged p50=%.0fms max=%.0fms | allEnvs p50=%.0fms max=%.0fms\n",
				mode, len(ss), timeouts, pctl(gone, .5), pctl(gone, 1), pctl(unheld, .5), pctl(unheld, 1), pctl(merged, .5), pctl(merged, 1), pctl(all, .5), pctl(all, 1))
		}
		GinkgoWriter.Print(report.String())
		if out := os.Getenv("RRC_PERF_E2E_OUT"); out != "" {
			b, _ := json.MarshalIndent(samples, "", "  ")
			Expect(os.WriteFile(out, b, 0o644)).To(Succeed())
		}
	})
})
