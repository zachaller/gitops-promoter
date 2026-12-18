// Black-box conformance tests for the TimedCommitStatus controller (conformance/specs/timed-commit-status.md).
//
// The implementation under test runs as a separate process ($CONFORMANCE_IMPL); these tests only create
// and read Kubernetes objects. They are ported from internal/controller/timedcommitstatus_controller_test.go
// and the TimedCommitStatus entries of the cross-cutting controller tests, with exact error-message checks
// relaxed to condition reasons. User-visible strings (CommitStatus descriptions, event messages) stay exact.
package timedcommitstatus

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/conformance/harness"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	ns       = "default"
	dev      = "environment/development"
	staging  = "environment/staging"
	prod     = "environment/production"
	timeout  = 30 * time.Second
	interval = 250 * time.Millisecond
	// defaultRequeue is the TimedCommitStatus requeueDuration the tests run with.
	defaultRequeue = 2 * time.Second
)

var (
	env    *harness.Env
	shaSeq atomic.Int64
)

func TestMain(m *testing.M) {
	logDir := os.Getenv("CONFORMANCE_LOG_DIR")
	if logDir == "" {
		d, err := os.MkdirTemp("", "conformance-tcs-")
		if err != nil {
			panic(err)
		}
		logDir = d
	}
	var err error
	env, err = harness.Start(filepath.Clean(logDir), func(cc *promoterv1alpha1.ControllerConfiguration) {
		cc.Spec.TimedCommitStatus.WorkQueue.RequeueDuration = metav1.Duration{Duration: defaultRequeue}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness:", err)
		os.Exit(1)
	}
	if err := env.StartImpl(); err != nil {
		fmt.Fprintln(os.Stderr, "harness:", err)
		env.Stop()
		os.Exit(1)
	}
	code := m.Run()
	env.Stop()
	fmt.Fprintln(os.Stderr, "implementation logs:", logDir)
	os.Exit(code)
}

// ---------- helpers ----------

func newSha() string { return fmt.Sprintf("%040x", 0xc0ffee000000+shaSeq.Add(1)) }

type envState struct {
	branch     string
	sha        string     // "" → no active hydrated sha
	commitTime *time.Time // nil → no commit time
}

func at(t time.Time) *time.Time { return &t }

// createPS creates a PromotionStrategy with the given environments (spec) and sets its status
// (status lists only states whose branch is set, in order).
func createPS(t *testing.T, name string, labels map[string]string, specBranches []string, states ...envState) *promoterv1alpha1.PromotionStrategy {
	t.Helper()
	g := NewWithT(t)
	ps := &promoterv1alpha1.PromotionStrategy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: name + "-repo"},
			OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
				Group: promoterv1alpha1.GroupVersion.Group, Kind: "DependentsSuccessfulCommitStatus", Name: name,
			},
		},
	}
	for _, b := range specBranches {
		ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{Branch: b})
	}
	g.Expect(env.Client.Create(context.Background(), ps)).To(Succeed())
	setPSStatus(t, name, states...)
	return ps
}

func setPSStatus(t *testing.T, name string, states ...envState) {
	t.Helper()
	g := NewWithT(t)
	g.Eventually(func(g Gomega) {
		var ps promoterv1alpha1.PromotionStrategy
		g.Expect(env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &ps)).To(Succeed())
		ps.Status.Environments = nil
		for _, s := range states {
			es := promoterv1alpha1.EnvironmentStatus{Branch: s.branch}
			es.Active.Hydrated.Sha = s.sha
			es.Proposed.Hydrated.Sha = s.sha
			if s.commitTime != nil {
				es.Active.Hydrated.CommitTime = metav1.NewTime(*s.commitTime)
			}
			ps.Status.Environments = append(ps.Status.Environments, es)
		}
		g.Expect(env.Client.Status().Update(context.Background(), &ps)).To(Succeed())
	}, timeout, interval).Should(Succeed())
}

type tcsEnv struct {
	branch   string
	duration time.Duration
}

func createTCS(t *testing.T, name, psName string, labels map[string]string, mutate func(*promoterv1alpha1.TimedCommitStatusSpec), envs ...tcsEnv) {
	t.Helper()
	tcs := &promoterv1alpha1.TimedCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: promoterv1alpha1.TimedCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
		},
	}
	for _, e := range envs {
		tcs.Spec.Environments = append(tcs.Spec.Environments, promoterv1alpha1.TimedCommitStatusEnvironments{
			Branch: e.branch, Duration: metav1.Duration{Duration: e.duration},
		})
	}
	if mutate != nil {
		mutate(&tcs.Spec)
	}
	NewWithT(t).Expect(env.Client.Create(context.Background(), tcs)).To(Succeed())
}

