// Package conditions holds the status-condition type and reason names shared by all promoter controllers.
package conditions

type (
	// CommonType is a type of condition.
	CommonType string

	// CommonReason is a reason for a condition.
	CommonReason string
)

// Condition types.
const (
	// Ready is the condition type for a resource that is ready.
	Ready CommonType = "Ready"
)

// Reasons that apply to all CRDs.
const (
	// ReconciliationError is the reason for an error during reconciliation.
	ReconciliationError CommonReason = "ReconciliationError"
	// ReconciliationSuccess is the reason for a successful reconciliation.
	ReconciliationSuccess CommonReason = "ReconciliationSuccess"
)

// Reasons that apply to ArgoCDCommitStatus.
const (
	// CommitStatusesNotReady indicates that commit statuses are not ready.
	CommitStatusesNotReady CommonReason = "CommitStatusesNotReady"
)

// Reasons that apply to ChangeTransferPolicy.
const (
	// PullRequestNotReady indicates that a pull request is not ready.
	PullRequestNotReady CommonReason = "PullRequestNotReady"
)

// Reasons that apply to PromotionStrategy.
const (
	// ChangeTransferPolicyNotReady indicates that a change transfer policy is not ready.
	ChangeTransferPolicyNotReady CommonReason = "ChangeTransferPolicyNotReady"
)

// Reasons that apply to DependentsSuccessfulCommitStatus.
const (
	// DependentsSuccessfulCommitStatusNotReady indicates that owned CommitStatuses are not Ready.
	DependentsSuccessfulCommitStatusNotReady CommonReason = "DependentsSuccessfulCommitStatusNotReady"
)
