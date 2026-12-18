# CommitStatus controller, and conventions shared by all gates

This file has four parts:

1. **The CommitStatus controller** (rules `CS-*`). A `CommitStatus` is the single object through which the system
   reports a phase (`pending`, `success`, `failure`) for one commit SHA. This controller copies it to the SCM.
2. **Gate conventions** (rules `GATE-*`). A *gate* is a controller that writes CommitStatuses: TimedCommitStatus,
   ArgoCDCommitStatus, GitCommitStatus, WebRequestCommitStatus, ScheduledCommitStatus and
   DependentsSuccessfulCommitStatus. They share how the child CommitStatus is named, labelled, owned, written,
   cleaned up and reported in Events. The per-gate files refer to these rules.
3. **Template additions** (rules `TPL-*`) for the URL/description templates of ArgoCD, WebRequest and
   DependentsSuccessful gates. The base language is `change-transfer-policy.md` rule CTP-T2.
4. **The expression language** (rules `EXPR-*`), used by WebRequest and Git gates. This is the one shared
   definition of the expression language; `change-transfer-policy.md` rule CTP-L1 uses the same language.

All rules in `common.md` apply. Schemas: `config/crd/bases/promoter.argoproj.io_commitstatuses.yaml`, and the CRD
of each gate kind.

---

## Part 1: CommitStatus controller

### Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| CommitStatus | read; write `status` | `metadata.generation`, `spec.*`, `status.sha`, `status.phase`, `status.id`, `status.observedGeneration`, `status.conditions` |
| GitRepository | read only | `spec.scmProviderRef`, and the provider-specific repository fields (see `git-repository.md`) |
| ScmProvider / ClusterScmProvider and its Secret | read only | see `scm-provider.md` |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.commitStatus.workQueue.*` |

The CRD enforces these, so the controller can rely on them:

- `spec.sha` matches `^([a-f0-9]{40}|[a-f0-9]{64})$`. The API server rejects other values with its standard
  messages; the suite checks for `should be at least 40 chars long`, `may not be more than 64 bytes`, and a message
  that names `spec.sha`.
- `spec.url` is empty or a valid `http`/`https` URL. Invalid values are rejected with `must be a valid URL`, or a
  pattern error containing `in body should match`.
- `spec.phase` is one of `pending`, `success`, `failure` and defaults to `pending`.
- `spec.publishTo` is a set of `scm` values, defaulting to `["scm"]`. Other values are rejected with a message
  naming `spec.publishTo`.

`spec.publishTo` has three meanings:

| Value | Meaning |
| --- | --- |
| absent | the CRD default `["scm"]` applies |
| contains `scm` | publish to the SCM |
| `[]` (explicit empty list) | keep the status in Kubernetes only; never contact the SCM |

### Evaluation

To *evaluate* a CommitStatus `S`:

- **CS-1** If `S` no longer exists, do nothing.
- **CS-2** *Already published.* Before changing anything, compute `alreadyPublished`. It is true only when all of
  these hold:
  - `S.status.observedGeneration == S.metadata.generation`
  - `S.status.sha == S.spec.sha`
  - `S.status.phase == S.spec.phase`
  - the `Ready` condition exists with status `True`.
- **CS-3** Check the instance ID (rule C-25). On drift the evaluation fails.
- **CS-4** If `spec.sha` or `spec.phase` is empty, the evaluation succeeds at once. Nothing is published, no Event
  is emitted, and `status.sha`/`status.phase`/`status.id` are not changed.
- **CS-5** If `alreadyPublished` is true, skip CS-6 and CS-7. Nothing is sent to the SCM and no Event is emitted.
- **CS-6** *Kubernetes only.* If `spec.publishTo` does not contain `scm` (this includes the explicit `[]`):
  - set `status.sha = spec.sha` and `status.phase = spec.phase`;
  - clear `status.id` (empty or absent);
  - do not read the GitRepository, ScmProvider or Secret. The CommitStatus MUST reach `Ready=True` even if they
    do not exist.
- **CS-7** *Publish.* Otherwise:
  1. Resolve `spec.gitRepositoryRef.name` (a GitRepository in `S`'s namespace) to its ScmProvider or
     ClusterScmProvider and that provider's Secret, as `git-repository.md` and `scm-provider.md` describe. If any
     of them is missing or invalid, the evaluation fails. The error description MUST start with
     `failed to get CommitStatus provider: `.
  2. Perform `scm.md` "Operation: set commit status" for that provider with: the commit `spec.sha`, the context
     name `spec.name`, the description `spec.description`, the target URL `spec.url`, and the state `spec.phase`.
  3. If the operation fails, the evaluation fails. The error description MUST start with
     `failed to set CommitStatus state for "<S.metadata.name>": `.
  4. On success set `status.sha = spec.sha`. Set `status.phase` to the phase the provider reports back (for most
     providers this is `spec.phase`; see `scm.md`). Set `status.id` to the identifier the SCM assigned to the
     status, or leave it empty for providers that assign none (see `scm.md`).
- **CS-8** If `alreadyPublished` was false, emit a `Normal` Event on `S`. The reason is `CommitStatusSet` and the
  message is `Commit status <S.metadata.name> set to <spec.phase> for hash <spec.sha>`. This also applies to the
  Kubernetes-only path (CS-6).
- **CS-9** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34).
- **CS-10** If any step fails, the evaluation fails (rule C-31). `status.sha`, `status.phase` and `status.id` keep
  their previous values.

Note: because of CS-2, a CommitStatus that is already `Ready=True` and published for the current generation is
not sent again. A change to `spec` always increments `metadata.generation`, so it is always published.

### When to evaluate

- **CS-20** Evaluate a CommitStatus soon after it is created, after each change to its `metadata.generation`, and
  for every existing CommitStatus at process start.
- **CS-21** A CommitStatus is not re-evaluated on a timer after a successful evaluation. After a failed evaluation,
  retry as rule C-35 says.
- **CS-22** Status-only changes (including changes this controller made) do not need to trigger an evaluation.

---

## Part 2: Gate conventions

In this part `P` is the gate object (the *parent*), `B` is an environment branch, and `key` is the gate's commit
status key. Each gate file defines what `key` is and which SHA, phase, description and URL to report.

### Child CommitStatus

- **GATE-1** *Stem.* Each gate kind has a stem:

  | Kind | Stem | Parent label key |
  | --- | --- | --- |
  | TimedCommitStatus | `timed` | `promoter.argoproj.io/timed-commit-status` |
  | ArgoCDCommitStatus | `argo-cd` | `promoter.argoproj.io/argo-cd-commit-status` |
  | GitCommitStatus | `git` | `promoter.argoproj.io/git-commit-status` |
  | WebRequestCommitStatus | `web-request` | `promoter.argoproj.io/web-request-commit-status` |
  | ScheduledCommitStatus | `scheduled` | `promoter.argoproj.io/scheduled-commit-status` |
  | DependentsSuccessfulCommitStatus | `dependents-successful` | `promoter.argoproj.io/dependents-successful-commit-status` |

  (The stem is the Kind without the `CommitStatus` suffix, converted from PascalCase to kebab-case. A dash goes
  before an upper-case letter that is not the first character and whose previous character is lower-case, or whose
  next character is lower-case. All letters are then lower-cased. The parent label key is
  `promoter.argoproj.io/<stem>-commit-status`.)
- **GATE-2** *Name.* The child CommitStatus for `(P, B)` is in `P`'s namespace and is named
  `SafeName(P.metadata.name + "-" + B + "-" + stem)` (rule C-50).
- **GATE-3** *Labels.* The child has exactly these labels set by the gate:
  - parent label key (GATE-1): `SafeLabel(P.metadata.name)` (rule C-51)
  - `promoter.argoproj.io/environment`: `SafeLabel(B)`
  - `promoter.argoproj.io/commit-status`: `key` (not shortened)
  - `promoter.argoproj.io/instance-id`: only as rule C-24 says.
- **GATE-4** *Owner.* `metadata.ownerReferences` holds exactly one entry written by the gate:
  `apiVersion: promoter.argoproj.io/v1alpha1`, `kind: <P's Kind>`, `name` and `uid` of `P`, `controller: true`,
  `blockOwnerDeletion: true`.
- **GATE-5** *Spec.*
  - `spec.gitRepositoryRef.name`: the referenced PromotionStrategy's `spec.gitRepositoryRef.name`.
  - `spec.name`: `key + "/" + B`, except where a gate file says otherwise (DependentsSuccessfulCommitStatus uses
    `key` alone).
  - `spec.sha`, `spec.phase`, `spec.description`: as the gate file says. An empty description means the field is
    absent.
  - `spec.url`: only when the gate file says so; otherwise absent.
  - `spec.publishTo`: GATE-7.