func updateTCS(t *testing.T, name string, mutate func(*promoterv1alpha1.TimedCommitStatusSpec)) {
	t.Helper()
	NewWithT(t).Eventually(func(g Gomega) {
		var tcs promoterv1alpha1.TimedCommitStatus
		g.Expect(env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &tcs)).To(Succeed())
		mutate(&tcs.Spec)
		g.Expect(env.Client.Update(context.Background(), &tcs)).To(Succeed())
	}, timeout, interval).Should(Succeed())
}

func getTCS(g Gomega, name string) *promoterv1alpha1.TimedCommitStatus {
	var tcs promoterv1alpha1.TimedCommitStatus
	g.Expect(env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &tcs)).To(Succeed())
	return &tcs
}

// csName is the CommitStatus name the spec requires for a TimedCommitStatus environment.
func csName(tcsName, branch string) string {
	return utils.KubeSafeUniqueName(tcsName + "-" + branch + "-timed")
}

func getCS(g Gomega, name string) *promoterv1alpha1.CommitStatus {
	var cs promoterv1alpha1.CommitStatus
	g.Expect(env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &cs)).To(Succeed())
	return &cs
}

func envStatus(g Gomega, tcs *promoterv1alpha1.TimedCommitStatus, branch string) promoterv1alpha1.TimedCommitStatusEnvironmentsStatus {
	for _, e := range tcs.Status.Environments {
		if e.Branch == branch {
			return e
		}
	}
	g.Expect(tcs.Status.Environments).To(ContainElement(HaveField("Branch", branch)), "status.environments has no entry for %s", branch)
	return promoterv1alpha1.TimedCommitStatusEnvironmentsStatus{}
}

func ready(tcs *promoterv1alpha1.TimedCommitStatus) *metav1.Condition {
	return meta.FindStatusCondition(tcs.Status.Conditions, "Ready")
}

func eventually(t *testing.T, what string, f func(g Gomega)) {
	t.Helper()
	NewWithT(t).Eventually(f, timeout, interval).Should(Succeed(), what+"\nimplementation log tail:\n"+harness.Indent(env.ImplLogTail(3000)))
}

func requireAlive(t *testing.T) {
	t.Helper()
	if env.ImplExited() {
		t.Fatalf("the implementation process exited\nlog tail:\n%s", harness.Indent(env.ImplLogTail(3000)))
	}
}

func cleanup(t *testing.T, objs ...client.Object) {
	t.Cleanup(func() {
		for _, o := range objs {
			_ = env.Client.Delete(context.Background(), o)
		}
		requireAlive(t)
	})
}

