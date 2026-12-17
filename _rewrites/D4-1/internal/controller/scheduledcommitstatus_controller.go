/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// maxCronOccurrences caps how many cron occurrences are walked when looking for a covering window.
const maxCronOccurrences = 525_600

// cronParser parses standard 5-field cron expressions (minute hour dom month dow).
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ScheduledCommitStatusReconciler reconciles a ScheduledCommitStatus object.
type ScheduledCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
	EnqueueCTP  CTPEnqueueFunc // may be nil
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates the scheduled windows of a ScheduledCommitStatus and reports one CommitStatus per
// configured environment on its proposed hydrated SHA.
//
//nolint:dupl // Gate controllers share the same reconciliation skeleton by design.
func (r *ScheduledCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ScheduledCommitStatus")
	startTime := time.Now()

	var scs promoterv1alpha1.ScheduledCommitStatus
	// Status is applied via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &scs, r.Client, r.Recorder, constants.ScheduledCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &scs, &client.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ScheduledCommitStatus not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get ScheduledCommitStatus")
		return ctrl.Result{}, fmt.Errorf("failed to get ScheduledCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&scs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: scs.Namespace, Name: scs.Spec.PromotionStrategyRef.Name}
	if err = r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Error(err, "referenced PromotionStrategy not found", "promotionStrategy", scs.Spec.PromotionStrategyRef.Name)
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", scs.Spec.PromotionStrategyRef.Name, err)
		}
		logger.Error(err, "failed to get PromotionStrategy")
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", scs.Spec.PromotionStrategyRef.Name, err)
	}

	// Validate that every configured branch exists in the PromotionStrategy.
	if err = validateScheduledBranches(&scs, &ps); err != nil {
		return ctrl.Result{}, err
	}

	transitioned, commitStatuses, err := r.processEnvironments(ctx, &scs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &scs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&scs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitioned, "scheduled window transition")

	return ctrl.Result{RequeueAfter: r.calculateRequeueDuration(ctx, &scs)}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ScheduledCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods: the cache is not started during SetupWithManager.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ScheduledCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ScheduledCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ScheduledCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ScheduledCommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ScheduledCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.ScheduledCommitStatusList](r.Client)).
		Named("scheduledcommitstatus").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// validateScheduledBranches returns an error listing every spec environment branch that is not an
// environment of the PromotionStrategy, in spec order.
func validateScheduledBranches(scs *promoterv1alpha1.ScheduledCommitStatus, ps *promoterv1alpha1.PromotionStrategy) error {
	known := make(map[string]struct{}, len(ps.Spec.Environments))
	for _, env := range ps.Spec.Environments {
		known[env.Branch] = struct{}{}
	}
	var missing []string
	for _, env := range scs.Spec.Environments {
		if _, ok := known[env.Branch]; !ok {
			missing = append(missing, env.Branch)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("branches not found in PromotionStrategy %q: %s", ps.Name, strings.Join(missing, ", "))
	}
	return nil
}

// processEnvironments evaluates the windows of every configured environment, records the result in
// status and upserts the child CommitStatus. It returns the branches that transitioned to success and
// the CommitStatus objects that were upserted.
func (r *ScheduledCommitStatusReconciler) processEnvironments(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]string, []*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	transitioned := []string{}
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(scs.Spec.Environments))

	previousPhases := make(map[string]string, len(scs.Status.Environments))
	for _, env := range scs.Status.Environments {
		previousPhases[env.Branch] = env.Phase
	}
	scs.Status.Environments = make([]promoterv1alpha1.ScheduledEnvironmentStatus, 0, len(scs.Spec.Environments))

	envStatusMap := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		envStatusMap[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	now := time.Now()

	for _, envConfig := range scs.Spec.Environments {
		envStatus, found := envStatusMap[envConfig.Branch]
		if !found {
			logger.Info("Environment not found in PromotionStrategy status", "branch", envConfig.Branch)
			continue
		}
		proposedSha := envStatus.Proposed.Hydrated.Sha
		if proposedSha == "" {
			logger.Info("No proposed hydrated commit in environment", "branch", envConfig.Branch)
			continue
		}

		allow := mergeWindows(scs.Spec.Allow, envConfig.Allow)
		exclude := mergeWindows(scs.Spec.Exclude, envConfig.Exclude)
		res, err := evaluateWindows(now, allow, exclude, scs.Spec.Timezone)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to evaluate windows for environment %q: %w", envConfig.Branch, err)
		}

		scs.Status.Environments = append(scs.Status.Environments, promoterv1alpha1.ScheduledEnvironmentStatus{
			Branch: envConfig.Branch,
			Sha:    proposedSha,
			Phase:  string(res.Phase),
			Active: toWindowStatus(res.Active),
			Next:   toWindowStatus(res.Next),
		})

		cs, err := utils.UpsertCommitStatus(ctx, r.Client, utils.UpsertCommitStatusParams{
			Parent:      scs,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      envConfig.Branch,
			Sha:         proposedSha,
			Key:         scs.Spec.Key,
			Description: res.Message,
			Phase:       res.Phase,
			PublishTo:   scs.Spec.PublishTo,
			FieldOwner:  constants.ScheduledCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", envConfig.Branch, err)
		}
		commitStatuses = append(commitStatuses, cs)

		previousPhase := previousPhases[envConfig.Branch]
		emitCommitStatusPhaseChangedEvent(r.Recorder, scs, scs.Spec.Key, envConfig.Branch, previousPhase, string(res.Phase))

		if previousPhase != string(promoterv1alpha1.CommitPhaseSuccess) && res.Phase == promoterv1alpha1.CommitPhaseSuccess {
			transitioned = append(transitioned, envConfig.Branch)
			logger.Info("Scheduled gate transitioned to success", "branch", envConfig.Branch, "sha", proposedSha)
		}

		logger.Info("Processed environment scheduled gate",
			"branch", envConfig.Branch,
			"proposedSha", proposedSha,
			"phase", res.Phase,
			"message", res.Message)
	}

	return transitioned, commitStatuses, nil
}