- **GATE-6** *Write.* If the child exists, update it to match GATE-2 to GATE-5. Fields those rules do not mention,
  including `status`, MUST be left alone. Server-side apply with forced ownership is the recommended way, with
  field manager `promoter.argoproj.io/<lower-case kind>-controller`:

  | Kind | Field manager |
  | --- | --- |
  | TimedCommitStatus | `promoter.argoproj.io/timedcommitstatus-controller` |
  | ArgoCDCommitStatus | `promoter.argoproj.io/argocdcommitstatus-controller` |
  | GitCommitStatus | `promoter.argoproj.io/gitcommitstatus-controller` |
  | WebRequestCommitStatus | `promoter.argoproj.io/webrequestcommitstatus-controller` |
  | ScheduledCommitStatus | `promoter.argoproj.io/scheduledcommitstatus-controller` |
  | DependentsSuccessfulCommitStatus | `promoter.argoproj.io/dependentssuccessfulcommitstatus-controller` |

  The CommitStatus controller itself uses `promoter.argoproj.io/commitstatus-controller` for status writes.
- **GATE-7** *publishTo.* If `P.spec.publishTo` is present, copy it exactly. An explicit empty list MUST stay an
  explicit empty list `[]` on the child, also when the child held a non-empty list before. (Server-side apply alone
  does not do this: the API server drops the empty list and the CRD default comes back. Follow it with a merge
  patch, or use an update.) If `P.spec.publishTo` is absent, do not set the field, so the CommitStatus CRD default
  applies. Note: every gate CRD defaults `spec.publishTo` to `["scm"]`, so through the API server it is normally
  present. The original implementation fails the "changed to `[]`" case; this spec requires the correct behaviour.
- **GATE-8** *Readiness input.* When a gate applies child readiness (rule C-33), the children are the
  CommitStatuses it wrote (or kept, where the gate file says so) during this evaluation, in the state the API
  server returned from the write. `<Kind>` is `CommitStatus` and the not-ready reason is `CommitStatusesNotReady`.

### Orphans

- **GATE-10** A CommitStatus in `P`'s namespace is an *orphan* of `P` if all of these hold:
  - (a) its controller owner reference has `P`'s `uid`;
  - (b) its parent label (GATE-1) is `SafeLabel(P.metadata.name)`;
  - (c) it is not one of the children written or kept in this evaluation.

  Delete each orphan. A CommitStatus that is already gone is not an error. For each deletion emit a `Normal` Event
  on `P` with reason `OrphanedCommitStatusDeleted` and message `Deleted orphaned CommitStatus <name>`.
  CommitStatuses that fail (a) or (b) MUST NOT be deleted by this rule. (Gate files add legacy clean-up rules that
  match other CommitStatuses.)
- **GATE-11** Orphan deletion runs only after every child of the evaluation was written successfully. If the
  evaluation fails earlier, nothing is deleted.

### Phase-change Event

- **GATE-20** When a gate reports a phase for branch `B` that differs from the *previous phase* for `B`, it emits
  an Event on `P`:
  - `type`: `Warning` if the new phase is `failure`, otherwise `Normal`;
  - `reason`: `CommitStatusPhaseChanged`;
  - `message`: `Commit status "<key>" for environment branch <B> changed from <old> to <new>`, where `<old>` is
    the previous phase, or `<none>` if there is none.

  If the phases are equal, no Event is emitted. Each gate file says where the previous phase comes from (the
  gate's own previous status, or the existing child's `spec.phase`).

### Applicable environments

- **GATE-30** For a PromotionStrategy `PS`, a key `k`, and a side `r` (`proposed` or `active`), the *applicable
  environments* are the entries of `PS.spec.environments`, in order, for which `k` appears as a `key` in either:
  - the global selector list (`PS.spec.proposedCommitStatuses` if `r` is `proposed`, else
    `PS.spec.activeCommitStatuses`), or
  - that environment's own list (`spec.environments[].proposedCommitStatuses` or `.activeCommitStatuses`).

### Watching the PromotionStrategy

- **GATE-40** When a PromotionStrategy changes in a way a gate file names, every gate of that kind in the same
  namespace whose `spec.promotionStrategyRef.name` equals the PromotionStrategy's name MUST be evaluated within
  10 seconds, whatever the requeue settings. Creation and deletion of the PromotionStrategy count as changes,
  unless the gate file says otherwise.

---

## Part 3: Template language (URL and description templates)

Used by `ArgoCDCommitStatus.spec.url.template`, `DependentsSuccessfulCommitStatus.spec.url.template`, and
`WebRequestCommitStatus` `spec.descriptionTemplate`, `spec.urlTemplate`, `spec.httpRequest.urlTemplate`,
`.methodTemplate`, `.headerTemplates`, `.bodyTemplate`. Each use defines a *data root* (the value of `.`).