func tcsObj(name string) client.Object {
	return &promoterv1alpha1.TimedCommitStatus{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
}

func psObj(name string) client.Object {
	return &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
}

// ---------- scenarios ----------

// EX1: duration not yet elapsed → pending, with the exact CommitStatus the spec describes.
func TestPendingWhenDurationNotMet(t *testing.T) {
	name, sha := "tcs-pending", newSha()
	createPS(t, name, nil, []string{dev}, envState{dev, sha, at(time.Now())})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Hour})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "pending status and CommitStatus", func(g Gomega) {
		tcs := getTCS(g, name)
		g.Expect(tcs.Status.Environments).To(HaveLen(1))
		e := envStatus(g, tcs, dev)
		g.Expect(e.Phase).To(Equal("pending"))
		g.Expect(e.Sha).To(Equal(sha))
		g.Expect(e.CommitTime.Time).NotTo(BeZero())
		g.Expect(e.RequiredDuration.Duration).To(Equal(time.Hour))
		g.Expect(e.AtMostDurationRemaining.Duration).To(BeNumerically(">", 0))
		g.Expect(e.AtMostDurationRemaining.Duration).To(BeNumerically("<=", time.Hour))

		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
		g.Expect(cs.Spec.Description).To(Equal("Waiting for 1h0m0s duration gate to complete on environment/development environment"))
		g.Expect(cs.Spec.Sha).To(Equal(sha))
		g.Expect(cs.Spec.Name).To(Equal("timer/" + dev))
		g.Expect(cs.Spec.RepositoryReference.Name).To(Equal(name + "-repo"))
		g.Expect(cs.Spec.PublishTo).To(HaveValue(Equal([]promoterv1alpha1.CommitStatusPublishTo{"scm"})), "publishTo unset on the TimedCommitStatus leaves the CRD default")
		g.Expect(cs.Labels).To(HaveKeyWithValue("promoter.argoproj.io/commit-status", "timer"))
		g.Expect(cs.Labels).To(HaveKeyWithValue("promoter.argoproj.io/environment", "environment-development"))
		g.Expect(cs.Labels).To(HaveKeyWithValue("promoter.argoproj.io/timed-commit-status", name))
		g.Expect(cs.Labels).NotTo(HaveKey("promoter.argoproj.io/instance-id"))
		g.Expect(cs.OwnerReferences).To(HaveLen(1))
		o := cs.OwnerReferences[0]
		g.Expect(o.APIVersion).To(Equal("promoter.argoproj.io/v1alpha1"))
		g.Expect(o.Kind).To(Equal("TimedCommitStatus"))
		g.Expect(o.Name).To(Equal(name))
		g.Expect(o.UID).To(Equal(tcs.UID))
		g.Expect(o.Controller).To(HaveValue(BeTrue()))
		g.Expect(o.BlockOwnerDeletion).To(HaveValue(BeTrue()))
	})
}

// EX2: duration elapsed → success, and it stays success.
func TestSuccessWhenDurationMet(t *testing.T) {
	name, sha := "tcs-success", newSha()
	createPS(t, name, nil, []string{dev}, envState{dev, sha, at(time.Now().Add(-time.Hour))})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	check := func(g Gomega) {
		tcs := getTCS(g, name)
		g.Expect(tcs.Status.Environments).To(HaveLen(1))
		e := envStatus(g, tcs, dev)
		g.Expect(e.Phase).To(Equal("success"))
		g.Expect(e.RequiredDuration.Duration).To(Equal(time.Second))
		g.Expect(e.AtMostDurationRemaining.Duration).To(Equal(time.Duration(0)))
		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
		g.Expect(cs.Spec.Description).To(Equal("Time-based gate requirement met for environment/development environment"))
	}
	eventually(t, "success", check)
	NewWithT(t).Consistently(check, 5*time.Second, time.Second).Should(Succeed(), "phase must stay success")
}

// EX3: a long duration stays pending across re-evaluations.
func TestLongDurationStaysPending(t *testing.T) {
	name := "tcs-long"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now())})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, 24 * time.Hour})
	cleanup(t, tcsObj(name), psObj(name))

	check := func(g Gomega) {
		e := envStatus(g, getTCS(g, name), dev)
		g.Expect(e.Phase).To(Equal("pending"))
		g.Expect(e.AtMostDurationRemaining.Duration).To(BeNumerically(">", 23*time.Hour))
		g.Expect(getCS(g, csName(name, dev)).Spec.Description).To(Equal("Waiting for 24h0m0s duration gate to complete on environment/development environment"))
	}
	eventually(t, "pending", check)
	NewWithT(t).Consistently(check, 4*time.Second, time.Second).Should(Succeed())
}

