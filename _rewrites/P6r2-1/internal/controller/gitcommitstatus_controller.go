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
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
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
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// GitCommitStatusReconciler reconciles a GitCommitStatus object.
type GitCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// expressionCache caches compiled programs keyed by expression text.
	expressionCache sync.Map
}

// CommitData is the value bound to the expression variable `Commit`.
type CommitData struct {
	Trailers map[string][]string `expr:"Trailers"`
	SHA      string              `expr:"SHA"`
	Subject  string              `expr:"Subject"`
	Body     string              `expr:"Body"`
	Author   string              `expr:"Author"`
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates the GitCommitStatus expression against the commit metadata of each applicable
// environment and reports the result as a CommitStatus on the environment's proposed hydrated SHA.
func (r *GitCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling GitCommitStatus")
	startTime := time.Now()

	var gcs promoterv1alpha1.GitCommitStatus
	// Status is applied via Server-Side Apply by HandleReconciliationResult. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &gcs, r.Client, r.Recorder, constants.GitCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &gcs, &client.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("GitCommitStatus not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get GitCommitStatus")
		return ctrl.Result{}, fmt.Errorf("failed to get GitCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&gcs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: gcs.Namespace, Name: gcs.Spec.PromotionStrategyRef.Name}
	if err := r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", gcs.Spec.PromotionStrategyRef.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", gcs.Spec.PromotionStrategyRef.Name, err)
	}

	commitStatuses, err := r.processEnvironments(ctx, &gcs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &gcs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&gcs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.GitCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration for GitCommitStatus %q: %w", gcs.Name, err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GitCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// CleanupOrphanedCommitStatuses lists CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("GitCommitStatus controller: %w", err)
	}

	// The cache is not started during setup, so read configuration directly from the API server.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.GitCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get GitCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.GitCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get GitCommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.GitCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.GitCommitStatusList](r.Client),
			builder.WithPredicates(gitCommitStatusPromotionStrategyPredicate())).
		Named("gitcommitstatus").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// processEnvironments evaluates the expression for every applicable environment, rebuilds
// status.environments and upserts one CommitStatus per environment on its proposed hydrated SHA.
func (r *GitCommitStatusReconciler) processEnvironments(ctx context.Context, gcs *promoterv1alpha1.GitCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	applicableEnvs := utils.GetApplicableEnvironments(ps, gcs.Spec.Key, constants.CommitRefProposed)

	// Snapshot the previous phases so phase-change events stay transition-only.
	previousPhases := make(map[string]string, len(gcs.Status.Environments))
	for _, env := range gcs.Status.Environments {
		previousPhases[env.Branch] = env.Phase
	}

	envStatusByBranch := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		envStatusByBranch[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	gcs.Status.Environments = make([]promoterv1alpha1.GitCommitStatusEnvironmentStatus, 0, len(applicableEnvs))
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(applicableEnvs))

	for _, env := range applicableEnvs {
		branch := env.Branch
		envStatus, found := envStatusByBranch[branch]
		if !found {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", branch)
		}

		proposedSha := envStatus.Proposed.Hydrated.Sha
		activeSha := envStatus.Active.Hydrated.Sha

		targetState := envStatus.Active.Hydrated
		targetedSha := activeSha
		if gcs.Spec.Target == constants.CommitRefProposed {
			targetState = envStatus.Proposed.Hydrated
			targetedSha = proposedSha
		}

		if targetedSha == "" {
			return nil, fmt.Errorf("commit SHA not yet available for branch %q (target %q)", branch, gcs.Spec.Target)
		}

		commitData, err := r.getCommitData(ctx, targetedSha, targetState)
		if err != nil {
			return nil, fmt.Errorf("failed to get commit data for branch %q: %w", branch, err)
		}

		passed, err := r.evaluateExpression(gcs.Spec.Expression, commitData)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate expression for branch %q: %w", branch, err)
		}

		phase := promoterv1alpha1.CommitPhaseFailure
		if passed {
			phase = promoterv1alpha1.CommitPhaseSuccess
		}
		expressionResult := passed

		gcs.Status.Environments = append(gcs.Status.Environments, promoterv1alpha1.GitCommitStatusEnvironmentStatus{
			Branch:              branch,
			ProposedHydratedSha: proposedSha,
			ActiveHydratedSha:   activeSha,
			TargetedSha:         targetedSha,
			Phase:               string(phase),
			ExpressionResult:    &expressionResult,
		})

		cs, err := utils.UpsertCommitStatus(ctx, r.Client, utils.UpsertCommitStatusParams{
			Parent:      gcs,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      branch,
			Sha:         proposedSha,
			Key:         gcs.Spec.Key,
			Description: gcs.Spec.Description,
			Phase:       phase,
			PublishTo:   gcs.Spec.PublishTo,
			FieldOwner:  constants.GitCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", branch, err)
		}
		commitStatuses = append(commitStatuses, cs)

		// Emit only after the upsert succeeded so the event describes persisted state.
		emitCommitStatusPhaseChangedEvent(r.Recorder, gcs, gcs.Spec.Key, branch, previousPhases[branch], string(phase))

		logger.Info("Evaluated git commit expression",
			"branch", branch,
			"target", gcs.Spec.Target,
			"targetedSha", targetedSha,
			"proposedSha", proposedSha,
			"phase", phase)
	}

	return commitStatuses, nil
}