- **TPL-1** The language, the function set and the field-naming rule are those of `change-transfer-policy.md` rule
  CTP-T2 (Go `text/template`; slim-sprig generic functions minus `env`, `expandenv`, `getHostByName`, plus
  `urlQueryEscape`; Go field names). Only the data root differs; each use defines it. The rules below add what
  CTP-T2 does not cover or what gates need in addition.
- **TPL-2** In `range` over a map, keys are visited in ascending order. `{{ range $k, $v := … }}`, `$` (the data
  root), `{{ else if … }}` and `{{- … -}}` trimming are used by gate templates and MUST work.
- **TPL-3** *Field access on maps and nil.* `.Name` on a map gives the value under key `Name`; a missing key gives
  the *missing value* (TPL-4). Reading a field of a nil reference to an object is an execution error (as in
  CTP-T2); reading a key of a missing map value gives the missing value again, without error.
- **TPL-4** *Options.* A use may pass a list of options (`ArgoCDCommitStatus` and `DependentsSuccessfulCommitStatus`
  pass `spec.url.options`; WebRequest templates pass none). Supported options:
  - `missingkey=default` or `missingkey=invalid`: a missing map key yields "no value", printed as `<no value>`.
  - `missingkey=zero`: a missing map key yields the zero value of the map's value type: `""` for maps of strings.
    For maps of untyped values the zero value is nil, which still prints `<no value>`.
  - `missingkey=error`: a missing map key makes the render fail.
  - Any other option string makes the render fail. (The original implementation crashes the evaluation instead;
    treat it as an evaluation error.)
- **TPL-5** *Printing.* A printed value is formatted like this:

  | Value | Printed as |
  | --- | --- |
  | string | as is |
  | integer | decimal |
  | float | shortest form that reads back the same: `42`, `1.5`; exponent form for very large or small values (`1e+21`) |
  | bool | `true` / `false` |
  | missing value (TPL-3, TPL-4) | `<no value>` |
  | nil reference to an object | `<nil>` |
  | list | `[a b c]` (elements space-separated) |
  | map | `map[k1:v1 k2:v2]`, keys in ascending order |
  | timestamp | `YYYY-MM-DD HH:MM:SS +0000 UTC` (fractional seconds only if non-zero) |
- **TPL-6** If parsing or executing a template fails, the evaluation that uses it fails. The error description
  SHOULD include the template error.
- **TPL-7** *More field-name exceptions.* In addition to the exceptions listed in CTP-T2, these JSON names map to
  these field names (they occur in gate objects):

  | JSON name | Field name |
  | --- | --- |
  | `argocdCommitStatus` | `ArgoCDCommitStatus` |
  | `github` | `GitHub` |
  | `gitlab` | `GitLab` |
  | `httpRequest` | `HTTPRequest` |
  | `httpRequestVariables` | `HTTPRequestVariables` |
  | `oauth2` | `OAuth2` |
  | `projectId` | `ProjectID` |
  | `scmSyncedSpecDigest` | `SCMSyncedSpecDigest` |
  | `tls` | `TLS` |
  | `url` in `ArgoCDCommitStatus.spec` and `DependentsSuccessfulCommitStatus.spec` | `URL` |
  | `urlTemplate` in `spec.httpRequest` | `URLTemplate` |

  These keep the plain rule: `url` in `CommitStatus.spec` and in gate status entries (`Url`), and
  `spec.urlTemplate` of WebRequestCommitStatus (`UrlTemplate`). `.Kind` and `.APIVersion` exist on objects but MAY
  be empty.
- **TPL-8** These sub-objects are *inlined*: their fields appear directly on the parent:
  - the common SCM provider fields in `ScmProvider.spec`;
  - the environment status in `DependentsSuccessfulCommitStatus.status.environments[]` (`Phase`, `Description`,
    `Url`, `ReportedSha` directly on the entry).

---

## Part 4: Expression language

Used by `WebRequestCommitStatus` (`spec.success.when.*`, `spec.mode.trigger.*`,
`spec.httpRequest.httpRequestVariables.expression`), `GitCommitStatus.spec.expression`, and the pull request label
expression of `change-transfer-policy.md` (CTP-L1). Each use defines its environment and result type.

The language is expr-lang `expr` v1.17. Implementations MUST implement the subset below with these semantics, and
SHOULD implement the rest of the language and its built-in functions.

### Syntax

- **EXPR-1** Literals: integers (`42`, `1_000`, `0x1F`), floats (`1.5`, `1e3`), strings in `"…"` or `'…'` (with
  `\n \t \" \\ \uXXXX` escapes) or `` `raw` ``, `true`, `false`, `nil`, lists `[a, b]`, maps `{a: 1, "b-c": 2}`
  (keys are identifiers or strings). Trailing commas and newlines inside literals are allowed.