// EX4: shortening the duration flips pending → success; phase changes are announced with events.
func TestTransitionOnSpecChangeEmitsEvents(t *testing.T) {
	name := "tcs-transition"
	old := at(time.Now().Add(-30 * time.Second))
	createPS(t, name, nil, []string{dev, staging, prod},
		envState{dev, newSha(), old}, envState{staging, newSha(), old}, envState{prod, newSha(), old})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, 2 * time.Hour}, tcsEnv{staging, 2 * time.Hour}, tcsEnv{prod, 2 * time.Hour})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "initially pending", func(g Gomega) {
		tcs := getTCS(g, name)
		g.Expect(tcs.Status.Environments).To(HaveLen(3))
		g.Expect(tcs.Status.Environments[0].Branch).To(Equal(dev), "status follows spec order")
		g.Expect(tcs.Status.Environments[1].Branch).To(Equal(staging))
		g.Expect(tcs.Status.Environments[2].Branch).To(Equal(prod))
		for _, e := range tcs.Status.Environments {
			g.Expect(e.Phase).To(Equal("pending"))
		}
	})
	eventually(t, "first-phase events", func(g Gomega) {
		evs, err := env.EventsFor(context.Background(), ns, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(evs).To(ContainElement(`Normal CommitStatusPhaseChanged: Commit status "timer" for environment branch environment/development changed from <none> to pending`))
	})

	updateTCS(t, name, func(s *promoterv1alpha1.TimedCommitStatusSpec) {
		for i := range s.Environments {
			s.Environments[i].Duration = metav1.Duration{Duration: 10 * time.Second}
		}
	})
	eventually(t, "success after the spec change", func(g Gomega) {
		for _, e := range getTCS(g, name).Status.Environments {
			g.Expect(e.Phase).To(Equal("success"), e.Branch)
		}
	})
	// Events are best-effort: a recorder may fold events with the same reason for the same object
	// revision into one, so only one of the three announcements is required.
	eventually(t, "pending→success event", func(g Gomega) {
		evs, err := env.EventsFor(context.Background(), ns, name)
		g.Expect(err).NotTo(HaveOccurred())
		var want []any
		for _, b := range []string{dev, staging, prod} {
			want = append(want, fmt.Sprintf(`Normal CommitStatusPhaseChanged: Commit status "timer" for environment branch %s changed from pending to success`, b))
		}
		g.Expect(evs).To(ContainElement(BeElementOf(want...)))
	})
	// A phase that does not change is not announced again.
	time.Sleep(3 * defaultRequeue)
	evs, err := env.EventsFor(context.Background(), ns, name)
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	for _, b := range []string{dev, staging, prod} {
		n := 0
		for _, e := range evs {
			if strings.Contains(e, b+" changed from pending to success") {
				n++
			}
		}
		NewWithT(t).Expect(n).To(BeNumerically("<=", 1), "at most one pending→success event for %s; events:\n%s", b, strings.Join(evs, "\n"))
	}
}

// EX5: the gate flips to success on its own once the duration elapses (no other change needed).
func TestGateOpensWhenTimeElapses(t *testing.T) {
	name := "tcs-elapse"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now())})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, 4 * time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "status written", func(g Gomega) { g.Expect(getTCS(g, name).Status.Environments).To(HaveLen(1)) })
	NewWithT(t).Eventually(func(g Gomega) {
		g.Expect(envStatus(g, getTCS(g, name), dev).Phase).To(Equal("success"))
		g.Expect(getCS(g, csName(name, dev)).Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
	}, 75*time.Second, time.Second).Should(Succeed(), "a pending gate must be re-evaluated within a minute")
}

// EX6: CommitStatuses for environments removed from the spec are deleted, with an event.
func TestOrphanedCommitStatusesDeleted(t *testing.T) {
	name := "tcs-cleanup"
	old := at(time.Now().Add(-time.Minute))
	createPS(t, name, nil, []string{dev, staging, prod},
		envState{dev, newSha(), old}, envState{staging, newSha(), old}, envState{prod, newSha(), old})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second}, tcsEnv{staging, time.Second}, tcsEnv{prod, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "three CommitStatuses", func(g Gomega) {
		for _, b := range []string{dev, staging, prod} {
			getCS(g, csName(name, b))
		}
	})
	updateTCS(t, name, func(s *promoterv1alpha1.TimedCommitStatusSpec) { s.Environments = s.Environments[:1] })
	eventually(t, "staging and production CommitStatuses deleted", func(g Gomega) {
		for _, b := range []string{staging, prod} {
			err := env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: csName(name, b)}, &promoterv1alpha1.CommitStatus{})
			g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "%s CommitStatus should be deleted (err=%v)", b, err)
		}
		getCS(g, csName(name, dev))
		g.Expect(getTCS(g, name).Status.Environments).To(HaveLen(1))
	})
	eventually(t, "OrphanedCommitStatusDeleted event", func(g Gomega) {
		evs, err := env.EventsFor(context.Background(), ns, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(evs).To(ContainElement(BeElementOf(
			"Normal OrphanedCommitStatusDeleted: Deleted orphaned CommitStatus "+csName(name, staging),
			"Normal OrphanedCommitStatusDeleted: Deleted orphaned CommitStatus "+csName(name, prod),
		)), "events may be folded per reason, so one of the two is required")
	})
}

