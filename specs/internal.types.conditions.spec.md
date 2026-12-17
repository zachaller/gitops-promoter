---
specmd: 1
id: internal.types.conditions
title: Shared status-condition type and reason names
package: github.com/argoproj-labs/gitops-promoter/internal/types/conditions
dir: internal/types/conditions
implements:
  - internal/types/conditions/conditions.go
generated: []
tests: []
depends_on: []
---

## Purpose

Names of the `metav1.Condition` type and reasons that every promoter controller writes to
`status.conditions`. Controllers and [[internal.utils]] convert them with `string(...)` when building
conditions; tests compare condition reasons against them. Values are externally visible and normative.

## API

```go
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
	// CommitStatusesNotReady: commit statuses are not ready.
	CommitStatusesNotReady CommonReason = "CommitStatusesNotReady"
)

// Reasons that apply to ChangeTransferPolicy.
const (
	// PullRequestNotReady: a pull request is not ready.
	PullRequestNotReady CommonReason = "PullRequestNotReady"
)

// Reasons that apply to PromotionStrategy.
const (
	// ChangeTransferPolicyNotReady: a change transfer policy is not ready.
	ChangeTransferPolicyNotReady CommonReason = "ChangeTransferPolicyNotReady"
)

// Reasons that apply to DependentsSuccessfulCommitStatus.
const (
	// DependentsSuccessfulCommitStatusNotReady: owned CommitStatuses are not Ready.
	DependentsSuccessfulCommitStatusNotReady CommonReason = "DependentsSuccessfulCommitStatusNotReady"
)
```

## Behavior

- **B1** `CommonType` and `CommonReason` MUST be distinct named types with underlying type `string`
  (callers write `string(conditions.Ready)`), and each constant MUST be typed as shown with exactly the
  shown value.
- **B2** The package MUST have no dependencies (it is imported by `internal/metrics`, `internal/utils`,
  every controller, and many tests, usually under the alias `promoterConditions`).

## Freedom

- Comment wording; grouping into `const` blocks.
