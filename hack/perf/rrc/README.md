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
