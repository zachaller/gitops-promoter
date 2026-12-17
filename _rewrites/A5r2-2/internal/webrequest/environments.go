package webrequest

import (
	"context"
	"fmt"
	"sort"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// resolveReportedShas returns the reported SHA of every applicable environment, in order (B40).
func resolveReportedShas(ps *promoterv1alpha1.PromotionStrategy, envs []promoterv1alpha1.Environment, reportOn string) ([]string, error) {
	shas := make([]string, len(envs))
	for i, env := range envs {
		var status *promoterv1alpha1.EnvironmentStatus
		for j := range ps.Status.Environments {
			if ps.Status.Environments[j].Branch == env.Branch {
				status = &ps.Status.Environments[j]
				break
			}
		}
		if status == nil {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", env.Branch)
		}
		sha := status.Proposed.Hydrated.Sha
		if reportOn == constants.CommitRefActive {
			sha = status.Active.Hydrated.Sha
		}
		if sha == "" {
			return nil, fmt.Errorf("no SHA available for environment %q (reportOn: %q)", env.Branch, reportOn)
		}
		shas[i] = sha
	}
	return shas, nil
}

// ReconcileWebRequestCommitStatusEnvironments runs one reconcile in context=environments (B40–B49).
func (r *Reconciler) ReconcileWebRequestCommitStatusEnvironments(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfterDuration time.Duration, err error) {
	logger := log.FromContext(ctx)

	snapshot := wrcs.DeepCopy()
	previousEntries := make(map[string]promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus, len(wrcs.Status.Environments))
	for _, entry := range wrcs.Status.Environments {
		previousEntries[entry.Branch] = *entry.DeepCopy()
	}

	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	shas, err := resolveReportedShas(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to resolve current SHAs: %w", err)
	}

	wrcs.Status.PromotionStrategyContext = nil
	wrcs.Status.Environments = []promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{}

	appended := make(map[string]bool, len(envs))
	appendEntry := func(entry promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) {
		wrcs.Status.Environments = append(wrcs.Status.Environments, entry)
		appended[entry.Branch] = true
	}
	// B48: on error, keep the previous state of applicable branches not reached yet.
	defer func() {
		if err == nil {
			return
		}
		for _, env := range envs {
			if appended[env.Branch] {
				continue
			}
			if prevEntry, ok := previousEntries[env.Branch]; ok {
				appendEntry(*prevEntry.DeepCopy())
			}
		}
	}()

	repositoryRefName := ps.Spec.RepositoryReference.Name
	commitStatuses = make([]*promoterv1alpha1.CommitStatus, 0, len(envs))

	for i, env := range envs {
		branch := env.Branch
		sha := shas[i]

		var prev previousState
		prevEntry, hasPrev := previousEntries[branch]
		if hasPrev {
			prev = previousStateFromEnvironment(ctx, &prevEntry)
		}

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

		// B43: skip fast path.
		if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == constants.CommitRefProposed && hasPrev &&
			prevEntry.Phase == promoterv1alpha1.CommitPhaseSuccess && prevEntry.LastSuccessfulSha == sha {
			logger.V(4).Info("Skipping HTTP request: already successful for current SHA", "branch", branch, "sha", sha)
			appendEntry(*prevEntry.DeepCopy())
			td.SuccessVariables = skipSuccessVariables(ctx, wrcs, td)
			cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, promoterv1alpha1.CommitPhaseSuccess, td)
			if emitErr != nil {
				return nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q: %w", branch, emitErr)
			}
			commitStatuses = append(commitStatuses, cs)
			continue
		}

		// B44: decide and fire or carry forward.
		decision, decideErr := decide(ctx, wrcs, td, prev)
		if decideErr != nil {
			return nil, 0, fmt.Errorf("trigger decision for environment %q: %w", branch, decideErr)
		}
		outcome, outErr := r.fireOrCarryForward(ctx, wrcs, td, prev, decision, false)
		if outErr != nil {
			return nil, 0, outErr
		}

		// B45
		lastSuccessfulSha := prev.LastSuccessfulSha
		if outcome.phase == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessfulSha = sha
		}

		// B46
		appendEntry(promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{
			Branch:            branch,
			ReportedSha:       sha,
			LastSuccessfulSha: lastSuccessfulSha,
			Phase:             outcome.phase,
			LastRequest:       *outcome.lastRequest.DeepCopy(),
			TriggerOutput:     outcome.triggerOutput.DeepCopy(),
			ResponseOutput:    outcome.responseOutput.DeepCopy(),
			SuccessOutput:     outcome.successOutput.DeepCopy(),
		})

		// B47
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, outcome.phase, emitTemplateData(outcome, branch, outcome.phase))
		if emitErr != nil {
			return nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q: %w", branch, emitErr)
		}
		commitStatuses = append(commitStatuses, cs)
	}

	return commitStatuses, requeueAfter(wrcs), nil
}

