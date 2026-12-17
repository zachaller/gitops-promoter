package webrequest

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ReconcileWebRequestCommitStatusEnvironments runs one reconcile in context=environments: one decision and
// (at most) one HTTP request per applicable environment branch. It rebuilds wrcs.Status.Environments.
func (r *Reconciler) ReconcileWebRequestCommitStatusEnvironments(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, transitionedBranches []string, requeueAfterDuration time.Duration, err error) {
	snapshot := wrcs.DeepCopy()
	prevByBranch := make(map[string]*promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus, len(snapshot.Status.Environments))
	for i := range snapshot.Status.Environments {
		entry := &snapshot.Status.Environments[i]
		if _, exists := prevByBranch[entry.Branch]; !exists {
			prevByBranch[entry.Branch] = entry
		}
	}

	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	shas, err := resolveCurrentSHAs(ps, envs, wrcs.Spec.ReportOn)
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
	defer func() {
		if err == nil {
			return
		}
		// Keep the previous state of environments not reached this reconcile, so dedupe/trigger
		// state is not lost.
		for _, env := range envs {
			if appended[env.Branch] {
				continue
			}
			if prevEntry, ok := prevByBranch[env.Branch]; ok {
				appendEntry(*prevEntry.DeepCopy())
			}
		}
	}()

	repoRefName := ps.Spec.RepositoryReference.Name
	logger := log.FromContext(ctx)

	for _, env := range envs {
		branch := env.Branch
		sha := shas[branch]
		prevEntry := prevByBranch[branch]
		prev := previousStateFromEnvironment(ctx, prevEntry)

		td := TemplateData{
			NamespaceMetadata:      namespaceMeta,
			PromotionStrategy:      ps,
			WebRequestCommitStatus: snapshot,
			TriggerOutput:          prev.TriggerOutput,
			ResponseOutput:         prev.ResponseOutput,
			SuccessOutput:          prev.SuccessOutput,
			Branch:                 branch,
			Phase:                  prev.Phase,
		}

		// Skip fast path: polling on proposed, already successful for this SHA.
		if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == constants.CommitRefProposed && prevEntry != nil &&
			prevEntry.Phase == promoterv1alpha1.CommitPhaseSuccess && prevEntry.LastSuccessfulSha == sha {
			appendEntry(*prevEntry.DeepCopy())
			td.SuccessVariables = skipSuccessVariables(ctx, wrcs, td)
			logger.V(4).Info("skipping HTTP request; environment already successful for SHA", "branch", branch, "sha", sha)
			cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, promoterv1alpha1.CommitPhaseSuccess, td)
			if emitErr != nil {
				return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q: %w", branch, emitErr)
			}
			commitStatuses = append(commitStatuses, cs)
			continue
		}

		shouldFire, newTriggerData, decideErr := r.decide(ctx, wrcs, &td, prev)
		if decideErr != nil {
			return nil, nil, 0, fmt.Errorf("trigger decision for environment %q: %w", branch, decideErr)
		}
		out, runErr := r.runOutcome(ctx, wrcs, &td, prev, shouldFire, newTriggerData, false)
		if runErr != nil {
			return nil, nil, 0, runErr
		}

		lastSuccessfulSha := prev.LastSuccessfulSha
		if out.phase == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessfulSha = sha
		}
		if prev.Phase != string(promoterv1alpha1.CommitPhaseSuccess) && out.phase == promoterv1alpha1.CommitPhaseSuccess {
			transitionedBranches = append(transitionedBranches, branch)
		}

		appendEntry(promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{
			Branch:                 branch,
			ReportedSha:            sha,
			LastSuccessfulSha:      lastSuccessfulSha,
			Phase:                  out.phase,
			LastRequestTime:        out.lastRequestTime,
			LastResponseStatusCode: out.lastResponseStatusCode,
			TriggerOutput:          out.triggerOutput,
			ResponseOutput:         out.responseOutput,
			SuccessOutput:          out.successOutput,
		})

		emitTD := emitTemplateData(ctx, td, out, string(out.phase))
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, branch, sha, out.phase, emitTD)
		if emitErr != nil {
			return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", branch, emitErr)
		}
		commitStatuses = append(commitStatuses, cs)
	}

	return commitStatuses, transitionedBranches, requeueAfter(wrcs), nil
}
