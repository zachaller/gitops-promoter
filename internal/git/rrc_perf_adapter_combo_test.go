//go:build rrcperf && combo

package git_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// Adapter for the RRC branch merged with #2513: one shared clone per repository and SCM provider, an RRC
// is an identity (ObjectIdentity) whose refs are released after the reconcile, and a note write that
// waits too long returns ErrHistoryNoteBusy (a 1–2 s requeue without error in the controllers).

const perfBuild = "combined: RRC branch (#2553) + shared clone (#2513)"

func perfIdentity(kind string, n int64) string {
	return git.ObjectIdentity(kind, "default", fmt.Sprintf("perf-%d", n))
}

func perfRelease(ctx context.Context, ops *git.EnvironmentOperations) error { return ops.ReleaseRefs(ctx) }

// perfDropSharedClones removes the repository's shared clone (every identity's refs with it), for a cold
// run: the first RRC after a controller restart, before any policy has fetched.
func perfDropSharedClones(ops *git.EnvironmentOperations) { _ = ops.RemoveClone() }

func perfIsBusy(err error) bool { return errors.Is(err, git.ErrHistoryNoteBusy) }
