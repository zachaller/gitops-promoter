package webrequest

import (
	"context"
	"fmt"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ReconcileWebRequestCommitStatusEnvironments reconciles a WRCS in environments context: one decision
// (and possibly one HTTP request) per applicable environment branch.
func (r *Reconciler) ReconcileWebRequestCommitStatusEnvironments(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, transitionedBranches []string, requeueAfterDuration time.Duration, err error) {
	snapshot := wrcs.DeepCopy()

	previousByBranch := make(map[string]*promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus, len(wrcs.Status.Environments))
	for i := range wrcs.Status.Environments {
		entry := wrcs.Status.Environments[i].DeepCopy()
		previousByBranch[entry.Branch] = entry
	}

	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	shas, err := resolveCurrentShas(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to resolve current SHAs: %w", err)
	}

	wrcs.Status.PromotionStrategyContext = nil
	wrcs.Status.Environments = nil

	appended := make(map[string]bool, len(envs))
	appendEntry := func(entry promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) {
		wrcs.Status.Environments = append(wrcs.Status.Environments, entry)
		appended[entry.Branch] = true
	}
	// On error, keep the previous state of environments not reached this reconcile so their HTTP
	// dedupe / trigger state is not lost.
	defer func() {
		if err == nil {
			return
		}
		for _, env := range envs {
			if appended[env.Branch] {
				continue
			}
			if prevEntry, ok := previousByBranch[env.Branch]; ok {
				appendEntry(*prevEntry.DeepCopy())
			}
		}
	}()

	repoRefName := ps.Spec.RepositoryReference.Name
	statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
	var transitioned []string

	for _, env := range envs {
		branch := env.Branch
		sha := shas[branch]
		prevEntry := previousByBranch[branch]
		prev := previousStateFromEnvironment(ctx, prevEntry)

		td := TemplateData{
			NamespaceMetadata:      namespaceMeta,
			PromotionStrategy:      ps,
			WebRequestCommitStatus: snapshot,
			TriggerOutput:          prev.triggerOutput,
			ResponseOutput:         prev.responseOutput,
			SuccessOutput:          prev.successOutput,
			Branch:                 branch,
			Phase:                  string(prev.phase),
		}

		// Skip fast path: already succeeded on the current SHA in polling mode.
		if isPollingProposed(wrcs) && prevEntry != nil && prevEntry.Phase == promoterv1alpha1.CommitPhaseSuccess && prevEntry.LastSuccessfulSha == sha {
			appendEntry(*prevEntry.DeepCopy())
			td.SuccessVariables = successVariablesForSkip(ctx, wrcs, td)
			cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, promoterv1alpha1.CommitPhaseSuccess, td)
			if emitErr != nil {
				return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q: %w", branch, emitErr)
			}
			statuses = append(statuses, cs)
			continue
		}

		shouldFire, newTriggerData, decideErr := decide(ctx, wrcs, &td, prev)
		if decideErr != nil {
			return nil, nil, 0, fmt.Errorf("trigger decision for environment %q: %w", branch, decideErr)
		}
		out, runErr := r.run(ctx, wrcs, &td, prev, shouldFire, false)
		if runErr != nil {
			return nil, nil, 0, runErr
		}
		out.newTriggerData = newTriggerData

		lastSuccessfulSha := prev.lastSuccessfulSha
		if out.phase == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessfulSha = sha
		}
		if prev.phase != promoterv1alpha1.CommitPhaseSuccess && out.phase == promoterv1alpha1.CommitPhaseSuccess {
			transitioned = append(transitioned, branch)
		}

		triggerOutput, encErr := encodeOutput("trigger output", newTriggerData)
		if encErr != nil {
			return nil, nil, 0, encErr
		}
		appendEntry(promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{
			Branch:                 branch,
			ReportedSha:            sha,
			LastSuccessfulSha:      lastSuccessfulSha,
			Phase:                  out.phase,
			LastRequestTime:        out.lastRequestTime,
			LastResponseStatusCode: out.lastResponseStatusCode,
			TriggerOutput:          triggerOutput,
			ResponseOutput:         out.responseOutput,
			SuccessOutput:          out.successOutput,
		})

		emitTD := emitTemplateData(ctx, td, out, out.phase)
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, out.phase, emitTD)
		if emitErr != nil {
			return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", branch, emitErr)
		}
		statuses = append(statuses, cs)
	}

	return statuses, transitioned, requeueAfter(wrcs), nil
}
