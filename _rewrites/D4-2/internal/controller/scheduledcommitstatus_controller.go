/*
Copyright 2026.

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

// maxCronOccurrenceSteps caps the number of cron occurrences walked when looking for a covering occurrence.
const maxCronOccurrenceSteps = 525_600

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

// Reconcile evaluates the configured cron windows for each environment and reports a CommitStatus
// on each environment's proposed hydrated SHA.
func (r *ScheduledCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ScheduledCommitStatus")
	startTime := time.Now()

	var scs promoterv1alpha1.ScheduledCommitStatus
	// Status is applied via Server-Side Apply by the deferred handler. Never write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &scs, r.Client, r.Recorder, constants.ScheduledCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &scs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ScheduledCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ScheduledCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&scs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: scs.Namespace, Name: scs.Spec.PromotionStrategyRef.Name}
	if err := r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", psKey.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", psKey.Name, err)
	}

	// Validate that every configured branch exists in the PromotionStrategy.
	psBranches := make(map[string]struct{}, len(ps.Spec.Environments))
	for _, env := range ps.Spec.Environments {
		psBranches[env.Branch] = struct{}{}
	}
	var missing []string
	for _, env := range scs.Spec.Environments {
		if _, ok := psBranches[env.Branch]; !ok {
			missing = append(missing, env.Branch)
		}
	}
	if len(missing) > 0 {
		return ctrl.Result{}, fmt.Errorf("branches not found in PromotionStrategy %q: %s", ps.Name, strings.Join(missing, ", "))
	}

	transitioned, commitStatuses, err := r.processEnvironments(ctx, &scs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &scs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&scs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitioned, "scheduled window transition")

	return ctrl.Result{RequeueAfter: r.calculateRequeueDuration(ctx, &scs)}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ScheduledCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The cache is not started yet, so use the Direct (uncached) settings readers.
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

// processEnvironments evaluates the windows of each configured environment, records the per-environment
// status and upserts the child CommitStatus on the proposed hydrated SHA. It returns the branches that
// transitioned to success and the CommitStatus objects that were upserted.
func (r *ScheduledCommitStatusReconciler) processEnvironments(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]string, []*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	previousPhases := make(map[string]string, len(scs.Status.Environments))
	for _, env := range scs.Status.Environments {
		previousPhases[env.Branch] = env.Phase
	}
	scs.Status.Environments = []promoterv1alpha1.ScheduledEnvironmentStatus{}

	psEnvStatuses := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		psEnvStatuses[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	now := time.Now()
	transitioned := []string{}
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(scs.Spec.Environments))

	for _, env := range scs.Spec.Environments {
		psEnv, ok := psEnvStatuses[env.Branch]
		if !ok {
			logger.Info("Environment not found in PromotionStrategy status", "branch", env.Branch)
			continue
		}
		proposedSha := psEnv.Proposed.Hydrated.Sha
		if proposedSha == "" {
			logger.Info("No proposed hydrated commit for environment", "branch", env.Branch)
			continue
		}

		allow := mergeWindows(scs.Spec.Allow, env.Allow)
		exclude := mergeWindows(scs.Spec.Exclude, env.Exclude)
		evalResult, err := evaluateWindows(now, allow, exclude, scs.Spec.Timezone)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to evaluate windows for environment %q: %w", env.Branch, err)
		}

		scs.Status.Environments = append(scs.Status.Environments, promoterv1alpha1.ScheduledEnvironmentStatus{
			Branch: env.Branch,
			Sha:    proposedSha,
			Phase:  string(evalResult.Phase),
			Active: toWindowStatus(evalResult.Active),
			Next:   toWindowStatus(evalResult.Next),
		})

		cs, err := utils.UpsertCommitStatus(ctx, r.Client, utils.UpsertCommitStatusParams{
			Parent:      scs,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      env.Branch,
			Sha:         proposedSha,
			Key:         scs.Spec.Key,
			Description: evalResult.Message,
			Phase:       evalResult.Phase,
			PublishTo:   scs.Spec.PublishTo,
			FieldOwner:  constants.ScheduledCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", env.Branch, err)
		}
		commitStatuses = append(commitStatuses, cs)

		previousPhase := previousPhases[env.Branch]
		newPhase := string(evalResult.Phase)
		emitCommitStatusPhaseChangedEvent(r.Recorder, scs, scs.Spec.Key, env.Branch, previousPhase, newPhase)

		if previousPhase != string(promoterv1alpha1.CommitPhaseSuccess) && newPhase == string(promoterv1alpha1.CommitPhaseSuccess) {
			transitioned = append(transitioned, env.Branch)
			logger.Info("Scheduled window transitioned to success", "branch", env.Branch, "sha", proposedSha)
		}

		logger.Info("Processed environment scheduled gate",
			"branch", env.Branch,
			"proposedSha", proposedSha,
			"phase", evalResult.Phase,
			"message", evalResult.Message)
	}

	return transitioned, commitStatuses, nil
}

// toWindowStatus converts an internal windowInfo into the API WindowStatus (nil stays nil).
func toWindowStatus(info *windowInfo) *promoterv1alpha1.WindowStatus {
	if info == nil {
		return nil
	}
	ws := &promoterv1alpha1.WindowStatus{
		Allow:   info.Allow,
		Exclude: info.Exclude,
	}
	if info.Transition != nil {
		ws.Transition = &metav1.Time{Time: info.Transition.UTC()}
	}
	return ws
}

// calculateRequeueDuration requeues shortly after the earliest known window transition, falling back to
// the configured default requeue duration when no transition is known.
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

// parsedWindow is a validated window with its schedule and location.
type parsedWindow struct {
	cron     string
	duration time.Duration
	sched    cron.Schedule
	loc      *time.Location
}

// parseWindow validates a window. kind is "allow" or "exclude" and is used in error messages.
func parseWindow(kind string, w promoterv1alpha1.CronWindow, defaultTimezone string) (parsedWindow, error) {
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
	return parsedWindow{cron: w.Cron, duration: d, sched: sched, loc: loc}, nil
}

// coveringStart returns the latest occurrence s of the window with s <= now < s+duration.
func (p parsedWindow) coveringStart(now time.Time) (time.Time, bool) {
	steps := int64(p.duration/time.Minute) + 1
	if steps > maxCronOccurrenceSteps {
		steps = maxCronOccurrenceSteps
	}
	var start time.Time
	found := false
	c := p.sched.Next(now.Add(-p.duration))
	for i := int64(0); i < steps && !c.IsZero() && !c.After(now); i++ {
		if c.Add(p.duration).After(now) {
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

// earliestCandidate returns the candidate with the smallest time; earlier-added candidates win ties.
func earliestCandidate(candidates []transitionCandidate) *transitionCandidate {
	var best *transitionCandidate
	for i := range candidates {
		if best == nil || candidates[i].time.Before(best.time) {
			best = &candidates[i]
		}
	}
	return best
}

// candidateInfo converts a candidate into a windowInfo (nil stays nil).
func candidateInfo(c *transitionCandidate) *windowInfo {
	if c == nil {
		return nil
	}
	t := c.time
	return &windowInfo{Transition: &t, Allow: c.allow, Exclude: c.exclude}
}

// evaluateWindows evaluates allow/exclude windows at now.
func evaluateWindows(now time.Time, allow, exclude []promoterv1alpha1.CronWindow, defaultTimezone string) (windowEvalResult, error) {
	var candidates []transitionCandidate

	// Exclusions first: they override everything.
	var activeExclude string
	var activeExcludeEnd time.Time
	excludeActive := false
	for _, w := range exclude {
		p, err := parseWindow("exclude", w, defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		localNow := now.In(p.loc)
		if start, ok := p.coveringStart(localNow); ok {
			end := start.Add(p.duration)
			if !excludeActive || end.After(activeExcludeEnd) {
				excludeActive = true
				activeExclude = p.cron
				activeExcludeEnd = end
			}
			continue
		}
		if next := p.sched.Next(localNow); !next.IsZero() {
			candidates = append(candidates, transitionCandidate{time: next, exclude: p.cron})
		}
	}

	if excludeActive {
		activeEnd := activeExcludeEnd
		nextEnd := activeExcludeEnd
		return windowEvalResult{
			Phase:   promoterv1alpha1.CommitPhasePending,
			Message: fmt.Sprintf("Promotion blocked by exclusion window (cron: %s)", activeExclude),
			Active:  &windowInfo{Exclude: activeExclude, Transition: &activeEnd},
			Next:    &windowInfo{Exclude: activeExclude, Transition: &nextEnd},
		}, nil
	}

	if len(allow) == 0 {
		return windowEvalResult{
			Phase:   promoterv1alpha1.CommitPhaseSuccess,
			Message: "Promotion allowed (no active exclusion)",
			Next:    candidateInfo(earliestCandidate(candidates)),
		}, nil
	}

	var activeAllow string
	var activeAllowEnd time.Time
	allowActive := false
	var nearestStart *transitionCandidate
	for _, w := range allow {
		p, err := parseWindow("allow", w, defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		localNow := now.In(p.loc)
		if start, ok := p.coveringStart(localNow); ok {
			end := start.Add(p.duration)
			candidates = append(candidates, transitionCandidate{time: end, allow: p.cron})
			if !allowActive || end.After(activeAllowEnd) {
				allowActive = true
				activeAllow = p.cron
				activeAllowEnd = end
			}
			continue
		}
		if next := p.sched.Next(localNow); !next.IsZero() {
			if nearestStart == nil || next.Before(nearestStart.time) {
				nearestStart = &transitionCandidate{time: next, allow: p.cron}
			}
		}
	}

	if allowActive {
		end := activeAllowEnd
		return windowEvalResult{
			Phase:   promoterv1alpha1.CommitPhaseSuccess,
			Message: fmt.Sprintf("Promotion allowed (inside window: cron %s)", activeAllow),
			Active:  &windowInfo{Allow: activeAllow, Transition: &end},
			Next:    candidateInfo(earliestCandidate(candidates)),
		}, nil
	}

	if nearestStart != nil {
		candidates = append(candidates, *nearestStart)
	}
	return windowEvalResult{
		Phase:   promoterv1alpha1.CommitPhasePending,
		Message: "Promotion blocked (outside all allow windows)",
		Next:    candidateInfo(earliestCandidate(candidates)),
	}, nil
}