- **EXPR-2** Operators, from lowest to highest precedence:

  | Precedence | Operators | Notes |
  | --- | --- | --- |
  | lowest | `cond ? a : b`, `let x = v; body` | ternary and binding |
  | | `\|` | pipe: `a \| f(b)` means `f(a, b)` |
  | | `or`, `\|\|` | |
  | | `and`, `&&` | |
  | | `==` `!=` `<` `>` `<=` `>=` `in` `not in` `matches` `contains` `startsWith` `endsWith` | non-associative in practice |
  | | `..` | integer range, inclusive |
  | | `+` `-` | |
  | | unary `not` `!` | its operand extends over higher-precedence operators: `!a * b` is `!(a * b)` |
  | | `*` `/` `%` | |
  | | unary `-` `+` | |
  | | `**` `^` | power, right-associative |
  | highest | `??` | nil-coalescing (binds tighter than every other binary operator) |

  Postfix forms bind tightest of all: member access `a.b`, optional member access `a?.b`, index `a[i]`,
  `a?.[i]`, slice `a[i:j]`, and calls `f(x)`.
- **EXPR-3** Predicates: `{ … }` is a closure for the collection functions. Inside it `#` is the current element and
  `.Field` is shorthand for `#.Field`. The collection functions also accept a bare predicate expression as the
  second argument (`find(list, .Branch == "x")`).

### Semantics

- **EXPR-10** *Member access* `a.b` and `a["b"]`:
  - map: the value under key `b`; a missing key gives the zero value of the map's value type (nil for maps of
    untyped values, `""` for maps of strings, nil for maps of lists).
  - structured object (field names of CTP-T2 and TPL-7): the field `b`. An unknown field is an error (a compile error when the
    environment is typed, EXPR-21; a run-time error otherwise).
  - nil (including a nil reference to an object): **run-time error** (`cannot fetch b from <nil>`).
  - `a?.b` gives nil instead of the error when `a` is nil.
- **EXPR-11** `a ?? b` gives `b` if `a` evaluates to nil, else `a`. It does not catch errors: `Response.X ?? 1`
  still fails when `Response` is nil.
- **EXPR-12** An identifier that is not in the environment evaluates to nil (untyped environments) or is a compile
  error (typed environments, EXPR-21).
- **EXPR-13** Numbers: integers and floats mix freely. `+ - * %` on two integers give an integer, otherwise a float;
  `/` always gives a float (`7 / 2` is `3.5`). `==` compares numbers by value across kinds (`42 == 42.0`).
  Numbers that came from JSON are floats.
- **EXPR-14** `==` and `!=` between values of different non-numeric types give false/true without error. Ordering
  operators (`<` etc.) between incompatible types are a run-time error. `+` on two strings concatenates; `+` between
  a string and a number is an error.
- **EXPR-15** `and`/`or` short-circuit. `!`/`not` need a bool.
- **EXPR-16** `in`: element of a list, or key of a map. `contains`, `startsWith`, `endsWith`: string tests.
  `matches`: the right side is a regular expression (RE2 syntax) searched in the left side.
- **EXPR-17** Built-in functions that MUST work: `len`, `string`, `int` (also parses a string), `float` (also parses
  a string), `trim`, `upper`, `lower`, `split`, `join`, `replace`, `hasPrefix`, `hasSuffix`, `find`, `findIndex`,
  `filter`, `map`, `all`, `any`, `none`, `one`, `count`, `sum`, `first`, `last`, `keys`, `values`, `toJSON`,
  `fromJSON`, `now()`, `duration`, `date`, `abs`, `max`, `min`. `now()` returns the current time; on a time value,
  `.Unix()` returns seconds since the epoch as an integer. `find` returns nil when nothing matches.
- **EXPR-18** A compile error or a run-time error is an *expression error*. Each use says what happens then; usually
  the evaluation of the gate fails.

### Environment

- **EXPR-20** The environment is a map from variable names to values. Kubernetes objects in it are structured objects
  with the field names of CTP-T2 and TPL-7; nested maps that came from JSON (HTTP bodies, stored outputs) are maps
  whose keys are the JSON keys as written. Maps returned by expressions keep their keys as written.
- **EXPR-21** *Typed environment.* When a use says the environment is typed, the expression is checked against the
  declared types when it is compiled: unknown variables and unknown fields are compile errors, and the result must
  have the declared type.
- **EXPR-22** Implementations MAY cache compiled expressions keyed by the expression text.
