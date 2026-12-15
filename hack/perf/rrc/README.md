# ReleaseRestoredCommit performance test (PR #2553)

This is a test-only branch. It changes nothing on `feat/release-restored-commit`. It adds two harnesses behind the
`rrcperf` build tag, so normal `make test` never compiles them:

| File | What it measures |
|---|---|
| `internal/git/rrc_perf_test.go` (+ `rrc_perf_export_test.go`) | The git work of one RRC reconcile, run call for call the way `ReleaseRestoredCommitReconciler.release` makes it (`CloneRepo → FetchNotes → GetBranchSha → RestoreBlockState → UnblockRestore → RemoveClone`). The remote is a real smart-HTTP server (`git http-backend`, protocol v2) with request/byte counters and optional per-request latency. The repositories are synthetic and built with `git fast-import`. |
| `internal/controller/rrc_perf_e2e_test.go` | End-to-end latency in the envtest suite, with the real controllers: apply an RRC → RRC deleted → `status.restore.held=false` → the held fix-forward PR merges → every environment is on the new dry SHA. It compares this with pushing the stamp by hand. |

Environment: 4 vCPU / 15 GiB container, git 2.43, Go 1.27, envtest k8s 1.37. The remote is on localhost unless an
`rtt` is given. Raw data is in `results.json`.

## Reproduce

```sh
# git level (about 5 min)
RRC_PERF_COUNT_GIT=0 RRC_PERF_OUT=/tmp/git.json go test -tags rrcperf -run TestRRCPerf -v -timeout 60m ./internal/git/
#   RRC_PERF_ONLY=concurrency/   run one group
#   (leave RRC_PERF_COUNT_GIT unset to also count git subprocesses; that adds a shell exec to each call, so don't use those timings)

# end to end (about 25 min, mostly the "hand" samples waiting out their 150 s limit)
make envtest && KUBEBUILDER_ASSETS=$(bin/setup-envtest-release-0.25 use 1.37.0 --bin-dir bin -p path) \
  RRC_PERF_E2E_OUT=/tmp/e2e.json go tool ginkgo -tags rrcperf --label-filter=rrc-perf -v ./internal/controller/
```

## Results

### 1. End to end (envtest, real controllers)

| Release path | n | RRC deleted | hold cleared | dev PR merged | all 3 envs promoted |
|---|---|---|---|---|---|
| **ReleaseRestoredCommit** | 6 | p50 169 ms (max 231) | p50 258 ms (max 305) | p50 544 ms (max 622) | p50 1.43 s (max 1.50) |
| Stamp by hand + manual CTP enqueue | 3 | — | p50 87 ms | p50 376 ms | p50 1.33 s |
| Stamp by hand, nothing else | 2 | — | **not within 150 s** | not within 150 s | not within 150 s |

