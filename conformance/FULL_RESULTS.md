# Whole-controller rewrite: language-agnostic specs, black-box suite, Go and Rust blind rewrites

This extends the TimedCommitStatus pilot (`PILOT_RESULTS.md`) to the whole controller process: every
controller, git, the seven SCM providers and the webhook receiver.

## What was built

| Piece | Where | Size |
| --- | --- | --- |
| Language-agnostic specs | `conformance/specs/` (26 files, RFC 2119 rules with IDs such as `CTP-21`, `GIT-42`) | ~5,100 lines |
| Black-box conformance suite (the controller tests, ported) | `conformance/controllers/` | 291 specs, ~26,800 lines |
| Porting records (every deleted, moved or relaxed spec, and why) | `conformance/controllers/porting/*.md` | |
| Adapter that runs the original as a separate process | `conformance/adapters/original-manager/run.sh` | |
| Development environment for rewriters | `conformance/cmd/devcluster -full` + `SCM_SERVER.md` | |
| Go blind rewrite | `_rewrites/conformance/FULLgo/` | 19,200 lines (+2,100 test) |
| Rust blind rewrite | `_rewrites/conformance/FULLrs/` | 22,100 lines incl. 1,100 test |

For scale, the in-scope part of the original is about 28,000 lines of Go: controllers, SCM providers, git,
webrequest, webhook receiver, utils and settings. That count leaves out the API types, metrics, the dashboard
and its API server, and cert rotation.

### The black-box suite

`conformance/controllers/run.sh '<command that starts the implementation>'` runs the whole suite against any
program. Per Ginkgo process, the harness provides:

- three envtest API servers: `main`, plus the remote clusters `dev` and `staging`, reached through kubeconfig
  Secrets;
- the test SCM server (`test/scmserver`), serving GitHub, GitLab, Azure DevOps, Bitbucket Cloud and Data Center,
  Gitea and Forgejo;
- the shipped ControllerConfiguration.

The implementation then runs as a separate process, which gets only `KUBECONFIG`,
`PROMOTER_WEBHOOK_RECEIVER_ADDR`, `SSL_CERT_FILE` and `GIT_SSL_CAINFO`. The tests only create and read
Kubernetes objects, Events and SCM-server state. To make a ChangeTransferPolicy re-evaluate, they send a
GitHub push webhook instead of calling into the controller.

The original controller tests (`internal/controller/*_test.go`) were ported with the same test logic. Specs were
changed in three ways:

- *Relaxed assertions:* exact error strings became checks on reason, status and the key names in the message.
  User-visible strings such as PR titles, CommitStatus descriptions and Event messages are still compared
  exactly.
- *Replaced white-box steps:* direct calls into the reconciler or enqueue hooks became webhooks or object
  changes.
- *Deleted specs:* unit tests of unexported functions, predicates and static source inspection. These cannot
  run against a separate process.

The original suite ran 566 specs in process; 291 remain. Every deletion is listed in `porting/*.md` with what
still covers it.

Gaps worth knowing:

- PR description and commit-message template rendering (only titles are checked).
- Legacy PR naming.
- The `tooManyPRs` message format.
- WebRequestCommitStatus namespace metadata.
- The "starts without the Argo CD CRD" check.
- Rules about how many SCM calls are made.
- 29 specs need the in-process fake SCM and are skipped in scm-server mode.

### How the rewrites were made

Each language had one team: a lead plus four module agents.

- **Modules:** git and SCM providers; PromotionStrategy, ChangeTransferPolicy, history and RestoreActiveCommit;
  PullRequest, CommitStatus and the webhook receiver; the six gates plus remote clusters.
- **What the sandbox held:** the specs, the CRD YAMLs, the shipped ControllerConfiguration, `devcluster`
  (envtest plus the SCM server) and `SCM_SERVER.md`. There was no repository code, no tests and no git history.
- **Stage 1:** the lead set up the skeleton and the shared core.
- **Stage 2:** after the modules were done, the lead integrated, ran end-to-end scenarios on its devcluster and
  fixed bugs.

The hidden suite was never shown to them.

**Audit.** Every tool call in all ten transcripts was scanned for paths outside the sandbox: the repository,
other sandboxes, the module cache copy of this project, and other agents' transcripts.

