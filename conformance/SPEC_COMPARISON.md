# Old vs new spec: TimedCommitStatus

- **Old:** `specs/internal.controller--timedcommitstatus.spec.md` (SpecMD, Go-specific)
- **New:** `conformance/specs/timed-commit-status.md` + `conformance/specs/common.md` (language-agnostic)

## At a glance

| | Old (SpecMD) | New (conformance) |
| --- | --- | --- |
| Length of the controller's own spec | 233 lines, 1,684 words | 110 lines, ~1,050 words |
| Shared rules it relies on | Other specs: `internal.utils` (581 lines), `internal.controller--core` (317), `internal.settings` (208), `internal.types.constants` (206), `internal.types.conditions` (82). The behaviour of the helpers it calls is there, not here. | `common.md` (142 lines), written once for every controller |
| Self-contained? | No. "Call `utils.UpsertCommitStatus`" only makes sense with that helper's spec (or code) at hand. | Yes, together with `common.md` and the CRD YAMLs |
| Repo identifiers named (`utils.X`, `settings.X`, …) | 40 | 0 |
| What it describes | The code: struct fields, method signatures, RBAC markers, which helper to call, predicate internals, `//nolint` comments | What an observer sees: objects, fields, labels, Events, timing |
| Who can implement it | A Go developer working inside this repo, using its helpers | Anyone, in any language, against a Kubernetes API |
| How it is checked | The repo's Go unit + envtest tests (white-box; these call `timedCommitStatusPromotionStrategyPredicate()` directly) | A black-box suite that only talks to the API server |
| Needs to know | Go, controller-runtime (builders, predicates, field indexers, rate limiters), the repo's helper library | Kubernetes API basics (objects, status, owner references, Events) |

## The same rule, side by side

### Writing the CommitStatus

Old (B9) asks you to call a helper:

> Upsert the child CommitStatus with `utils.UpsertCommitStatus` and params: `Parent` = the TCS, `RepoRefName` =
> `ps.Spec.RepositoryReference.Name`, `Branch` = env branch, `Sha` = active hydrated SHA, `Key` =
> `tcs.Spec.CommitStatusKey()` (the API marks this method Deprecated; keep using it here, with
> `//nolint:staticcheck // SA1019`, …), `Description` from B7, `Phase` from B7, `PublishTo` = …, `FieldOwner` =
> `constants.TimedCommitStatusControllerFieldOwner`.

What the CommitStatus ends up looking like (its name, labels, owner reference, `spec.name`) is not in this
spec. You have to follow `utils.UpsertCommitStatus` → `CommitStatusResourceName` → `KubeSafeUniqueName` in
`internal.utils.spec.md`.

New (TCS-20) states the result directly:

> - `metadata.name`: `SafeName(T.metadata.name + "-" + B + "-timed")`
> - `metadata.labels`: `promoter.argoproj.io/timed-commit-status`: `SafeLabel(T.metadata.name)`, … 
> - `metadata.ownerReferences`: exactly one entry: … `controller: true`, `blockOwnerDeletion: true`
> - `spec.name`: `T.spec.key + "/" + B` …

### When to re-evaluate

Old (B15, B16) describes controller-runtime wiring:

> `For(&TimedCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))` … `Watches(&PromotionStrategy{},
> CommitStatusGatePromotionStrategyWatchHandler[...](r.Client), builder.WithPredicates(timedCommitStatusPromotionStrategyPredicate()))`
> … Update returns `true` iff any of: … `len(status.environments)` differs; … `Active.Hydrated` differs
> (`equality.Semantic.DeepEqual` on the whole `CommitShaState`). Otherwise it returns `false` — in particular
> changes only to `Proposed.Hydrated`, `Active.Dry`/… are dropped.

New (TCS-40, TCS-41) states the requirement and a deadline:

> Evaluate every TCS that references a PS … soon after that PS is created or deleted, after a change to its
> `metadata.generation`, and after a change to any environment's `status.environments[].active.hydrated` …
> This MUST happen within 10 seconds, whatever the requeue setting.

The old spec forbids extra reconciles (the "dropped" list), which is an optimisation. The new spec allows them.

### Ready condition

- **Old:** B1 says "defer `utils.HandleReconciliationResult(…)`" and B13 says "call
  `utils.InheritNotReadyConditionFromObjects(…)`". The actual rules (status values, reasons, messages,
  `lastTransitionTime` handling, the transition Event) live in `internal.utils.spec.md`.
- **New:** C-30 to C-34 and C-42 spell them out in about 25 lines, shared by every controller.

## Rule mapping

