# SpecMD v1 — an AI-friendly specification language for this codebase

SpecMD is the format of every file under `specs/`. A spec describes one **unit**: a set of
hand-written source files that can be deleted and re-implemented, from the spec alone, by an
engineer (human or AI) who has never seen the original code. The unit's existing tests are the
acceptance oracle and are **held out** from the rewriter, so the spec itself must carry every fact
the tests check.

SpecMD is plain Markdown with YAML front matter. It is designed so that:

* a model can read one file and have the whole contract of a unit in context;
* every requirement has a stable ID, so test failures and review comments can point at it;
* normative text (MUST) is separated from freedom (MAY), so rewriters don't copy accidents;
* a machine (`go run ./hack/speccheck`) can verify structure and API coverage without an LLM.

## 1. File layout

```
specs/
  SPEC_LANGUAGE.md            # this file
  <unit-id>.spec.md           # one file per unit, flat directory
```

`<unit-id>` is the Go import path below the module root with `/` replaced by `.`, plus an optional
`--<suffix>` when one package is split into several units, e.g.
`internal.utils.gitpaths.spec.md`, `internal.controller--timedcommitstatus.spec.md`.

## 2. Front matter (required)

```yaml
---
specmd: 1                                   # language version
id: internal.controller--timedcommitstatus  # equals the file name without .spec.md
title: TimedCommitStatus controller
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller                    # package directory, relative to repo root
implements:                                 # files the rewriter deletes and re-creates
  - internal/controller/timedcommitstatus_controller.go
generated: []                               # files produced by `make generate`/`make manifests`; never hand-written
tests:                                      # held-out acceptance tests (owned by this unit)
  - internal/controller/timedcommitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 30m
depends_on:                                 # other unit ids whose API this unit uses (informative)
  - api.v1alpha1
  - internal.utils
---
```

Rules:

* Every hand-written `.go` file in the module belongs to exactly one unit, either in `implements`,
  `generated` or `tests`. `speccheck -coverage` enforces this.
* A package MAY be split into several units. Shared test scaffolding (`suite_test.go`) is listed under
  `tests` of exactly one unit (usually the unit that owns the package "core"); it is never held out
  from rewriters of sibling units, because it is not theirs.
* `test_cmd` runs from the repository root with `KUBEBUILDER_ASSETS` set.

## 3. Body sections

Sections are level-2 headings, in this order. Sections marked *(opt)* may be omitted when empty.

| Section | Purpose |
|---|---|
| `## Purpose` | 1–5 sentences: what the unit is for and where it sits in the system. Informative. |
| `## Concepts` *(opt)* | Glossary of domain terms the rules use. Informative. |
| `## API` | **Normative.** The exact Go surface the rest of the codebase and the tests compile against. |
| `## Behavior` | **Normative.** Numbered rules `B1..Bn`. |
| `## Errors` *(opt)* | **Normative.** Error cases `E1..En`, with exact messages when a test or user can observe them. |
| `## Literals` *(opt)* | **Normative.** Exact externally visible strings/numbers: condition types & reasons, labels, annotations, metric names, env vars, HTTP paths, default values. |
| `## State and Concurrency` *(opt)* | Global/shared state, locks, caches, goroutines, idempotency, ordering guarantees. |
| `## Side Effects` *(opt)* | Kubernetes writes, events, git operations, HTTP calls, metrics, files written. |
| `## Examples` *(opt)* | Concrete input → output cases, as tables or Given/When/Then. Normative when they say so. |
| `## Freedom` | What the rewriter may choose freely (internal helpers, file split, algorithms) — the things tests MUST NOT depend on. |
| `## Notes` *(opt)* | Rationale, history, known quirks that are intentionally preserved. Informative. |

### 3.1 API section