- No agent read the original code, the tests or another sandbox.
- Two agents wrote scratch files to the shared scratchpad outside their sandbox. These were removed.
- One lead saw the command lines of a conformance run in `ps` output, but read none of its files.

## Results

**Final: all three implementations pass all 261 specs.** These are full runs of the final suite, one after
another on the same machine, with 2 Ginkgo processes:

| Implementation | Stack | Passed | Failed | Pending | Skipped (fake-SCM only) | Wall time |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| original | Go, controller-runtime + multicluster-runtime | **261** | 0 | 1 | 29 | 6.8 min |
| FULLgo (blind) | Go, controller-runtime 0.25, `text/template`, expr-lang, robfig/cron | **261** | 0 | 1 | 29 | 6.8 min |
| FULLrs (blind, with C-63) | Rust, kube-rs 5.3, tokio, hyper/reqwest; own Go-template and expr engines, own cron parser | **261** | 0 | 1 | 29 | 7.2 min |

How the rewrites got there:

| Run | original | FULLgo | FULLrs |
| --- | ---: | ---: | ---: |
| 1. First run of each blind rewrite | 261/261 | **261/261** | 245/261 (16 failures, all from one spec gap) |
| 2. After spec rule C-63 (Rust only) | n/a | n/a | 260/261 (1 failure: a race in a test helper) |
| 3. Final suite, after the test-race fix | 261/261 | 261/261 | **261/261** |

### The Rust failures: a spec gap, not a test change

All 16 Rust failures timed out waiting for a ChangeTransferPolicy's dry SHA. The cause:

- The suite's repository setup writes `hydrator.metadata` as `{"drySHA": "<sha>"}`.
- The original and the Go rewrite decode it with Go's `encoding/json`, which matches keys case-insensitively.
- The Rust rewrite (serde) matched only `drySha`, so it saw no dry SHA.

The spec named the field `drySha` but said nothing about how keys are matched. Rule **C-63** in
`specs/common.md` now states the Go behaviour, and GIT-21 and GIT-41 point to it. The Rust lead received only
that spec change, with no test names or failure output. It implemented the rule and the suite was run again.

After C-63, the Rust rewrite passed 260 of 261. The one failure was a race in the suite's own helper,
`patchInstanceIDLabel` in the instance-ID migration spec:

- The helper took its merge-patch base before re-reading the object, so the patch carried the fresh
  `resourceVersion`.
- If the controller wrote the object between the read and the patch, the patch failed with a 409 Conflict.
- The original test has the same latent race. The original passed 6 runs out of 6; the Rust rewrite, which
  writes that object in the window more often, failed 1 run in 3.

The fix takes the base after the read, so the patch carries only the label. Assertions and test logic are
unchanged, and the fix is recorded in `porting/ps.md`. After it, the spec passed 5 runs out of 5 against each
of the three implementations.

### Other findings

- Both teams independently noted the same spec consequences:
  - `RestoreUnblocked` is emitted twice when a restore is released (RAC).
  - A merge done on the SCM is noticed only at the policy's next evaluation.
  - Several environments sharing one hydrated SHA fail with "too many matching SHAs".
- Both teams read their own objects straight from the API server instead of the informer cache. The cache lags
  behind the controller's own status writes, and reading from it caused duplicate Events.
- Spec questions still open:
  - Rules about how many SCM calls are made (for example PR-95) cannot be observed from outside.
  - Some error texts still name Go types.
  - TPL-2 overlaps TPL-1.
  - A failure to bind the webhook port is untested.

## Reproducing

```bash
go build -o bin/promoter ./cmd && go build -o bin/scm-server ./test/scmserver/cmd
CONFORMANCE_PROCS=2 conformance/controllers/run.sh conformance/adapters/original-manager/run.sh

(cd _rewrites/conformance/FULLgo && ./build.sh)
CONFORMANCE_PROCS=2 conformance/controllers/run.sh "$PWD/_rewrites/conformance/FULLgo/run.sh"

(cd _rewrites/conformance/FULLrs && ./build.sh)      # Rust toolchain; about 5 minutes with -j 2
CONFORMANCE_PROCS=2 conformance/controllers/run.sh "$PWD/_rewrites/conformance/FULLrs/run.sh"
```

Each rewrite's `NOTES.md` lists its design, what it verified, and every spec ambiguity it met with the choice
made (by rule ID).