// A CommitStatus the TimedCommitStatus does not control is never deleted, even with matching labels.
func TestForeignCommitStatusNotDeleted(t *testing.T) {
	name := "tcs-foreign"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second})
	foreign := &promoterv1alpha1.CommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-foreign", Namespace: ns, Labels: map[string]string{
			"promoter.argoproj.io/timed-commit-status": name,
			"promoter.argoproj.io/commit-status":       "timer",
		}},
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: "x"}, Sha: newSha(), Name: "foreign",
			Phase: promoterv1alpha1.CommitPhasePending,
		},
	}
	NewWithT(t).Expect(env.Client.Create(context.Background(), foreign)).To(Succeed())
	cleanup(t, tcsObj(name), psObj(name), foreign)

	eventually(t, "own CommitStatus written", func(g Gomega) { getCS(g, csName(name, dev)) })
	NewWithT(t).Consistently(func(g Gomega) { getCS(g, foreign.Name) }, 4*time.Second, 500*time.Millisecond).Should(Succeed())
}

// EX7: spec.key sets the commit-status label and spec.name; the CommitStatus name does not depend on it.
func TestCustomKey(t *testing.T) {
	name := "tcs-key"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, name, name, nil, func(s *promoterv1alpha1.TimedCommitStatusSpec) { s.Key = "soak-time" }, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "custom key", func(g Gomega) {
		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Labels).To(HaveKeyWithValue("promoter.argoproj.io/commit-status", "soak-time"))
		g.Expect(cs.Spec.Name).To(Equal("soak-time/" + dev))
	})
	eventually(t, "event uses the key", func(g Gomega) {
		evs, err := env.EventsFor(context.Background(), ns, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(evs).To(ContainElement(`Normal CommitStatusPhaseChanged: Commit status "soak-time" for environment branch environment/development changed from <none> to success`))
	})
}

// EX8: an explicit empty publishTo stays an explicit empty list on the CommitStatus.
func TestPublishToEmpty(t *testing.T) {
	name := "tcs-publish"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, name, name, nil, func(s *promoterv1alpha1.TimedCommitStatusSpec) {
		s.PublishTo = &[]promoterv1alpha1.CommitStatusPublishTo{}
	}, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "publishTo: []", func(g Gomega) {
		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Spec.PublishTo).NotTo(BeNil(), "an explicit empty list must not fall back to the [scm] default")
		g.Expect(*cs.Spec.PublishTo).To(BeEmpty())
	})
}

// EX9: a missing PromotionStrategy is an error (Ready=False); creating it later recovers without help.
func TestMissingPromotionStrategy(t *testing.T) {
	name := "tcs-missing-ps"
	createTCS(t, name, name+"-ps", nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name+"-ps"))

	eventually(t, "Ready=False", func(g Gomega) {
		tcs := getTCS(g, name)
		c := ready(tcs)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(c.Reason).To(Equal("ReconciliationError"))
		g.Expect(c.Message).To(ContainSubstring(name+"-ps"), "the message names the missing PromotionStrategy")
		g.Expect(c.ObservedGeneration).To(Equal(tcs.Generation))
		g.Expect(tcs.Status.Environments).To(BeEmpty())
	})
	eventually(t, "Warning event for the Ready transition", func(g Gomega) {
		evs, err := env.EventsFor(context.Background(), ns, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(evs).To(ContainElement(HavePrefix("Warning ReconciliationError: ")))
	})

	createPS(t, name+"-ps", nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	eventually(t, "recovers once the PromotionStrategy exists", func(g Gomega) {
		tcs := getTCS(g, name)
		g.Expect(envStatus(g, tcs, dev).Phase).To(Equal("success"))
		c := ready(tcs)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(c.Reason).To(Equal("ReconciliationSuccess"))
	})
}

// EX10: environments without usable PromotionStrategy status are skipped (no status entry, no CommitStatus).
func TestEnvironmentsWithoutActiveCommitAreSkipped(t *testing.T) {
	name := "tcs-skip"
	createPS(t, name, nil, []string{dev, staging, prod},
		envState{dev, newSha(), at(time.Now().Add(-time.Minute))},
		envState{staging, "", at(time.Now())}, // no active hydrated sha
		envState{prod, newSha(), nil},         // no commit time
	)
	createTCS(t, name, name, nil, nil,
		tcsEnv{dev, time.Second}, tcsEnv{staging, time.Second}, tcsEnv{prod, time.Second}, tcsEnv{"environment/qa", time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	check := func(g Gomega) {
		tcs := getTCS(g, name)
		g.Expect(tcs.Status.Environments).To(HaveLen(1))
		g.Expect(tcs.Status.Environments[0].Branch).To(Equal(dev))
		for _, b := range []string{staging, prod, "environment/qa"} {
			err := env.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: csName(name, b)}, &promoterv1alpha1.CommitStatus{})
			g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "no CommitStatus for %s", b)
		}
		c := ready(tcs)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionTrue), "skipped environments are not errors")
	}
	eventually(t, "only dev evaluated", check)
	NewWithT(t).Consistently(check, 3*time.Second, 500*time.Millisecond).Should(Succeed())
}

