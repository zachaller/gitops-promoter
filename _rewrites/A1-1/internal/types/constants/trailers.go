package constants

// Git trailer keys written to commit messages and promotion-history notes. Keep sorted alphabetically.
const (
	TrailerCommitStatusActivePrefix   = "Commit-status-active-"
	TrailerCommitStatusProposedPrefix = "Commit-status-proposed-"
	// TrailerMergeCommitSnapshotMismatch marks a promotion-history note whose snapshot trailers disagreed
	// with hydrator metadata on the SCM-reported merge commit; proposed dry/hydrated SHAs are corrected
	// from the merge commit.
	TrailerMergeCommitSnapshotMismatch = "Promoter-merge-commit-snapshot-mismatch"
	TrailerPullRequestCreationTime     = "Pull-request-creation-time"
	TrailerPullRequestMergeTime        = "Pull-request-merge-time"
	TrailerPullRequestID               = "Pull-request-id"
	TrailerPullRequestSourceBranch     = "Pull-request-source-branch"
	TrailerPullRequestTargetBranch     = "Pull-request-target-branch"
	TrailerPullRequestUrl              = "Pull-request-url"
	// TrailerRestoredFrom marks a promotion-history note written by a manual restore; value is the
	// hydrated SHA restored to.
	TrailerRestoredFrom = "Promoter-restored-from"
	// TrailerRestoreUnblockedAt marks a restore commit whose RestoreActiveCommit has
	// spec.blockEnvironment=false; value is an RFC 3339 timestamp. Written only to the
	// promotion-history note.
	TrailerRestoreUnblockedAt  = "Promoter-restore-unblocked-at"
	TrailerShaDryActive        = "Sha-dry-active"
	TrailerShaDryProposed      = "Sha-dry-proposed"
	TrailerShaHydratedActive   = "Sha-hydrated-active"
	TrailerShaHydratedProposed = "Sha-hydrated-proposed"
)
