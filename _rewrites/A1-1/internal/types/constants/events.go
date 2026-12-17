package constants

// Kubernetes Event reasons and message format strings (see docs/monitoring/events.md).
const (
	ResolvedConflictReason  = "ResolvedConflict"
	ResolvedConflictMessage = "Merged %s into %s with 'ours' strategy to resolve conflicts"

	TooManyMatchingShaReason          = "TooManyMatchingSha"
	TooManyMatchingShaActiveMessage   = "There are too many matching SHAs for the active commit status"
	TooManyMatchingShaProposedMessage = "There are too many matching SHAs for the proposed commit status"

	// MissingProposedHydratorMetadataReason is used when the proposed branch has hydration output but no
	// dry SHA could be read from hydrator.metadata at activePath.
	MissingProposedHydratorMetadataReason  = "MissingProposedHydratorMetadata"
	MissingProposedHydratorMetadataMessage = "Proposed branch %q has hydrated commit %s but no dry SHA from %q"

	PullRequestCreatedReason  = "PullRequestCreated"
	PullRequestCreatedMessage = "Pull Request %s created"

	PullRequestMergedReason  = "PullRequestMerged"
	PullRequestMergedMessage = "Pull Request %s merged"

	PullRequestUpdatedReason = "PullRequestUpdated"

	PromotionHistoryNoteFailedReason  = "PromotionHistoryNoteFailed"
	PromotionHistoryNoteFailedMessage = "Failed to write promotion history note for Pull Request %s: %v"

	// PromotionHistoryNoteMergeCommitSnapshotMismatchReason is used when the promotion-history note
	// snapshot disagreed with hydrator metadata on the SCM-reported merge commit.
	PromotionHistoryNoteMergeCommitSnapshotMismatchReason  = "PromotionHistoryNoteMergeCommitSnapshotMismatch"
	PromotionHistoryNoteMergeCommitSnapshotMismatchMessage = "Promotion history merge commit snapshot mismatch for Pull Request %s: recorded dry SHA %q but merge commit carries %q; using the merge commit as the source of truth"

	PullRequestClosedReason  = "PullRequestClosed"
	PullRequestClosedMessage = "Pull Request %s closed"

	PullRequestExternallyMergedOrClosedReason  = "PullRequestExternallyMergedOrClosed"
	PullRequestExternallyMergedOrClosedMessage = "Pull Request %s (provider ID %s) was merged or closed directly on the SCM"

	PullRequestCreateFailedReason  = "PullRequestCreateFailed"
	PullRequestCreateFailedMessage = "Failed to create pull request %s on SCM: %v"

	PullRequestMergeFailedReason  = "PullRequestMergeFailed"
	PullRequestMergeFailedMessage = "Failed to merge pull request %s on SCM: %v"

	CommitStatusSetReason = "CommitStatusSet"

	OrphanedChangeTransferPolicyDeletedReason  = "OrphanedChangeTransferPolicyDeleted"
	OrphanedChangeTransferPolicyDeletedMessage = "Deleted orphaned ChangeTransferPolicy %s"

	OrphanedCommitStatusDeletedReason  = "OrphanedCommitStatusDeleted"
	OrphanedCommitStatusDeletedMessage = "Deleted orphaned CommitStatus %s"

	PromotionStartedReason  = "PromotionStarted"
	PromotionStartedMessage = "Promotion of dry sha %s to environment branch %s started (current active dry sha %s)"

	PromotionBlockedReason  = "PromotionBlocked"
	PromotionBlockedMessage = "Promotion of dry sha %s to environment branch %s is blocked: commit status %q is %s"

	PromotionCompletedReason  = "PromotionCompleted"
	PromotionCompletedMessage = "Environment branch %s promoted to dry sha %s (previously %s)"

	// RestoreSupersededReason args: RestoreActiveCommit name, its status.activeSha, the active tip.
	RestoreSupersededReason  = "RestoreSuperseded"
	RestoreSupersededMessage = "Deleted RestoreActiveCommit %s; its restore %s is behind active tip %s"

	// RestoreAlreadyReleasedReason args: RestoreActiveCommit name, the active tip.
	RestoreAlreadyReleasedReason  = "RestoreAlreadyReleased"
	RestoreAlreadyReleasedMessage = "Deleted RestoreActiveCommit %s; active tip %s already carries Promoter-restore-unblocked-at"

	// RestoreAdoptedReason args: RestoreActiveCommit name, the Promoter-restored-from SHA, the active tip.
	RestoreAdoptedReason  = "RestoreAdopted"
	RestoreAdoptedMessage = "Created RestoreActiveCommit %s for restore of %s at tip %s"

	// CommitStatusPhaseChangedReason is used when the phase computed by a commit status gate
	// (Timed/Git/WebRequest/ArgoCD CommitStatus) changed for an environment.
	CommitStatusPhaseChangedReason  = "CommitStatusPhaseChanged"
	CommitStatusPhaseChangedMessage = "Commit status %q for environment branch %s changed from %s to %s"
	// CommitStatusNoPreviousPhase is used in CommitStatusPhaseChanged messages when the gate had no
	// previously recorded phase.
	CommitStatusNoPreviousPhase = "<none>"

	WebRequestFailedReason  = "WebRequestFailed"
	WebRequestFailedMessage = "HTTP request for commit status %q failed: %v"
)
