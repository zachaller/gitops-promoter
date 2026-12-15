//go:build rrcperf

package git_test

// Measures what maxRollbackDetectionWalk costs: detectRollback (RestoreBlockState's walk) and
// BackfillRestoreNotes (the ChangeTransferPolicy's one-off marking of earlier hand-written rollbacks)
// on an active branch with `depth` promotions, every `every`-th of them a hand-written rollback
// (content of two versions back, no trailers). Run the same file against builds with different limits.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

func buildWalkRepo(t *testing.T, remote *countingRemote, name string, depth, every int) (url, bare, branch string) {
	t.Helper()
	bare = filepath.Join(remote.root, name+".git")
	gitRun(t, "", nil, "init", "--bare", "-q", bare)
	for _, kv := range [][2]string{{"uploadpack.allowFilter", "true"}, {"uploadpack.allowAnySHA1InWant", "true"}, {"http.receivepack", "true"}, {"protocol.version", "2"}} {
		gitRun(t, bare, nil, "config", kv[0], kv[1])
	}
	branch = "environment/env-0"
	var buf bytes.Buffer
	f := &fiWriter{w: bufio.NewWriter(&buf), ts: 1_700_000_000}
	var versions []int // content version of each commit, oldest first
	prev := 0
	for i := range depth {
		m := f.nextMark()
		v := i
		msg := fmt.Sprintf("Promote %s\n\nPull-request-id: %d\nSha-dry-active: %s\n", drySha(0, i), i+1, drySha(0, i))
		if every > 0 && i >= 2 && i%every == 0 {
			v = versions[i-2] // hand-written rollback: back two versions, no trailers
			msg = fmt.Sprintf("Revert to version %d\n", v)
		}
		f.commitHeader("refs/heads/"+branch, m, msg)
		if prev != 0 {
			fmt.Fprintf(f.w, "from :%d\n", prev)
		}
		appFiles(f, 0, v, 2)
		versions = append(versions, v)
		prev = m
	}
	if err := f.w.Flush(); err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, &buf, "fast-import", "--quiet")
	gitRun(t, bare, nil, "gc", "-q", "--prune=now")
	return remote.srv.URL + "/" + name + ".git", bare, branch
}

func TestRollbackWalkCost(t *testing.T) {
	type sc struct{ depth, every, iters int }
	scs := []sc{{2000, 0, 6}, {2000, 100, 6}, {2000, 20, 6}, {2000, 5, 4}}
	remote := newCountingRemote(t)
	counter := installGitCounter(t)
	for _, s := range scs {
		name := fmt.Sprintf("walk-d%d-e%d", s.depth, s.every)
		t.Run(name, func(t *testing.T) {
			url, bare, branch := buildWalkRepo(t, remote, name, s.depth, s.every)
			var detectMs, backfillMs []float64
			var marked, bfReq, bfGit, detGit int
			for range s.iters {
				// Fresh process state and no notes on the remote, as on the first reconcile after an upgrade.
				git.ResetProcessCachesForPerf()
				_ = mustOutput(bare, nil, "update-ref", "-d", git.PromoterHistoryNotesRef)
				ctx := context.Background()

				ops := git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: url}, perfIdentity("Walk", flowSeq.Add(1)))
				if err := ops.CloneRepo(ctx); err != nil {
					t.Fatal(err)
				}
				tip, err := ops.GetBranchSha(ctx, branch, "")
				if err != nil {
					t.Fatal(err)
				}
				counter.reset()
				t0 := time.Now()
				if _, _, err := ops.DetectRollback(ctx, tip, "apps/app0"); err != nil {
					t.Fatal(err)
				}
				detectMs = append(detectMs, float64(time.Since(t0).Microseconds())/1000)
				detGit, _ = counter.counts()
				_ = perfRelease(ctx, ops)

				git.ResetProcessCachesForPerf()
				ops = git.NewEnvironmentOperations(perfGitRepo(), perfGitProvider{url: url}, perfIdentity("Walk", flowSeq.Add(1)))
				if err := ops.CloneRepo(ctx); err != nil {
					t.Fatal(err)
				}
				if err := ops.FetchNotes(ctx); err != nil {
					t.Fatal(err)
				}
				if tip, err = ops.GetBranchSha(ctx, branch, ""); err != nil {
					t.Fatal(err)
				}
				counter.reset()
				rc0 := remote.snapshot()
				t0 = time.Now()
				n, err := ops.BackfillRestoreNotes(ctx, tip, branch, "apps/app0")
				if err != nil {
					t.Fatal(err)
				}
				backfillMs = append(backfillMs, float64(time.Since(t0).Microseconds())/1000)
				bfReq = int(remote.snapshot().sub(rc0).requests)
				bfGit, _ = counter.counts()
				marked = n
				_ = perfRelease(ctx, ops)
			}
			d, b := stats(detectMs), stats(backfillMs)
			t.Logf("[%s] %-22s detect p50=%7.1fms (git=%d) | backfill p50=%8.1fms p95=%8.1fms marked=%d git=%d http=%d",
				perfBuild, name, d.P50, detGit, b.P50, b.P95, marked, bfGit, bfReq)
		})
	}
}
