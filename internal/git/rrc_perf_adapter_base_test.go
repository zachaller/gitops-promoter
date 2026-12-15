//go:build rrcperf && !combo

package git_test

import (
	"context"
	"fmt"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// Adapter for the ReleaseRestoredCommit branch as written: every identity has its own clone, and an RRC
// removes its clone when the reconcile ends.

const perfBuild = "base: RRC branch (#2553)"

func perfIdentity(kind string, n int64) string { return fmt.Sprintf("default/%s-%d", kind, n) }

func perfRelease(_ context.Context, ops *git.EnvironmentOperations) error { return ops.RemoveClone() }

// perfDropSharedClones is a no-op: there is no shared clone, and RRC clones are removed after each flow.
func perfDropSharedClones(*git.EnvironmentOperations) {}

func perfIsBusy(error) bool { return false }
