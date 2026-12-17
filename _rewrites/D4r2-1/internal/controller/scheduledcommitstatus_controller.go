/*
Copyright 2024.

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
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// maxCronOccurrenceSteps caps how many cron occurrences are walked when looking for a covering window start.
const maxCronOccurrenceSteps = 525_600

// cronParser parses standard 5-field cron expressions (minute hour dom month dow).
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ScheduledCommitStatusReconciler reconciles a ScheduledCommitStatus object.
type ScheduledCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates the schedule windows of a ScheduledCommitStatus and reports one CommitStatus per
// configured environment on that environment's proposed hydrated SHA.
func (r *ScheduledCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ScheduledCommitStatus")
	startTime := time.Now()

	var scs promoterv1alpha1.ScheduledCommitStatus
	// Status is written by Server-Side Apply in the deferred handler; never write it here.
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

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	psName := scs.Spec.PromotionStrategyRef.Name
	var ps promoterv1alpha1.PromotionStrategy
	if err = r.Get(ctx, client.ObjectKey{Namespace: scs.Namespace, Name: psName}, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", psName, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}

	commitStatuses, err := r.processEnvironments(ctx, &scs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &scs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&scs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	return ctrl.Result{RequeueAfter: r.calculateRequeueDuration(ctx, &scs)}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ScheduledCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// CleanupOrphanedCommitStatuses lists CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("ScheduledCommitStatus controller: %w", err)
	}

	// The cache is not running yet during setup, so read the configuration directly from the API server.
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
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.ScheduledCommitStatusList](r.Client),
			builder.WithPredicates(scheduledCommitStatusPromotionStrategyPredicate())).
		Named("scheduledcommitstatus").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// processEnvironments evaluates the windows of every configured environment, records the result in the status
// and upserts the child CommitStatus on the environment's proposed hydrated SHA.
func (r *ScheduledCommitStatusReconciler) processEnvironments(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	// Validate that every configured branch exists in the PromotionStrategy before touching status.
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
		return nil, fmt.Errorf("branches not found in PromotionStrategy %q: %s", ps.Name, strings.Join(missing, ", "))
	}

	previousPhases := make(map[string]string, len(scs.Status.Environments))
	for _, envStatus := range scs.Status.Environments {
		previousPhases[envStatus.Branch] = envStatus.Phase
	}
	scs.Status.Environments = make([]promoterv1alpha1.ScheduledEnvironmentStatus, 0, len(scs.Spec.Environments))

	psEnvStatuses := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		psEnvStatuses[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	now := time.Now()
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(scs.Spec.Environments))

	for _, envConfig := range scs.Spec.Environments {
		psEnv, ok := psEnvStatuses[envConfig.Branch]
		if !ok {
			logger.Info("Environment not found in PromotionStrategy status", "branch", envConfig.Branch)
			continue
		}
		proposedSha := psEnv.Proposed.Hydrated.Sha
		if proposedSha == "" {
			logger.Info("No proposed hydrated commit for environment", "branch", envConfig.Branch)
			continue
		}

		allow := mergeWindows(scs.Spec.Allow, envConfig.Allow)
		exclude := mergeWindows(scs.Spec.Exclude, envConfig.Exclude)
		evalResult, err := evaluateWindows(now, allow, exclude, scs.Spec.Timezone)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate windows for environment %q: %w", envConfig.Branch, err)
		}

		scs.Status.Environments = append(scs.Status.Environments, promoterv1alpha1.ScheduledEnvironmentStatus{
			Branch: envConfig.Branch,
			Sha:    proposedSha,
			Phase:  string(evalResult.Phase),
			Active: toWindowStatus(evalResult.Active),
			Next:   toWindowStatus(evalResult.Next),
		})

		cs, err := utils.UpsertCommitStatus(ctx, r.Client, utils.UpsertCommitStatusParams{
			Parent:      scs,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      envConfig.Branch,
			Sha:         proposedSha,
			Key:         scs.Spec.Key,
			Description: evalResult.Message,
			Phase:       evalResult.Phase,
			PublishTo:   scs.Spec.PublishTo,
			FieldOwner:  constants.ScheduledCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", envConfig.Branch, err)
		}
		commitStatuses = append(commitStatuses, cs)

		emitCommitStatusPhaseChangedEvent(r.Recorder, scs, scs.Spec.Key, envConfig.Branch, previousPhases[envConfig.Branch], string(evalResult.Phase))

		logger.Info("Processed environment schedule gate",
			"branch", envConfig.Branch,
			"proposedSha", proposedSha,
			"phase", evalResult.Phase,
			"message", evalResult.Message)
	}

	return commitStatuses, nil
}

// toWindowStatus converts an evaluated window into its API representation, normalizing the transition to UTC.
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

// calculateRequeueDuration requeues just after the earliest known window transition, or falls back to the
// configured default requeue duration when no transition is known.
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

// scheduledCommitStatusPromotionStrategyPredicate limits the PromotionStrategy watch to updates this gate can act
// on: the strategy's spec (covered by the generation), the set of status environments and each environment's
// proposed hydrated commit. Creates, deletes and generic events pass unchanged.
//
//nolint:dupl // Each gate keeps its own copy so the fields it depends on are visible where it is wired.
func scheduledCommitStatusPromotionStrategyPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPS, okOld := e.ObjectOld.(*promoterv1alpha1.PromotionStrategy)
			newPS, okNew := e.ObjectNew.(*promoterv1alpha1.PromotionStrategy)
			if !okOld || !okNew || oldPS.Generation != newPS.Generation {
				return true
			}
			oldEnvs, newEnvs := oldPS.Status.Environments, newPS.Status.Environments
			if len(oldEnvs) != len(newEnvs) {
				return true
			}
			oldByBranch := make(map[string]promoterv1alpha1.EnvironmentStatus, len(oldEnvs))
			for _, env := range oldEnvs {
				oldByBranch[env.Branch] = env
			}
			for _, env := range newEnvs {
				oldEnv, ok := oldByBranch[env.Branch]
				if !ok || !equality.Semantic.DeepEqual(oldEnv.Proposed.Hydrated, env.Proposed.Hydrated) {
					return true
				}
			}
			return false
		},
	}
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
	at      time.Time
	allow   string
	exclude string
}

// mergeWindows combines global and per-environment windows, global first.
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
	schedule cron.Schedule
	location *time.Location
}

// parseWindow validates a window's duration, cron expression and timezone (in that order).
func parseWindow(kind string, w promoterv1alpha1.CronWindow, defaultTimezone string) (parsedWindow, error) {
	d := w.Duration.Duration
	if d <= 0 {
		return parsedWindow{}, fmt.Errorf("%s cron %q has non-positive duration %s", kind, w.Cron, d.String())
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
	return parsedWindow{cron: w.Cron, duration: d, schedule: sched, location: loc}, nil
}

// coveringStart returns the latest occurrence s of the window with s <= now < s+duration, if any.
func (w parsedWindow) coveringStart(localNow time.Time) (time.Time, bool) {
	steps := min(int(w.duration.Minutes())+1, maxCronOccurrenceSteps)
	var start time.Time
	found := false
	c := w.schedule.Next(localNow.Add(-w.duration))
	for i := 0; i < steps && !c.IsZero() && !c.After(localNow); i++ {
		if c.Add(w.duration).After(localNow) {
			start = c
			found = true
		}
		next := w.schedule.Next(c)
		if !next.After(c) {
			break
		}
		c = next
	}
	return start, found
}

// earliestCandidate returns the earliest candidate; ties go to the earlier-added one.
func earliestCandidate(candidates []transitionCandidate) *windowInfo {
	if len(candidates) == 0 {
		return nil
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.at.Before(best.at) {
			best = c
		}
	}
	t := best.at
	return &windowInfo{Allow: best.allow, Exclude: best.exclude, Transition: &t}
}

// evaluateWindows evaluates allow and exclude windows at now. Exclusions override allow windows; with no allow
// windows the environment operates in exclusion-only mode.
func evaluateWindows(now time.Time, allow, exclude []promoterv1alpha1.CronWindow, defaultTimezone string) (windowEvalResult, error) {
	var candidates []transitionCandidate

	// Exclusions first.
	var activeExclude string
	var excludeEnd time.Time
	excludeActive := false
	for _, w := range exclude {
		pw, err := parseWindow("exclude", w, defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		localNow := now.In(pw.location)
		if start, ok := pw.coveringStart(localNow); ok {
			end := start.Add(pw.duration)
			if !excludeActive || end.After(excludeEnd) {
				excludeActive = true
				excludeEnd = end
				activeExclude = pw.cron
			}
			continue
		}
		if next := pw.schedule.Next(localNow); !next.IsZero() {
			candidates = append(candidates, transitionCandidate{at: next, exclude: pw.cron})
		}
	}

	if excludeActive {
		activeEnd := excludeEnd
		nextEnd := excludeEnd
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
			Next:    earliestCandidate(candidates),
		}, nil
	}

	var activeAllow string
	var allowEnd time.Time
	allowActive := false
	var nearestStart time.Time
	var nearestCron string
	haveNearest := false
	for _, w := range allow {
		pw, err := parseWindow("allow", w, defaultTimezone)
		if err != nil {
			return windowEvalResult{}, err
		}
		localNow := now.In(pw.location)
		if start, ok := pw.coveringStart(localNow); ok {
			end := start.Add(pw.duration)
			candidates = append(candidates, transitionCandidate{at: end, allow: pw.cron})
			if !allowActive || end.After(allowEnd) {
				allowActive = true
				allowEnd = end
				activeAllow = pw.cron
			}
			continue
		}
		if next := pw.schedule.Next(localNow); !next.IsZero() {
			if !haveNearest || next.Before(nearestStart) {
				haveNearest = true
				nearestStart = next
				nearestCron = pw.cron
			}
		}
	}

	if allowActive {
		end := allowEnd
		return windowEvalResult{
			Phase:   promoterv1alpha1.CommitPhaseSuccess,
			Message: fmt.Sprintf("Promotion allowed (inside window: cron %s)", activeAllow),
			Active:  &windowInfo{Allow: activeAllow, Transition: &end},
			Next:    earliestCandidate(candidates),
		}, nil
	}

	if haveNearest {
		candidates = append(candidates, transitionCandidate{at: nearestStart, allow: nearestCron})
	}
	return windowEvalResult{
		Phase:   promoterv1alpha1.CommitPhasePending,
		Message: "Promotion blocked (outside all allow windows)",
		Next:    earliestCandidate(candidates),
	}, nil
}
