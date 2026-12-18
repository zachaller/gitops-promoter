# TimedCommitStatus pilot: language-agnostic specs and black-box conformance

## Setup

- **Suite:** `conformance/timedcommitstatus/`, 16 scenarios. The implementation runs as a separate process
  (`$CONFORMANCE_IMPL`) against envtest. The tests only create and read Kubernetes objects and Events.
  - Exact error messages are not asserted. The Ready reason is asserted, and so is the missing
    PromotionStrategy's name in the message.
  - User-visible strings (CommitStatus descriptions, Event messages) are asserted exactly.
- **Specs:** `conformance/specs/common.md` (142 lines) and `conformance/specs/timed-commit-status.md` (~110 lines).
  The Go-specific SpecMD spec they replace is 233 lines, and the common part is reusable for other controllers.
- **Sandboxes:** each rewriter had only the specs, the CRD YAMLs, the shipped ControllerConfiguration and
  `devcluster`. It had no tests and no repository code, and the Go rewrites could not import the repository.
- **Calibration:**
  - The original controller (`conformance/adapters/original`) passes the 15 original scenarios.
  - A no-op process fails all 15.

## Results (first attempt, no retries, no spec changes between rewrites)

| Rewrite | Language / stack | Non-test lines | Scenarios 1–15 | Scenario 16 (publishTo → `[]`) |
| --- | --- | ---: | --- | --- |
| original | Go, controller-runtime, shared repo helpers | — | 15/15 | **FAIL** |
| TCSgo-1 | Go, client-go dynamic client + informers | 947 | 15/15 | FAIL |
| TCSgo-2 | Go, client-go dynamic client, get + create/update | 944 | 15/15 | PASS |
| TCSrs-1 | Rust, kube-rs 5.3 `Controller`, typed CRs | 1104 | 15/15 | PASS |
| TCSrs-2 | Rust, kube-rs 5.3 `Controller`, dynamic objects | 994 | 15/15 | PASS |

Sources: `_rewrites/conformance/<id>/` (each has a `NOTES.md` with the rewriter's design notes and the spec
ambiguities it found).

**Audit.** Four transcripts, 171 tool calls. None read the original repository, another sandbox, git history,
the internet or `devcluster.bin`. Flagged reads were third-party sources (Go module cache, `~/.cargo/registry`)
or the `tools/k8s` symlink listing. One side effect: two agents stopped processes by name pattern
(`pkill -f target/release/tcs-controller`, `pgrep -f impl/bin/controller`), which can hit a same-named binary in
another sandbox. TCSrs-2 reported being killed once and renamed its binary. This affected the agents' own
testing only, not the verification runs.

## Found by the rewrites

1. **Bug in the original (TCS-22).** Changing a TimedCommitStatus's `spec.publishTo` from `["scm"]` to `[]`
   leaves `["scm"]` on the CommitStatus. Server-side apply drops the empty list, and the CRD default comes back.
   - TCSrs-1 and TCSrs-2 found this independently while testing against devcluster and worked around it with a
     merge patch. TCSgo-2 avoids it by using update.
   - Scenario 16 (`TestPublishToChangedToEmpty`) checks it: the original and TCSgo-1 fail it.
   - The spec now spells the requirement out.
2. **Events are folded by the Go event recorder.** The original emits one `CommitStatusPhaseChanged` Event per
   environment, but `k8s.io/client-go/tools/events` merges Events with the same reason and object revision.
   Only the first reaches the API. The suite (and rule C-41) therefore treats Events as best-effort.
3. **Spec ambiguities the rewriters resolved the same way:**
   - duplicate branches: the first one wins;
   - an empty `status.environments` is omitted;
   - `atMostDurationRemaining` is written with nanosecond precision;
   - a child Ready condition without `observedGeneration` counts as not up to date.
4. **Ready flapping.** All four rewrites watch CommitStatuses even though the spec does not require it, so Ready
   converges in under a second. With the "use the write response" rule (TCS-6), Ready reads
   `Unknown / not up to date` right after every phase change until the next evaluation. The original never
   re-evaluates on CommitStatus changes, so its Ready stays Unknown until the next requeue: up to 1 minute while
   pending, or `requeueDuration` (default 5m) otherwise.
5. **Faster gate opening.** The rewrites requeue at the exact remaining time (~4 s in scenario 5). The original
   rechecks once a minute while pending (60 s). The spec allows both.