// Ready reflects the child CommitStatuses: True when all are Ready, otherwise CommitStatusesNotReady.
func TestReadyFollowsCommitStatuses(t *testing.T) {
	name := "tcs-ready"
	old := at(time.Now().Add(-time.Minute))
	createPS(t, name, nil, []string{dev, staging}, envState{dev, newSha(), old}, envState{staging, newSha(), old})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second}, tcsEnv{staging, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "Ready=True", func(g Gomega) {
		tcs := getTCS(g, name)
		c := ready(tcs)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(c.Reason).To(Equal("ReconciliationSuccess"))
		g.Expect(c.ObservedGeneration).To(Equal(tcs.Generation))
		g.Expect(tcs.Status.ObservedGeneration).To(Equal(tcs.Generation))
		g.Expect(tcs.Status.InstanceID).To(BeNil(), "no instanceID configured")
	})

	setPSStatus(t, name, envState{dev, newSha(), old}, envState{staging, harness.NotReadySha, old})
	eventually(t, "Ready=False CommitStatusesNotReady", func(g Gomega) {
		c := ready(getTCS(g, name))
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(c.Reason).To(Equal("CommitStatusesNotReady"))
	})
}

// A change to an environment's active hydrated commit is picked up promptly (the PromotionStrategy is
// watched), not only at the next periodic re-evaluation.
func TestReactsToPromotionStrategyChanges(t *testing.T) {
	setRequeue(t, time.Hour)
	t.Cleanup(func() { setRequeue(t, defaultRequeue) })

	name, sha1, sha2 := "tcs-watch", newSha(), newSha()
	old := at(time.Now().Add(-time.Hour))
	createPS(t, name, nil, []string{dev}, envState{dev, sha1, old})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "first evaluation", func(g Gomega) { g.Expect(envStatus(g, getTCS(g, name), dev).Sha).To(Equal(sha1)) })
	time.Sleep(3 * time.Second) // let any re-evaluation already scheduled with the old requeue run
	newTime := time.Now()
	setPSStatus(t, name, envState{dev, sha2, &newTime})
	NewWithT(t).Eventually(func(g Gomega) {
		e := envStatus(g, getTCS(g, name), dev)
		g.Expect(e.Sha).To(Equal(sha2))
		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Spec.Sha).To(Equal(sha2))
	}, 10*time.Second, interval).Should(Succeed(), "a new active hydrated commit must be evaluated within seconds")
}

// When ControllerConfiguration.spec.instanceID changes after start-up, evaluations fail (Ready=False).
func TestInstanceIDDrift(t *testing.T) {
	name := "tcs-drift"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))
	eventually(t, "Ready=True first", func(g Gomega) {
		g.Expect(ready(getTCS(g, name))).To(HaveField("Status", metav1.ConditionTrue))
	})

	setInstanceID(t, new("wave-0"))
	t.Cleanup(func() { setInstanceID(t, nil) })
	updateTCS(t, name, func(s *promoterv1alpha1.TimedCommitStatusSpec) {
		s.Environments[0].Duration = metav1.Duration{Duration: 2 * time.Second}
	})
	eventually(t, "Ready=False after drift", func(g Gomega) {
		tcs := getTCS(g, name)
		c := ready(tcs)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(c.Reason).To(Equal("ReconciliationError"))
		g.Expect(c.ObservedGeneration).To(Equal(tcs.Generation))
	})
	requireAlive(t)
}