// getCommitData builds the expression input from the commit metadata recorded in the PromotionStrategy status.
func (r *GitCommitStatusReconciler) getCommitData(ctx context.Context, sha string, state promoterv1alpha1.CommitShaState) (*CommitData, error) {
	trailers, err := git.ParseTrailersFromMessage(ctx, state.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse trailers: %w", err)
	}
	return &CommitData{
		Trailers: trailers,
		SHA:      sha,
		Subject:  state.Subject,
		Body:     state.Body,
		Author:   state.Author,
	}, nil
}

// getCompiledExpression returns the compiled program for the expression, compiling and caching it on first use.
func (r *GitCommitStatusReconciler) getCompiledExpression(expression string) (*vm.Program, error) {
	if cached, ok := r.expressionCache.Load(expression); ok {
		if program, ok := cached.(*vm.Program); ok {
			return program, nil
		}
	}

	program, err := expr.Compile(expression,
		expr.Env(map[string]any{"Commit": (*CommitData)(nil)}),
		expr.AsBool())
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}

	actual, _ := r.expressionCache.LoadOrStore(expression, program)
	if p, ok := actual.(*vm.Program); ok {
		return p, nil
	}
	return program, nil
}

// evaluateExpression runs the expression against the commit data and returns its boolean result.
func (r *GitCommitStatusReconciler) evaluateExpression(expression string, commitData *CommitData) (bool, error) {
	program, err := r.getCompiledExpression(expression)
	if err != nil {
		return false, err
	}

	output, err := expr.Run(program, map[string]any{"Commit": commitData})
	if err != nil {
		return false, fmt.Errorf("failed to run expression: %w", err)
	}

	result, ok := output.(bool)
	if !ok {
		return false, errors.New("expression did not return a boolean")
	}
	return result, nil
}

// gitCommitStatusPromotionStrategyPredicate limits the PromotionStrategy watch to updates this gate can act on:
// spec changes (generation), the set of environments in status, and the active or proposed hydrated commit
// of any environment (whose metadata the expression reads and whose proposed SHA the CommitStatus is reported on).
// Creates, deletes and generic events pass unchanged.
//
//nolint:dupl // Each gate keeps its own copy so the fields it depends on are visible where it is wired.
func gitCommitStatusPromotionStrategyPredicate() predicate.Funcs {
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
				if !ok ||
					!equality.Semantic.DeepEqual(oldEnv.Active.Hydrated, env.Active.Hydrated) ||
					!equality.Semantic.DeepEqual(oldEnv.Proposed.Hydrated, env.Proposed.Hydrated) {
					return true
				}
			}
			return false
		},
	}
}
