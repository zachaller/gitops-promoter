package webrequest

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// ReconcileWebRequestCommitStatusEnvironments reconciles a WRCS in environments context: one decision and
// (optionally) one HTTP request per applicable environment branch, and one CommitStatus per branch.
func (r *Reconciler) ReconcileWebRequestCommitStatusEnvironments(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfterDuration time.Duration, err error) {
	logger := log.FromContext(ctx)

	snapshot := wrcs.DeepCopy()
	prevByBranch := make(map[string]promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus, len(snapshot.Status.Environments))
	for _, env := range snapshot.Status.Environments {
		if _, seen := prevByBranch[env.Branch]; !seen {
			prevByBranch[env.Branch] = env
		}
	}

	envs := applicableEnvironments(wrcs, ps)
	shas, err := resolveCurrentSHAs(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to resolve current SHAs: %w", err)
	}

	wrcs.Status.PromotionStrategyContext = nil
	wrcs.Status.Environments = make([]promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus, 0, len(envs))

	// On error, keep the previous state of every applicable branch that was not reached, so HTTP
	// dedupe and trigger state are not lost.
	appended := make(map[string]bool, len(envs))
	defer func() {
		if err == nil {
			return
		}
		for _, env := range envs {
			if appended[env.Branch] {
				continue
			}
			if prevEntry, ok := prevByBranch[env.Branch]; ok {
				wrcs.Status.Environments = append(wrcs.Status.Environments, *prevEntry.DeepCopy())
				appended[env.Branch] = true
			}
		}
	}()

	repoRefName := ps.Spec.RepositoryReference.Name
	statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))

	for _, env := range envs {
		branch := env.Branch
		sha := shas[branch]

		prevEntry, hasPrev := prevByBranch[branch]
		var prev previousState
		if hasPrev {
			prev = previousStateFromEnvironment(ctx, &prevEntry)
		}

		td := TemplateData{
			Branch:                 branch,
			Phase:                  string(prev.Phase),
			PromotionStrategy:      ps,
			WebRequestCommitStatus: snapshot,
			NamespaceMetadata:      namespaceMeta,
			TriggerOutput:          prev.TriggerOutputMap,
			ResponseOutput:         prev.ResponseOutputMap,
			SuccessOutput:          prev.SuccessOutputMap,
		}

		// Skip fast path: already succeeded on this SHA under polling.
		if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == reportOnProposed && hasPrev &&
			prev.Phase == promoterv1alpha1.CommitPhaseSuccess && prev.LastSuccessfulSha == sha {
			logger.V(4).Info("environment already succeeded on current SHA, skipping HTTP request", "branch", branch, "sha", sha)
			wrcs.Status.Environments = append(wrcs.Status.Environments, *prevEntry.DeepCopy())
			appended[branch] = true
			td.SuccessVariables = skipSuccessVariables(ctx, wrcs, td)
			cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, promoterv1alpha1.CommitPhaseSuccess, td)
			if emitErr != nil {
				return nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q: %w", branch, emitErr)
			}
			statuses = append(statuses, cs)
			continue
		}

		decision, decErr := r.decide(ctx, wrcs, &td, prev.LastRequestTime)
		if decErr != nil {
			return nil, 0, fmt.Errorf("trigger decision for environment %q: %w", branch, decErr)
		}
		out, outErr := r.fireOrCarryForward(ctx, wrcs, &td, prev, decision, false)
		if outErr != nil {
			return nil, 0, outErr
		}
		triggerOutput, mErr := marshalOutput(decision.newTriggerData)
		if mErr != nil {
			return nil, 0, fmt.Errorf("failed to marshal trigger output for environment %q: %w", branch, mErr)
		}

		lastSuccessfulSha := prev.LastSuccessfulSha
		if out.phase == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessfulSha = sha
		}

		wrcs.Status.Environments = append(wrcs.Status.Environments, promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{
			Branch:            branch,
			ReportedSha:       sha,
			LastSuccessfulSha: lastSuccessfulSha,
			Phase:             out.phase,
			LastRequest:       out.lastRequest,
			TriggerOutput:     triggerOutput,
			ResponseOutput:    out.responseOutput,
			SuccessOutput:     out.successOutput,
		})
		appended[branch] = true

		emitTD := emitTemplateData(td, triggerOutput, out.responseOutput, out.successOutput, out.phase, out.successVariables)
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, out.phase, emitTD)
		if emitErr != nil {
			return nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", branch, emitErr)
		}
		statuses = append(statuses, cs)
	}

	return statuses, requeueAfter(wrcs), nil
}
