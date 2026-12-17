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
	"sync"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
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

	// EnqueueCTP is a function to enqueue CTP reconcile requests without modifying the CTP object.
	EnqueueCTP CTPEnqueueFunc

	// expressionCache caches compiled programs keyed by expression text.
	expressionCache sync.Map
}

// CommitData is the value bound to the expression variable `Commit`.
// The expr tags define the field names usable in expressions.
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

// Reconcile evaluates the GitCommitStatus expression against commit metadata of every applicable
// environment and reports the result as a CommitStatus on each environment's proposed hydrated SHA.
func (r *GitCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling GitCommitStatus")
	startTime := time.Now()

	var gcs promoterv1alpha1.GitCommitStatus
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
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

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&gcs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{
		Namespace: gcs.Namespace,
		Name:      gcs.Spec.PromotionStrategyRef.Name,
	}
	err = r.Get(ctx, psKey, &ps)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Error(err, "referenced PromotionStrategy not found", "promotionStrategy", gcs.Spec.PromotionStrategyRef.Name)
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", gcs.Spec.PromotionStrategyRef.Name, err)
		}
		logger.Error(err, "failed to get PromotionStrategy")
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", gcs.Spec.PromotionStrategyRef.Name, err)
	}

	transitionedEnvironments, commitStatuses, err := r.processEnvironments(ctx, &gcs, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process environments: %w", err)
	}

	err = utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &gcs, commitStatuses)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&gcs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitionedEnvironments, "validation transition")

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GitCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods to read configuration from the API server without cache during setup.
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
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.GitCommitStatusList](r.Client)).
		Named("gitcommitstatus").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// processEnvironments evaluates the expression for every applicable environment, rebuilds
// status.environments and upserts one CommitStatus per environment on the proposed hydrated SHA.
// It returns the branches that transitioned to success and the CommitStatuses created or updated.
func (r *GitCommitStatusReconciler) processEnvironments(ctx context.Context, gcs *promoterv1alpha1.GitCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]string, []*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	applicableEnvs := utils.GetApplicableEnvironments(ps, gcs.Spec.Key, constants.CommitRefProposed)

	transitionedEnvironments := []string{}
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(applicableEnvs))

	// Snapshot previous phases so we can detect transitions.
	previousPhases := make(map[string]string, len(gcs.Status.Environments))
	for _, env := range gcs.Status.Environments {
		previousPhases[env.Branch] = env.Phase
	}

	envStatusMap := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		envStatusMap[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	gcs.Status.Environments = make([]promoterv1alpha1.GitCommitStatusEnvironmentStatus, 0, len(applicableEnvs))

	for _, env := range applicableEnvs {
		branch := env.Branch
		envStatus, found := envStatusMap[branch]
		if !found {
			return nil, nil, fmt.Errorf("environment %q not found in PromotionStrategy status", branch)
		}

		proposedSha := envStatus.Proposed.Hydrated.Sha
		activeSha := envStatus.Active.Hydrated.Sha

		targetedState := envStatus.Active.Hydrated
		if gcs.Spec.Target == constants.CommitRefProposed {
			targetedState = envStatus.Proposed.Hydrated
		}
		targetedSha := targetedState.Sha
		if targetedSha == "" {
			return nil, nil, fmt.Errorf("commit SHA not yet available for branch %q (target %q)", branch, gcs.Spec.Target)
		}

		commitData, err := r.getCommitData(ctx, targetedState)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get commit data for branch %q: %w", branch, err)
		}

		passed, err := r.evaluateExpression(gcs.Spec.Expression, commitData)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to evaluate expression for branch %q: %w", branch, err)
		}

		phase := promoterv1alpha1.CommitPhaseFailure
		if passed {
			phase = promoterv1alpha1.CommitPhaseSuccess
		}
		expressionResult := passed

		previousPhase := previousPhases[branch]
		if previousPhase != string(promoterv1alpha1.CommitPhaseSuccess) && phase == promoterv1alpha1.CommitPhaseSuccess {
			transitionedEnvironments = append(transitionedEnvironments, branch)
			logger.Info("Git commit validation transitioned to success", "branch", branch, "sha", proposedSha)
		}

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
			PublishTo:   gcs.Spec.PublishTo,
			RepoRefName: ps.Spec.RepositoryReference.Name,
			Branch:      branch,
			Sha:         proposedSha,
			Key:         gcs.Spec.Key,
			Description: gcs.Spec.Description,
			Phase:       phase,
			FieldOwner:  constants.GitCommitStatusControllerFieldOwner,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to upsert CommitStatus for branch %q: %w", branch, err)
		}
		commitStatuses = append(commitStatuses, cs)

		emitCommitStatusPhaseChangedEvent(r.Recorder, gcs, gcs.Spec.Key, branch, previousPhase, string(phase))

		logger.V(4).Info("Evaluated GitCommitStatus expression",
			"branch", branch,
			"target", gcs.Spec.Target,
			"targetedSha", targetedSha,
			"proposedSha", proposedSha,
			"phase", phase)
	}

	return transitionedEnvironments, commitStatuses, nil
}

// getCommitData builds the expression input from the PromotionStrategy commit metadata. No git
// clone or fetch is performed.
func (r *GitCommitStatusReconciler) getCommitData(ctx context.Context, state promoterv1alpha1.CommitShaState) (*CommitData, error) {
	trailers, err := git.ParseTrailersFromMessage(ctx, state.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse trailers: %w", err)
	}
	return &CommitData{
		SHA:      state.Sha,
		Subject:  state.Subject,
		Body:     state.Body,
		Author:   state.Author,
		Trailers: trailers,
	}, nil
}

// getCompiledExpression returns the compiled program for expression, compiling and caching it on
// first use.
func (r *GitCommitStatusReconciler) getCompiledExpression(expression string) (*vm.Program, error) {
	if cached, ok := r.expressionCache.Load(expression); ok {
		if program, ok := cached.(*vm.Program); ok {
			return program, nil
		}
	}

	env := map[string]any{
		"Commit": (*CommitData)(nil),
	}
	program, err := expr.Compile(expression, expr.Env(env), expr.AsBool())
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}
	r.expressionCache.Store(expression, program)
	return program, nil
}

// evaluateExpression runs the expression against commitData and returns its boolean result.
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
		return false, fmt.Errorf("expression did not evaluate to a boolean, got %T", output)
	}
	return result, nil
}
