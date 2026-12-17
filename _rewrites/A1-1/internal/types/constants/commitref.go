// Package constants holds constants shared across the promoter: SSA field owners, event reasons
// and messages, git trailer keys, and commit-ref values.
package constants

// Commit-ref values used by GitCommitStatus.Spec.Target and WebRequestCommitStatus.Spec.ReportOn
// to indicate which commit (active/deployed vs proposed) to validate or report on.
const (
	// CommitRefActive is the value for the "active" (currently deployed) commit.
	CommitRefActive = "active"
	// CommitRefProposed is the value for the "proposed" (to be promoted) commit.
	CommitRefProposed = "proposed"
)