| Old | New | Change |
| --- | --- | --- |
| Purpose, Concepts | Intro, Resources table | Same idea; the new version adds a table of which fields are read and written |
| API (struct, signatures, RBAC markers) | C-1 to C-6 (process contract) | Replaced by "a process started with `KUBECONFIG`" |
| B1 (`HandleReconciliationResult`) | C-30 to C-35, C-42, TCS-6 | Helper call → explicit rules |
| B2 | TCS-1 | Same |
| B3 (`RemoveReadyCondition`, `ensureControllerInstanceIDStable`) | TCS-2, C-25 | Helper call → explicit rule |
| B4 | TCS-3 | Same, plus "a PS hidden by the instance ID counts as missing" |
| B5 to B8 | TCS-4 steps 1–4 | Same logic; durations now in a defined format (C-61) instead of `Duration.String()` |
| B9 (`UpsertCommitStatus`) | TCS-20 to TCS-22 | Helper call → the exact object |
| B10, B11 | TCS-4 step 6, TCS-30 | Same; the old "keep the raw `spec.key` quirk" note goes away because the API server always defaults it |
| B12 (`CleanupOrphanedCommitStatuses`) | TCS-25 | Helper call → explicit rule |
| B13 (`InheritNotReadyConditionFromObjects`) | TCS-6, C-33 | Helper call → explicit rule |
| B14 | TCS-42 | Same numbers; "within 1 minute" instead of "exactly 1 minute" |
| B15, B16 (watch wiring, predicate) | TCS-40, TCS-41, TCS-44 | Wiring → triggers with a deadline; extra re-evaluation allowed |
| L1 to L7 | Inline in the rules | — |
| EX1 to EX7 | Covered by the conformance scenarios | — |
| EX8 (predicate unit cases) | Dropped | Internal optimisation, not observable |
| Freedom | README "What a spec covers" | Freedom becomes the default: anything not observable is free |
| (in other specs) | C-20 to C-25 instance ID, C-50/C-51 naming, C-60/C-61 durations | Pulled in, so other languages can reproduce them |

## Where the new spec is simpler

- **One place to read.** The old spec's key behaviours live in helper specs elsewhere. Following "upsert the
  CommitStatus" takes you through three functions in `internal.utils.spec.md`. The new spec says what the object
  looks like.
- **No framework vocabulary.** There is nothing about predicates, builders, field indexers, `*Direct` settings
  readers, `//nolint` comments or RBAC markers.
- **States outcomes, not steps.** The old B15/B16 describe *how* to wire watches. The new TCS-41 says *what must
  happen and by when*, so a Rust `kube-runtime` controller, a hand-written client-go informer loop and
  controller-runtime all satisfy it.
- **Fewer quirks to preserve.** The old spec has to keep code-level oddities on purpose: the Deprecated
  `CommitStatusKey()` with a `nolint`, and "the raw `tcs.Spec.Key`, intentionally NOT the defaulted one". Those
  vanish when only API-visible results count.
- **Reuse.** About 60% of the new text (`common.md`) is shared. The next controller's spec should be roughly
  the size of `timed-commit-status.md` alone.

## Where it is not simpler

- **More to build.** The old spec assumes the repo's helpers and controller-runtime, so the original controller
  is 356 lines. From the new spec the rewrites are 944–1,104 lines, because they also build the process, watches,
  naming hash and duration format. That is the cost of being language-agnostic.
- **Some things had to be spelled out that Go gave for free.** These are the FNV-1a hash and the exact
  `time.Duration.String()` format (C-50, C-61). They are about 40 lines of `common.md`, with test vectors.
- **Gaps the rewriters filled in themselves** (all four chose the same answers, now worth writing down):
  - duplicate branches in `spec.environments`;
  - whether an empty `status.environments` is `[]` or omitted;
  - the precision of `atMostDurationRemaining`;
  - whether phase-change Events go out before or after the status write.
- **Weaker on internals.** The old spec plus white-box tests pin down things the new one deliberately leaves
  open: the exact reconcile triggers, the 1-minute pending requeue and the field-manager name. That is fine for a
  rewrite, but a Go maintainer loses that guidance.

## Evidence from the pilots

| | Old spec (Go rewrites in the repo, rounds 1–2) | New spec (blind, standalone) |
| --- | --- | --- |
| Rewrites | 2 per round, Go only | 4: 2 Go, 2 Rust |
| First-attempt pass rate | 100% of the repo's TCS tests | 100% of 15 conformance scenarios |
| Bugs found in the original | none | 1: `publishTo` changed to `[]` is lost (TCS-22) |
| Behaviour differences from the original | none (code shape copied) | Gates open in ~4 s instead of up to 60 s, and Ready converges in under 1 s; both allowed by the spec |

## Verdict

- **For a reader who wants to know what the controller does,** the new spec is clearly simpler. It is half the
  length, self-contained and free of Go jargon, and every rule is a checkable outcome.
- **For a Go maintainer working inside this repo,** the old spec is a more direct recipe: call these helpers
  with these arguments. It is easier to follow mechanically, but only with the helper specs open beside it.
