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
	"time"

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

// TimedCommitStatusReconciler reconciles a TimedCommitStatus object.
type TimedCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates the soak-time gate of every configured environment of a TimedCommitStatus.
func (r *TimedCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling TimedCommitStatus")
	startTime := time.Now()

	var tcs promoterv1alpha1.TimedCommitStatus
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &tcs, r.Client, r.Recorder, constants.TimedCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &tcs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("TimedCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get TimedCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&tcs)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psName := tcs.Spec.PromotionStrategyRef.Name
	if err = r.Get(ctx, client.ObjectKey{Namespace: tcs.Namespace, Name: psName}, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", psName, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}

	upserted, err := r.processEnvironments(ctx, &tcs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &tcs, upserted); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&tcs, promoterConditions.CommitStatusesNotReady, upserted...)

	return ctrl.Result{RequeueAfter: r.calculateRequeueDuration(ctx, &tcs)}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TimedCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// CleanupOrphanedCommitStatuses lists child CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("TimedCommitStatus controller: %w", err)
	}

	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.TimedCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get TimedCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.TimedCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get TimedCommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.TimedCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.TimedCommitStatusList](r.Client),
			builder.WithPredicates(timedCommitStatusPromotionStrategyPredicate())).
		Named("timedcommitstatus").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create TimedCommitStatus controller: %w", err)
	}
	return nil
}

// processEnvironments rebuilds tcs.Status.Environments and upserts one CommitStatus per evaluated environment.
func (r *TimedCommitStatusReconciler) processEnvironments(ctx context.Context, tcs *promoterv1alpha1.TimedCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	previousPhases := make(map[string]string, len(tcs.Status.Environments))
	for _, env := range tcs.Status.Environments {
		previousPhases[env.Branch] = env.Phase
	}

	psEnvs := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		psEnvs[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	tcs.Status.Environments = []promoterv1alpha1.TimedCommitStatusEnvironmentsStatus{}
	upserted := make([]*promoterv1alpha1.CommitStatus, 0, len(tcs.Spec.Environments))

	for _, envConfig := range tcs.Spec.Environments {
		psEnv, ok := psEnvs[envConfig.Branch]
		if !ok {
			logger.Info("Environment not found in PromotionStrategy status", "branch", envConfig.Branch)
			continue
		}
		activeHydrated := psEnv.Active.Hydrated
		if activeHydrated.Sha == "" || activeHydrated.CommitTime.IsZero() {
			logger.Info("No active hydrated commit for environment", "branch", envConfig.Branch)
			continue
		}

		required := envConfig.Duration.Duration
		elapsed := time.Since(activeHydrated.CommitTime.Time)
		remaining := max(required-elapsed, 0)

		phase := promoterv1alpha1.CommitPhasePending
		description := fmt.Sprintf("Waiting for %s duration gate to complete on %s environment", required.String(), envConfig.Branch)
		if elapsed >= required {
			phase = promoterv1alpha1.CommitPhaseSuccess
			description = fmt.Sprintf("Time-based gate requirement met for %s environment", envConfig.Branch)
			remaining = 0
		}

		tcs.Status.Environments = append(tcs.Status.Environments, promoterv1alpha1.TimedCommitStatusEnvironmentsStatus{
			Branch:                  envConfig.Branch,
			Sha:                     activeHydrated.Sha,
			CommitTime:              activeHydrated.CommitTime,
			RequiredDuration:        envConfig.Duration,
			Phase:                   string(phase),
			AtMostDurationRemaining: metav1.Duration{Duration: remaining},
		})

		cs, err := utils.UpsertCommitStatus(ctx, r.Client, utils.UpsertCommitStatusParams{
			Parent:      tcs,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      envConfig.Branch,
			Sha:         activeHydrated.Sha,
			Key:         tcs.Spec.CommitStatusKey(), //nolint:staticcheck // Supports resources created without spec.key defaulting.
			Description: description,
			Phase:       phase,
			PublishTo:   tcs.Spec.PublishTo,
			FieldOwner:  constants.TimedCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", envConfig.Branch, err)
		}
		upserted = append(upserted, cs)

		// Intentionally the raw spec.key (may be empty), not the defaulted key.
		emitCommitStatusPhaseChangedEvent(r.Recorder, tcs, tcs.Spec.Key, envConfig.Branch, previousPhases[envConfig.Branch], string(phase))

		logger.Info("Processed timed gate for environment",
			"branch", envConfig.Branch,
			"sha", activeHydrated.Sha,
			"phase", phase,
			"elapsed", elapsed,
			"remaining", remaining)
	}

	return upserted, nil
}

// calculateRequeueDuration returns one minute while any environment is still pending, otherwise the
// configured default requeue duration (one hour if it cannot be read).
func (r *TimedCommitStatusReconciler) calculateRequeueDuration(ctx context.Context, tcs *promoterv1alpha1.TimedCommitStatus) time.Duration {
	for _, env := range tcs.Status.Environments {
		if env.Phase == string(promoterv1alpha1.CommitPhasePending) && env.AtMostDurationRemaining.Duration > 0 {
			return time.Minute
		}
	}

	d, err := settings.GetRequeueDuration[promoterv1alpha1.TimedCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get default requeue duration, using 1 hour")
		return time.Hour
	}
	return d
}

// timedCommitStatusPromotionStrategyPredicate limits the PromotionStrategy watch to updates this gate can act on:
// spec changes (generation), environments being added or removed, and changes of an environment's active
// hydrated commit. Creates, deletes and generic events pass unchanged.
//
//nolint:dupl // Each gate keeps its own copy so the fields it depends on are visible where it is wired.
func timedCommitStatusPromotionStrategyPredicate() predicate.Funcs {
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
				if !ok || !equality.Semantic.DeepEqual(oldEnv.Active.Hydrated, env.Active.Hydrated) {
					return true
				}
			}
			return false
		},
	}
}