Per RRC: 2 reconciles (the release, then most likely a NotFound pass triggered by its own delete), about 150 ms of reconcile time in all,
0 errors, and 2 or 3 ChangeTransferPolicy reconciles until the dev PR merged. Git operations, from controller metrics
across all controllers in the window: 1 clone, 4 notes pushes (the RRC stamp plus the CTPs' merge notes).

* An RRC adds about 170 ms over the best possible hand path (stamp pushed, then the CTP woken by hand). That is the
  cost of the RRC controller's own clone, fetch and push.
* `EnqueueCTP` is what makes the release take effect at once. Without a wake, a hand-pushed stamp sits there until
  the CTP's periodic requeue (`requeueDuration`, 5 min in the test config). SCMs do not send webhooks for notes pushes.

### 2. One RRC reconcile, git work only (localhost, p50 of 5–15 runs)

**Baseline:** a dedicated branch with 200 promotions and a marked restore at the tip.
**312 ms total** (cold caches) / **292 ms** (warm). 19 HTTP requests, 92 KB down, 21 KB up, 164 KB clone on disk,
19 git subprocesses.

| Phase | p50 (ms) | What it does |
|---|---|---|
| clone | 6 | `init --bare` with partial-clone config (no network) |
| fetchNotes | 91 | `ls-remote` + fetches both notes refs (`hydrator.metadata`, `promoter.history`) |
| getBranchSha | 41 | full fetch of the active branch (commits + trees, blob:none) |
| restoreBlockState | 46 (38 warm) | `rev-list`/`cat-file` walk, history-note read, lazy fetch of the `hydrator.metadata` blob |
| unblockRestore | 105 | re-fetches `promoter.history`, `notes add`, `push` |
| removeClone | 18 | `rm -rf` of the temporary clone |

Git subprocesses per outcome: stamp 19, unmarked `git revert` (X2) 22, already released 14, nothing in force 11.
A shared branch with other apps' commits on top adds 5 (`rev-list` ×3, `log`, `notes`).

#### Scaling

| Dimension | Values → total p50 | Notes |
|---|---|---|
| Active-branch depth (commits) | 50 → 252 ms · 200 → 312 · 1 000 → 293 · 5 000 → 382 · **20 000 → 707 ms** | `getBranchSha` grows with it (41 → 354 ms, 8.8 MB downloaded): the fresh clone fetches the **whole** commit+tree history of the active branch, but `RestoreBlockState` reads at most 100 first-parent commits plus one `rev-list -- path`. |
| Notes in each notes ref | 200 → 298 ms · 5 200 → 281 · **50 200 → 472 ms** (3.8 MB down) | Both notes refs are fetched in full on every RRC, and `promoter.history` is fetched a second time in `SetHistoryNotes`. |
| Shared branch, other apps' commits on top of the rollback | 0 → 327 ms · 10 → 361 · 200 → 384 · 2 000 → 440 ms | `restoreBlockState` 70 → 124 ms. Grows slowly: one `rev-list -n1 -- path` plus a `--grep` range. |
| Shared branch, 200 apps, 10 other-app commits per promotion | 412 ms | |
| Manifest size 2 KB → 64 KB | 312 → 284 ms (no change) | blob:none: only `hydrator.metadata` and note blobs are read. |
| Per-request latency 0 / 25 / 100 ms | 294 ms / **818 ms** / **2.26 s** | 19 sequential HTTP round trips; `fetchNotes` is about 45% of the wall time at 100 ms RTT. |
| Outcome | stamp 302 · unmarked revert (X2) 304 · already released 187 · nothing in force 175 ms | The no-write paths skip the notes re-fetch and the push. |

### 3. Concurrency: several RRCs on one repository at once (the default `maxConcurrentReconciles` is 10)

All of these push the same `refs/notes/promoter.history`. `SetHistoryNotes` retries a rejected push only 3 times
(50–200 ms jitter) and then returns an error. The reconcile then fails, and the RRC is retried by the rate limiter
(`fastDelay` 1 s ×3, then `slowDelay` **5 min**). The harness replays that schedule: 1 s retries and fresh flows, the
5 min step only counted.

| Scenario | first-attempt failure rate | in-loop push retries | attempts until released | time until all released (p50 / max) | stamps lost |
|---|---|---|---|---|---|
| 2 parallel | 0 / 10 | 5 | all 1 | 0.41 s / 0.44 s | 0 |
| 5 parallel | **8 / 25 (32%)** | 42 | 17×1, 8×2 | 0.70 s / 2.2 s | 0 |
| 10 parallel | **21 / 50 (42%)** | 97 | 29×1, 20×2, 1×3 | 1.18 s / 4.4 s | 0 |
| 10 parallel, 25 ms RTT | **17 / 30 (57%)** | 66 | 13×1, 15×2, 2×3 | 3.4 s / 6.1 s | 0 |
| 10 parallel + 4 CTP-like note writers | **20 / 30 (67%)** | 71 | 10×1, 8×2, 6×3, 5×4, **1 fell through to the 5 min slow delay** | 3.5 s / 8.8 s (+5 min for 1) | 0 |
| 5 duplicate RRCs, same environment | 3 / 25 | 27 | 22×1, 3×2 | 0.52 s / 2.0 s | 0 |

* **Correctness held:** no stamp was lost. A losing push re-fetches and re-applies, so every released environment kept
  its `Promoter-restore-unblocked-at`. Duplicate RRCs for one environment each re-write the stamp: the note is
  idempotent, and only the timestamp changes.
* **Behavior under contention:** with 5 or more RRCs at once, 32–67% of first attempts fail with `failed to push history
  note after 3 attempts`. They show as `Ready=False` and a reconcile error, and most recover after 1 s. When CTPs are
  also writing merge notes, an RRC can use up its 3 fast attempts and wait **5 minutes**. Bulk releases (for example
  after an incident spanning many apps on one repo) are the case to watch.

## Observations / possible follow-ups (no code changed on the PR)

1. **Notes-push contention is the main risk at scale** (section 3). Options: more `setHistoryNoteMaxAttempts` or
   longer backoff for the RRC path; treat the push rejection as a short requeue rather than an error that counts
   toward `maxFastAttempts`; or a smaller `slowDelay` for `releaseRestoredCommit` (it is a one-shot user action, so
   5 min is long).
2. **Full-history fetch per RRC.** Each RRC makes a fresh clone and fetches the whole active branch. That is 707 ms and
   8.8 MB at 20k commits, although the decision reads about 100 commits. A `--depth`/`--shallow-since` fetch (with care
   for `rev-list -- path` on shared branches) or reusing the CTP's clone would bound it.
3. **Notes refs fetched twice** (in `FetchNotes`, then again in `SetHistoryNotes`). `promoter.history` is fetched
   twice per stamp, and `hydrator.metadata` is fetched although the RRC never reads it. `fetchNotes` alone is about 45% of the
   wall time at 100 ms RTT.
4. **Extra reconcile:** each RRC is reconciled a second time after its own delete (a NotFound pass, cheap). Harmless.
5. The release becomes effective immediately thanks to `EnqueueCTP`. A hand-pushed stamp without a wake waited out the
   whole 150 s window. RRC is the clear improvement over the manual path, for about 170 ms of extra latency.

---

# Comparison: RRC branch vs RRC branch + #2513 (shared git clone)

**Builds**
- **base**: `feat/release-restored-commit` @ `2de1701` (#2553 as is).
- **combined**: the same commit merged with #2513 @ `473d72f` (draft). This is a local merge made only for
  measurement; `combo-rrc-plus-2513.patch` is its full diff against base.

**What the merge needed besides the textual conflicts**
1. *RRC controller ported the way #2513 ports RestoreActiveCommit:*
   - `git.ObjectIdentity("ReleaseRestoredCommit", ns, name)`;
   - `ReleaseRefs` in place of `RemoveClone`;
   - `defer requeueWhileHistoryNoteBusy(...)`.
2. *`SetHistoryNotes`* (the multi-note write `BackfillRestoreNotes` uses, which #2513 doesn't have) was
   reimplemented on #2513's batched writer. Its notes are queued together, so they always share one batch.
3. *`PromotionHistoryNotesLocal`* (used by the ChangeTransferPolicyHistory controller on the restore branch) now
   reads the identity's own notes ref.
4. I checked every notes read in the restore code, and all of them go through `localNotesRef`.

**Validation of the combined build:** `internal/git` and `gitpaths` pass. The full controller suite passes:
659 passed, 0 failed, 1 pending, 1 skipped, including every restore and RRC spec.

**How to run:** `go test -tags rrcperf -run TestRRCPerfCompare` on base, and `-tags 'rrcperf combo'` on the
combined build. The adapter files `internal/git/rrc_perf_adapter_*_test.go` handle the identity and cleanup
differences between the two builds. The builds were run alternately, group by group, on the same 4-vCPU container.
- **warm**: a ChangeTransferPolicy identity of the environment fetched notes and the branch just before the RRC.
  This is the normal case, because the policy reconciles continuously.
- **cold**: no clone exists and the caches are empty (the first RRC after a controller restart).

## Single RRC (git work, p50)

| Scenario | base | combined | HTTP requests | Downloaded |
|---|---|---|---|---|
| depth 200, **warm** | 292 ms | **158 ms** | 19 → 8 | 92 KB → 1 KB |
| depth 200, cold | 257 ms | 266 ms | 19 → 19 | same |
| depth 5 000, warm | 369 ms | **128 ms** | 19 → 8 | 2.3 MB → 1 KB |
| depth 20 000, warm | 702 ms | **146 ms** | 19 → 8 | 8.8 MB → 1 KB |
| depth 20 000, cold | 655 ms | 719 ms | 19 → 19 | 8.8 MB both |
| 50 000 notes, warm | 425 ms | **190 ms** | 19 → 8 | 3.8 MB → 1 KB |
| shared branch, 200 commits on top, warm | 312 ms | **146 ms** | 21 → 8 | 275 KB → 1 KB |
| unmarked `git revert` (X2), warm | 289 ms | **160 ms** | 19 → 8 | |
| nothing in force, warm | 144 ms | **53 ms** | 15 → 4 | |
| RTT 25 ms, warm | 769 ms | **356 ms** | 19 → 8 | |
| RTT 100 ms, warm | 2 206 ms | **954 ms** | 19 → 8 | |

Phase breakdown, warm, depth 200 (base → combined):

| Phase | base | combined |
|---|---|---|
| clone | 5 ms | 0 ms |
| fetchNotes | 79 ms | 24 ms |
| getBranchSha | 38 ms | 21 ms |
| restoreBlockState | 36 ms | 12 ms |
| unblockRestore | 97 ms | 94 ms |
| cleanup | 17 ms | 5 ms |

* **Warm, the normal case:** the time no longer grows with history depth or notes volume. The RRC reuses objects
  the policy already fetched and only runs `ls-remote` plus ref moves. In this case it removes both "full history
  per RRC" and "notes downloaded twice" from the earlier list.
* **Cold** (the first RRC after a restart): no change, within noise.
* **What remains** is the stamp write itself (`unblockRestore`, about 90 ms): the notes fetch and push in the batch.

## Concurrent RRCs on one repository

| Scenario | base: first-attempt failures | combined | base: until all released (p50 / max) | combined |
|---|---|---|---|---|
| 5 at once, warm | 4 / 20 | **0 / 20** | 0.70 s / 2.1 s | **0.26 s / 0.27 s** |
| 10 at once, warm | 17 / 40 | **0 / 40** | 1.19 s / 4.3 s | **0.42 s / 0.46 s** |
| 10 at once, cold | 12 / 30 | **0 / 30** | 1.21 s / 3.0 s | **0.56 s / 0.59 s** |
| 10 at once, RTT 25 ms | 20 / 30 | **0 / 30** | 3.8 s / 6.4 s | **0.67 s / 0.70 s** |
| 10 + 4 in-process note writers (policies) | 23 / 30, **2 fell to 5 min** | **0 / 30** | 5.1 s / 8.4 s | **0.43 s / 0.46 s** |
| 5 duplicate RRCs, same environment | 0 / 20 (21 push retries) | 0 / 20 (0 retries) | 0.58 s / 0.79 s | **0.22 s / 0.24 s** |
| 10 + 2 outside writers, 1 push/s each | 20 / 40 | **0 / 40** | 2.7 s / 4.7 s | **0.52 s / 0.62 s** |
| 10 + 4 outside writers, 1 push/s each | 16 / 40 | **0 / 40** | 1.3 s / 4.5 s | **0.65 s / 0.76 s** |
| 10 + 2 outside writers pushing **back to back** (stress) | 17 / 30, 0 to 5 min | **29 / 30, 19 to 5 min** | 3.1 s / 6.8 s | 2.8 s / 7.3 s (+5 min for 19) |

No stamp was lost in any run on either build.

**In-process contention is gone.** The policies and RRCs in one controller process now share one batched writer,
so the 32–67% first-attempt failure rate from section 3 drops to 0. That rate was the main risk this report found.

**One regression under extreme outside contention.** Every queued note rides in one batch, so a batch that loses
its push 3 times fails all 10 RRCs at once. They retry together 1 s later and can lose together again. On base,
10 independent pushers each had their own chance. This happened only when two outside writers pushed back to back
with no pause, and it reproduced in both runs. At 1 push/s per outside writer, the combined build had no failures.
The controller runs leader-elected, so outside writers are people or other tools pushing notes. Mitigations if it
matters:
- more push attempts for a batch;
- jittered backoff between batch retries;
- treat a batch that lost to an outside writer as `ErrHistoryNoteBusy`, which is a short requeue rather than an
  error that counts toward the 5-minute slow delay.

## End to end (envtest, real controllers, paired runs)

| Build | RRC deleted | Hold cleared | Dev PR merged | All envs | Git operations in the window |
|---|---|---|---|---|---|
| base | 157 ms | 243 ms | 520 ms | 1.48 s | 1 clone, 7 fetch, 11 notes fetches, 4 notes pushes |
| combined | **130 ms** | **205 ms** | **467 ms** | 1.43 s | 0 clones, 4 fetch, **5** notes fetches, 4 notes pushes |

The test repositories are tiny, so the end-to-end gain is small: about 40 ms on clearing the hold. The git-level
numbers above show where the gap widens: deep history, many notes, real network latency, and concurrent releases.

## Raising the rollback walk limit from 100 to 1000

`maxRollbackDetectionWalk` (internal/git/git.go) bounds how many first-parent commits rollback
detection and the restore-note backfill look at. `walk-limit-1000.patch` raises it to 1000 (constant,
the boundary test in restore_test.go moved from 101 to 1001 commits, and the two docs that say 100).
Applied to the RRC branch locally only; the PR branch is unchanged.

`TestRollbackWalkCost` (`internal/git/rrc_walk_perf_test.go`, tag `rrcperf`) builds a 2,000-commit active
branch where every N-th promotion is a hand-written rollback (content of two versions back, no
trailers), then times, from a fresh clone with process caches cleared and no notes on the remote:
`DetectRollback` at the tip (what RestoreBlockState does) and `BackfillRestoreNotes` (what the
ChangeTransferPolicy does once per new tip, and in bulk on the first reconcile after the upgrade).

| Rollback every | Limit | Detect p50 | Backfill p50 | Notes written | git processes | HTTP requests |
|---|---|---|---|---|---|---|
| never | 100 | 7.7 ms | 8.6 ms | 0 | 2 | 0 |
| never | 1000 | 31.9 ms | 93.7 ms | 0 | 2 | 0 |
| 100 commits | 100 | 6.8 ms | 7.7 ms | 0 | 2 | 0 |
| 100 commits | 1000 | 33.6 ms | 257 ms | 9 | 34 | 6 |
| 20 commits | 100 | 9.1 ms | 121 ms | 4 | 19 | 6 |
| 20 commits | 1000 | 32.2 ms | 622 ms | 49 | 154 | 6 |
| 5 commits | 100 | 9.7 ms | 257 ms | 19 | 64 | 6 |
| 5 commits | 1000 | 30.6 ms | 2,054 ms | 199 | 604 | 6 |

Detection stays two git commands at either limit; it costs about 25 ms more per cold walk, and results
are cached per tip. Backfill grows with the number of unmarked rollbacks found in the window: about
three git processes per rollback, all pushed in one notes push. It runs once per tip; later tips skip
rollbacks that already have notes. With no rollbacks at all the 1000-commit backfill still costs about
85 ms more, which is CPU in the window scan rather than git.

That 85 ms comes from `restoresInWindow`, which calls `rollbackFromHistory` on every suffix of the
window, so its cost grows with the square of the limit. It is paid once for each new tip.

With the patch applied, `go test ./internal/git/...` and the full `./internal/controller` envtest
suite pass.