// Instance-ID partitioning: with an instanceID configured at start-up the implementation manages only
// objects labeled with it and stamps it on what it writes; without one it ignores labeled objects.
func TestInstanceIDPartitioning(t *testing.T) {
	g := NewWithT(t)
	label := map[string]string{"promoter.argoproj.io/instance-id": "blue"}

	// Default mode: a labeled TimedCommitStatus is not managed.
	createPS(t, "tcs-blue-a", label, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, "tcs-blue-a", "tcs-blue-a", label, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj("tcs-blue-a"), psObj("tcs-blue-a"))
	g.Consistently(func(g Gomega) {
		tcs := getTCS(g, "tcs-blue-a")
		g.Expect(tcs.Status.Environments).To(BeEmpty())
		g.Expect(tcs.Status.Conditions).To(BeEmpty())
	}, 5*time.Second, 500*time.Millisecond).Should(Succeed(), "default mode must ignore objects labeled with an instance ID")

	// Restart in instance "blue".
	env.StopImpl()
	setInstanceID(t, new("blue"))
	g.Expect(env.StartImpl()).To(Succeed())
	t.Cleanup(func() {
		env.StopImpl()
		setInstanceID(t, nil)
		NewWithT(t).Expect(env.StartImpl()).To(Succeed())
	})

	createPS(t, "tcs-unlabeled", nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, "tcs-unlabeled", "tcs-unlabeled", nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj("tcs-unlabeled"), psObj("tcs-unlabeled"))

	eventually(t, "labeled object managed in instance blue", func(g Gomega) {
		tcs := getTCS(g, "tcs-blue-a")
		g.Expect(envStatus(g, tcs, dev).Phase).To(Equal("success"))
		g.Expect(tcs.Status.InstanceID).To(HaveValue(Equal("blue")))
		cs := getCS(g, csName("tcs-blue-a", dev))
		g.Expect(cs.Labels).To(HaveKeyWithValue("promoter.argoproj.io/instance-id", "blue"))
	})
	g.Consistently(func(g Gomega) {
		g.Expect(getTCS(g, "tcs-unlabeled").Status.Environments).To(BeEmpty())
	}, 4*time.Second, 500*time.Millisecond).Should(Succeed(), "instance blue must ignore unlabeled objects")
	requireAlive(t)
}

func setInstanceID(t *testing.T, id *string) {
	t.Helper()
	patchConfig(t, func(cc *promoterv1alpha1.ControllerConfiguration) { cc.Spec.InstanceID = id })
}

func setRequeue(t *testing.T, d time.Duration) {
	t.Helper()
	patchConfig(t, func(cc *promoterv1alpha1.ControllerConfiguration) {
		cc.Spec.TimedCommitStatus.WorkQueue.RequeueDuration = metav1.Duration{Duration: d}
	})
}

func patchConfig(t *testing.T, mutate func(*promoterv1alpha1.ControllerConfiguration)) {
	t.Helper()
	NewWithT(t).Eventually(func(g Gomega) {
		var cc promoterv1alpha1.ControllerConfiguration
		g.Expect(env.Client.Get(context.Background(), types.NamespacedName{
			Namespace: harness.ControllerNamespace, Name: harness.ControllerConfigurationName,
		}, &cc)).To(Succeed())
		mutate(&cc)
		g.Expect(env.Client.Update(context.Background(), &cc)).To(Succeed())
	}, timeout, interval).Should(Succeed())
	time.Sleep(time.Second) // let the implementation's view of the configuration catch up
}

// TCS-22: changing publishTo from the default to an explicit empty list is copied to the CommitStatus.
func TestPublishToChangedToEmpty(t *testing.T) {
	name := "tcs-publish-change"
	createPS(t, name, nil, []string{dev}, envState{dev, newSha(), at(time.Now().Add(-time.Minute))})
	createTCS(t, name, name, nil, nil, tcsEnv{dev, time.Second})
	cleanup(t, tcsObj(name), psObj(name))

	eventually(t, "publishTo default", func(g Gomega) {
		g.Expect(getCS(g, csName(name, dev)).Spec.PublishTo).To(HaveValue(Equal([]promoterv1alpha1.CommitStatusPublishTo{"scm"})))
	})
	updateTCS(t, name, func(s *promoterv1alpha1.TimedCommitStatusSpec) {
		s.PublishTo = &[]promoterv1alpha1.CommitStatusPublishTo{}
	})
	eventually(t, "publishTo changed to []", func(g Gomega) {
		cs := getCS(g, csName(name, dev))
		g.Expect(cs.Spec.PublishTo).NotTo(BeNil())
		g.Expect(*cs.Spec.PublishTo).To(BeEmpty())
	})
}