// toWindowStatus converts an evaluator windowInfo into the API WindowStatus.
func toWindowStatus(info *windowInfo) *promoterv1alpha1.WindowStatus {
	if info == nil {
		return nil
	}
	ws := &promoterv1alpha1.WindowStatus{Allow: info.Allow, Exclude: info.Exclude}
	if info.Transition != nil {
		ws.Transition = &metav1.Time{Time: info.Transition.UTC()}
	}
	return ws
}

// calculateRequeueDuration requeues just after the earliest known window transition, or falls back
// to the configured default requeue duration.
func (r *ScheduledCommitStatusReconciler) calculateRequeueDuration(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus) time.Duration {
	logger := log.FromContext(ctx)

	var earliest *time.Time
	consider := func(ws *promoterv1alpha1.WindowStatus) {
		if ws == nil || ws.Transition == nil {
			return
		}
		t := ws.Transition.Time
		if earliest == nil || t.Before(*earliest) {
			earliest = &t
		}
	}
	for i := range scs.Status.Environments {
		consider(scs.Status.Environments[i].Active)
		consider(scs.Status.Environments[i].Next)
	}

	if earliest != nil {
		d := time.Until(*earliest)
		if d <= 0 {
			return time.Second
		}
		return d + time.Second
	}

	defaultDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ScheduledCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		logger.Error(err, "failed to get default requeue duration, using 1 hour")
		return time.Hour
	}
	return defaultDuration
}

// windowEvalResult holds the result of evaluating scheduled windows for an environment.
type windowEvalResult struct {
	Active  *windowInfo
	Next    *windowInfo
	Phase   promoterv1alpha1.CommitStatusPhase
	Message string
}

// windowInfo describes a single window state (active or upcoming).
type windowInfo struct {
	Transition *time.Time
	Allow      string
	Exclude    string
}

// transitionCandidate is a possible next state change.
type transitionCandidate struct {
	time    time.Time
	allow   string
	exclude string
}

// mergeWindows combines global and per-environment windows.
func mergeWindows(global, local []promoterv1alpha1.CronWindow) []promoterv1alpha1.CronWindow {
	if len(global) == 0 {
		return local
	}
	if len(local) == 0 {
		return global
	}
	merged := make([]promoterv1alpha1.CronWindow, 0, len(global)+len(local))
	merged = append(merged, global...)
	merged = append(merged, local...)
	return merged
}

// parsedWindow is a validated window ready for evaluation.
type parsedWindow struct {
	cron     string
	duration time.Duration
	sched    cron.Schedule
	localNow time.Time
}

// parseWindow validates a window; kind is "allow" or "exclude".
func parseWindow(now time.Time, w promoterv1alpha1.CronWindow, kind, defaultTimezone string) (parsedWindow, error) {
	d := w.Duration.Duration
	if d <= 0 {
		return parsedWindow{}, fmt.Errorf("%s cron %q has non-positive duration %s", kind, w.Cron, d)
	}
	sched, err := cronParser.Parse(w.Cron)
	if err != nil {
		return parsedWindow{}, fmt.Errorf("invalid %s cron %q: %w", kind, w.Cron, err)
	}
	tz := w.Timezone
	if tz == "" {
		tz = defaultTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return parsedWindow{}, fmt.Errorf("invalid timezone %q for %s cron %q: %w", tz, kind, w.Cron, err)
	}
	return parsedWindow{cron: w.Cron, duration: d, sched: sched, localNow: now.In(loc)}, nil
}