* Written as one or more ` ```go ` fenced blocks containing **declarations only**: `type` definitions
  (with every field, its type, and struct tags verbatim), function and method signatures without bodies,
  `const` and `var` declarations with their values when the value is observable.
* MUST list every identifier that is (a) exported, (b) referenced by the unit's tests (Go tests in the
  same package can see unexported names), or (c) referenced from any other file of the same package
  that is not part of this unit. `speccheck` verifies this mechanically.
* Each declaration SHOULD carry a one-line comment saying what it does, or a reference to the
  behavior rule that defines it (`// see B4`).
* Kubebuilder markers (`// +kubebuilder:...`) and RBAC markers are part of the API and are copied
  verbatim, because they generate CRDs and RBAC manifests.

### 3.2 Rule syntax

Each rule is one Markdown list item that starts with a bold ID:

```
- **B7** WHEN the PullRequest is merged externally (state changes to merged on the SCM)
  THEN the controller MUST delete the PullRequest resource and MUST NOT call Merge again.
```

* IDs are `B<n>` (behavior), `E<n>` (errors), `L<n>` (literals), `S<n>` (state/concurrency),
  `X<n>` (side effects), `EX<n>` (examples). IDs are unique within a spec and never reused after
  deletion (leave a gap).
* Use RFC 2119 keywords in capitals: MUST, MUST NOT, SHOULD, SHOULD NOT, MAY.
* Prefer the shapes `WHEN <trigger> THEN <outcome>`, `GIVEN <state> WHEN ... THEN ...`, or a plain
  invariant (`<thing> MUST always ...`).
* Quote exact strings with backticks. If a test compares an error message or log line, the rule MUST
  give it verbatim; otherwise say "an error wrapping X" and leave wording free.
* Reference other units as `[[unit-id]]` and their rules as `[[unit-id#B3]]`.
* When an ordering matters (status update before requeue, label applied before merge), say so
  explicitly: tests often observe intermediate states.

### 3.3 Freedom section

Anything not stated as MUST/MUST NOT is free. The Freedom section names the tempting-but-irrelevant
details explicitly (e.g. "log message wording", "helper decomposition", "whether a map or slice is
used internally") so rewriters don't waste effort matching them and reviewers don't flag them.

## 4. Blind-rewrite protocol

1. `hack/blindrewrite/prepare.sh <unit-id> <workdir>` copies the repository **without `.git`**, deletes
   the unit's `implements` files and its held-out `tests`, and leaves everything else (other packages,
   other specs, docs).
2. The rewriter receives only `<workdir>` and the spec. It MUST NOT read the original sources, git
   history, or any other copy of the repository. It may write scratch tests and MUST compile the module.
3. `hack/blindrewrite/verify.sh <unit-id> <workdir>` restores the held-out tests, runs `go build ./...`,
   `go vet` on the package and the spec's `test_cmd`, and reports the share of non-trivial source lines
   that are identical to the original (a leak indicator: independent rewrites score low).
4. A failing test is triaged as one of: **spec gap** (the spec didn't say it — fix the spec, never the
   test), **rewrite error** (the spec said it — the rewrite was wrong), or **flaky test**
   (fails on the original too). Only spec gaps change the spec.
5. A unit is **certified** when at least two independent blind rewrites pass `verify.sh`.
6. Controller-package suites bind fixed ports (git server `5000+N`, webhook `3333+N`), so verify runs
   and any rewriter scratch tests that use envtest under `internal/controller` MUST be serialized
   (e.g. `flock <lockfile> hack/blindrewrite/verify.sh ...`). A failure with `bind: address already in use`
   is an environment fault, not a test result: re-run it.
7. `hack/blindrewrite/overlap.sh <unit> <w1> <w2>` is the leakage control: two independent rewrites
   should resemble each other at least as much as either resembles the original.

## 5. Checking specs

```
go run ./hack/speccheck                 # structure + API coverage for every spec
go run ./hack/speccheck -coverage       # also: every .go file is owned by exactly one unit
go run ./hack/speccheck specs/x.spec.md # one spec
```