// ReconcileWebRequestCommitStatusPromotionStrategy runs one reconcile in context=promotionstrategy (B50–B58).
func (r *Reconciler) ReconcileWebRequestCommitStatusPromotionStrategy(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfterDuration time.Duration, err error) {
	logger := log.FromContext(ctx)

	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	if len(envs) == 0 {
		wrcs.Status.Environments = nil
		wrcs.Status.PromotionStrategyContext = nil
		return nil, 0, nil
	}

	snapshot := wrcs.DeepCopy()

	shas, err := resolveReportedShas(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to resolve current SHAs (context=promotionstrategy): %w", err)
	}
	shaByBranch := make(map[string]string, len(envs))
	for i, env := range envs {
		shaByBranch[env.Branch] = shas[i]
	}

	prevCtx := wrcs.Status.PromotionStrategyContext.DeepCopy()
	prev := previousStateFromPromotionStrategyContext(ctx, prevCtx)
	prevLastSuccessful := map[string]string{}
	if prevCtx != nil {
		for _, item := range prevCtx.LastSuccessfulShas {
			prevLastSuccessful[item.Branch] = item.LastSuccessfulSha
		}
	}

	repositoryRefName := ps.Spec.RepositoryReference.Name
	requeue := requeueAfter(wrcs)

	// B52: skip fast path.
	if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == constants.CommitRefProposed && prevCtx != nil && len(prevCtx.LastSuccessfulShas) > 0 {
		allSuccessful := true
		for _, env := range envs {
			if prev.PhasePerBranch[env.Branch] != promoterv1alpha1.CommitPhaseSuccess || prevLastSuccessful[env.Branch] != shaByBranch[env.Branch] {
				allSuccessful = false
				break
			}
		}
		if allSuccessful {
			logger.V(4).Info("Skipping HTTP request: all environments already successful for current SHAs (context=promotionstrategy)")
			baseTD := TemplateData{
				NamespaceMetadata:      namespaceMeta,
				PromotionStrategy:      ps,
				WebRequestCommitStatus: snapshot,
				TriggerOutput:          prev.TriggerOutput,
				ResponseOutput:         prev.ResponseOutput,
				SuccessOutput:          prev.SuccessOutput,
				Branch:                 "",
				Phase:                  string(promoterv1alpha1.CommitPhaseSuccess),
			}
			baseTD.SuccessVariables = skipSuccessVariables(ctx, wrcs, baseTD)
			statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
			for _, env := range envs {
				td := baseTD
				td.Branch = env.Branch
				cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repositoryRefName, env.Branch, shaByBranch[env.Branch], promoterv1alpha1.CommitPhaseSuccess, td)
				if emitErr != nil {
					return nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q (context=promotionstrategy): %w", env.Branch, emitErr)
				}
				statuses = append(statuses, cs)
			}
			wrcs.Status.Environments = nil
			wrcs.Status.PromotionStrategyContext = prevCtx.DeepCopy()
			return statuses, requeue, nil
		}
	}

	// B53: one shared decision and request.
	td := TemplateData{
		NamespaceMetadata:      namespaceMeta,
		PromotionStrategy:      ps,
		WebRequestCommitStatus: snapshot,
		TriggerOutput:          prev.TriggerOutput,
		ResponseOutput:         prev.ResponseOutput,
		SuccessOutput:          prev.SuccessOutput,
		Branch:                 "",
		Phase:                  prev.Phase,
	}
	decision, err := decide(ctx, wrcs, td, prev)
	if err != nil {
		return nil, 0, fmt.Errorf("trigger decision (context=promotionstrategy): %w", err)
	}
	outcome, err := r.fireOrCarryForward(ctx, wrcs, td, prev, decision, true)
	if err != nil {
		return nil, 0, err
	}

	// B54: last successful SHAs.
	lastSuccessful := make(map[string]string, len(prevLastSuccessful)+len(envs))
	for b, s := range prevLastSuccessful {
		lastSuccessful[b] = s
	}
	phases := getPhasesByBranch(envs, outcome.phase, outcome.phasePerBranch)
	for _, env := range envs {
		if phases[env.Branch] == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessful[env.Branch] = shaByBranch[env.Branch]
		}
	}

	// B56: record status before emitting.
	phaseItems := make([]promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem, 0, len(phases))
	for b, p := range phases {
		phaseItems = append(phaseItems, promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem{Branch: b, Phase: p})
	}
	sort.Slice(phaseItems, func(i, j int) bool { return phaseItems[i].Branch < phaseItems[j].Branch })

	var shaItems []promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem
	if len(lastSuccessful) > 0 {
		shaItems = make([]promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem, 0, len(lastSuccessful))
		for b, s := range lastSuccessful {
			shaItems = append(shaItems, promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem{Branch: b, LastSuccessfulSha: s})
		}
		sort.Slice(shaItems, func(i, j int) bool { return shaItems[i].Branch < shaItems[j].Branch })
	}

	wrcs.Status.Environments = nil
	wrcs.Status.PromotionStrategyContext = &promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus{
		PhasePerBranch:     phaseItems,
		LastRequest:        *outcome.lastRequest.DeepCopy(),
		TriggerOutput:      outcome.triggerOutput.DeepCopy(),
		ResponseOutput:     outcome.responseOutput.DeepCopy(),
		SuccessOutput:      outcome.successOutput.DeepCopy(),
		LastSuccessfulShas: shaItems,
	}

	// B57: emit per environment.
	commitStatuses = make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
	for _, env := range envs {
		phase := phases[env.Branch]
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repositoryRefName, env.Branch, shaByBranch[env.Branch], phase, emitTemplateData(outcome, env.Branch, phase))
		if emitErr != nil {
			return nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q (context=promotionstrategy): %w", env.Branch, emitErr)
		}
		commitStatuses = append(commitStatuses, cs)
	}

	return commitStatuses, requeue, nil
}