// coveringStart returns the latest occurrence s of the window with s <= now < s+duration.
func (p parsedWindow) coveringStart() (time.Time, bool) {
	steps := int64(p.duration / time.Minute)
	steps++
	if steps > maxCronOccurrences {
		steps = maxCronOccurrences
	}
	var start time.Time
	found := false
	c := p.sched.Next(p.localNow.Add(-p.duration))
	for i := int64(0); i < steps && !c.IsZero() && !c.After(p.localNow); i++ {
		if c.Add(p.duration).After(p.localNow) {
			start = c
			found = true
		}
		next := p.sched.Next(c)
		if !next.After(c) {
			break
		}
		c = next
	}
	return start, found
}

// earliestCandidate returns the candidate with the smallest time; earlier-added wins ties.
func earliestCandidate(candidates []transitionCandidate) *transitionCandidate {
	var best *transitionCandidate
	for i := range candidates {
		if best == nil || candidates[i].time.Before(best.time) {
			best = &candidates[i]
		}
	}
	return best
}

// candidateInfo converts a candidate into a windowInfo, nil when there is none.
func candidateInfo(c *transitionCandidate) *windowInfo {
	if c == nil {
		return nil
	}
	t := c.time
	return &windowInfo{Allow: c.allow, Exclude: c.exclude, Transition: &t}
}

// evaluateWindows evaluates allow/exclude windows at now.
func evaluateWindows(now time.Time, allow, exclude []promoterv1alpha1.CronWindow, defaultTimezone string) (windowEvalResult, error) {
	var candidates []transitionCandidate

	// Exclusions take precedence.
	var activeExclude string
	var latestExcludeEnd time.Time
	excludeActive := false
	for _, w := range exclude {
		p, err := parseWindow(now, w, "exclude", defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		if start, ok := p.coveringStart(); ok {
			end := start.Add(p.duration)
			if !excludeActive || end.After(latestExcludeEnd) {
				excludeActive = true
				activeExclude = p.cron
				latestExcludeEnd = end
			}
			continue
		}
		if next := p.sched.Next(p.localNow); !next.IsZero() {
			candidates = append(candidates, transitionCandidate{time: next, exclude: p.cron})
		}
	}

	if excludeActive {
		activeEnd := latestExcludeEnd
		nextEnd := latestExcludeEnd
		return windowEvalResult{
			Active:  &windowInfo{Exclude: activeExclude, Transition: &activeEnd},
			Next:    &windowInfo{Exclude: activeExclude, Transition: &nextEnd},
			Phase:   promoterv1alpha1.CommitPhasePending,
			Message: fmt.Sprintf("Promotion blocked by exclusion window (cron: %s)", activeExclude),
		}, nil
	}

	if len(allow) == 0 {
		return windowEvalResult{
			Active:  nil,
			Next:    candidateInfo(earliestCandidate(candidates)),
			Phase:   promoterv1alpha1.CommitPhaseSuccess,
			Message: "Promotion allowed (no active exclusion)",
		}, nil
	}

	var activeAllow string
	var latestAllowEnd time.Time
	allowActive := false
	var nearestStart *transitionCandidate
	for _, w := range allow {
		p, err := parseWindow(now, w, "allow", defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		if start, ok := p.coveringStart(); ok {
			end := start.Add(p.duration)
			candidates = append(candidates, transitionCandidate{time: end, allow: p.cron})
			if !allowActive || end.After(latestAllowEnd) {
				allowActive = true
				activeAllow = p.cron
				latestAllowEnd = end
			}
			continue
		}
		if next := p.sched.Next(p.localNow); !next.IsZero() {
			if nearestStart == nil || next.Before(nearestStart.time) {
				nearestStart = &transitionCandidate{time: next, allow: p.cron}
			}
		}
	}

	if allowActive {
		end := latestAllowEnd
		return windowEvalResult{
			Active:  &windowInfo{Allow: activeAllow, Transition: &end},
			Next:    candidateInfo(earliestCandidate(candidates)),
			Phase:   promoterv1alpha1.CommitPhaseSuccess,
			Message: fmt.Sprintf("Promotion allowed (inside window: cron %s)", activeAllow),
		}, nil
	}

	if nearestStart != nil {
		candidates = append(candidates, *nearestStart)
	}
	return windowEvalResult{
		Active:  nil,
		Next:    candidateInfo(earliestCandidate(candidates)),
		Phase:   promoterv1alpha1.CommitPhasePending,
		Message: "Promotion blocked (outside all allow windows)",
	}, nil
}
