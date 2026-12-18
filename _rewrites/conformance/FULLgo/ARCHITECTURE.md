# GitOps Promoter (blind Go rewrite): architecture

Go module `promoter`, one binary (`cmd/promoter`), built on controller-runtime v0.25 / client-go v0.37.
Specs: `../specs/` (start with `README.md`, `common.md`). Every MUST rule and exact string matters: a hidden
black-box suite checks them.

## 1. Build, run, test

```sh
cd impl
./build.sh                      # -> bin/promoter   (GOFLAGS=-p=2, offline module cache, Go 1.27 toolchain)
./run.sh                        # execs bin/promoter; keeps the caller's cwd (env paths may be relative)
. hack/env.sh                   # same environment for go build / go test / go vet by hand
go build ./... && go vet ./internal/<yourpkg>/...
go test ./internal/<yourpkg>/...
hack/deps.sh                    # ONLY if you import a module that is not in go.mod yet (see 6.)
hack/gen.sh                     # ONLY after editing api/v1alpha1 types (regenerates deepcopy)
```

Machine rules: always `GOFLAGS=-p=2` (hack/env.sh sets it); one build at a time; never `go mod tidy`; never
read/import anything of the original project (see task rules). Stop every process you start **by PID**.

### devcluster (one per sandbox: its ports 9100-9107 are fixed)

```sh
W=/tmp/claude-0/s/396843631565/scratchpad/blind/FULLgo
# reuse it if $W/scratch/dev.pid names a live process; otherwise:
nohup $W/tools/devcluster -full -dir $W/scratch/dev > $W/scratch/dev.log 2>&1 & echo $! > $W/scratch/dev.pid
cat $W/scratch/dev.log          # prints the env below, the SCM endpoints, token `devtoken`, admin API on :9100
export KUBECONFIG=$W/scratch/dev/main.kubeconfig SSL_CERT_FILE=$W/scratch/dev/scm-ca.pem \
       GIT_SSL_CAINFO=$W/scratch/dev/scm-ca.pem PROMOTER_WEBHOOK_RECEIVER_ADDR=127.0.0.1:3433
nohup $W/impl/bin/promoter > $W/scratch/promoter-<you>.log 2>&1 & echo $!   # stop later: kill <that PID>
K=$W/tools/k8s/kubectl          # kubectl (uses $KUBECONFIG)
```

The cluster has all promoter CRDs plus Argo CD `applications.argoproj.io`; controller namespace `default`;
remote clusters `dev` and `staging` (kubeconfig Secrets `default/dev`, `default/staging`). SCM server admin API:
`$W/tools/SCM_SERVER.md` (create repos, push commits, inspect PRs/statuses, inject faults, `POST /api/reset`).

**Several agents at once.** Only one promoter may use namespace `default` and port 3433. To test in parallel
with others, run your own instance: copy `main.kubeconfig`, set its context namespace to your own namespace
(e.g. `m2`), create that namespace and a `ControllerConfiguration` named `promoter-controller-configuration`
in it (copy the one in `default`) with `spec.instanceID: m2`, put the label
`promoter.argoproj.io/instance-id: m2` on every object you create (also Secrets), and set
`PROMOTER_WEBHOOK_RECEIVER_ADDR=127.0.0.1:0` (any free port) unless you test webhooks. Use repo names with
your module prefix on the SCM server, and never call `/api/reset` while others work.

## 2. Layout and ownership

Edit **only your own files**. Need a change elsewhere? Make the smallest possible edit, keep it
backward-compatible, and list it in your report.

| Path | Owner | What |
| --- | --- | --- |
| `cmd/promoter/main.go` | lead | process: kubeconfig, namespace, CC at start-up, cache filters, manager, signals, drift exit, webhook listener, registers every `Setup` |
| `api/v1alpha1/*` | lead (frozen) | typed models of all CRDs (+ generated deepcopy). Schema mismatch? minimal edit + `hack/gen.sh` + report |
| `internal/core` | lead | Runtime, status/Ready/Events, SSA apply, finalizers, names (SafeName/SafeLabel), durations, rate limiters, triggers, HTTP/TLS |
| `internal/resolve` | lead | GitRepository → ScmProvider/ClusterScmProvider → Secret (C-80..C-84, exact C-82 texts) |
| `internal/tmpl`, `internal/exprlang` | lead | template language (commit-status.md Part 3) and expression language (Part 4) |
| `internal/controllers/{controllerconfig,scmprovider,gitrepository}` | lead | done |
| `internal/deps` | lead | pins extra modules (jwt, cron) |
| `internal/git/**` | **M1** | git.md. Frozen API in `api.go` |
| `internal/scm/**` | **M1** | scm.md + scm-*.md, all 7 providers + `fake`. Frozen API in `api.go` |
| `internal/controllers/promotionstrategy/**` | **M2** | promotion-strategy.md |
| `internal/controllers/changetransferpolicy/**` | **M2** | change-transfer-policy.md |
| `internal/controllers/ctphistory/**` | **M2** | change-transfer-policy-history.md |
| `internal/controllers/restoreactivecommit/**` | **M2** | restore-active-commit.md |
| `internal/controllers/pullrequest/**` | **M3** | pull-request.md |
| `internal/controllers/commitstatus/**` | **M3** | commit-status.md Part 1 (CommitStatus controller) |
| `internal/webhook/**` | **M3** | webhook-receiver.md (`NewHandler(rt) http.Handler`; main binds the listener) |
| `internal/controllers/gates/**` | **M4** | shared GATE-* helpers (commit-status.md Part 2) |
| `internal/controllers/{timed,argocd,gitcs,webrequest,scheduled,dependents}/**` | **M4** | the six gate kinds |
| `internal/clusters/**` | **M4** | C-70..C-72 local + remote clusters (Argo CD Applications) |

Every controller package exposes `func Setup(rt *core.Runtime) error`, already called from `main.go` (do not
edit main). Add any number of files inside your own directories.

## 3. The Runtime (`internal/core`)

`rt *core.Runtime` is passed to every `Setup`. Fields/methods you use:

- `rt.Client` — controller-runtime client. Reads come from the shared informer cache, **already filtered** by
  instance ID (C-21/C-22) and scope (C-14): hidden objects simply do not exist (Get → NotFound with the API
  server's text `<plural>.promoter.argoproj.io "<name>" not found`). Writes go to the API server.
  Secrets and Namespaces are not cached: `rt.Client` reads them directly (unfiltered).
- `rt.API` — direct, unfiltered reader (use `rt.Visible(obj)` to apply C-14/C-21/C-22/C-27 yourself).
- `rt.GetFresh(ctx, key, obj)` — direct API read with visibility rules; use it for the object under evaluation.
- `rt.GetSecret(ctx, ns, name)` — Secret read with C-27 filtering (hidden → `secrets "<name>" not found`).
- `rt.Namespace` (controller namespace), `rt.InstanceID` (start-up value, "" = none), `rt.Startup` (CC at
  start-up: rate limiters, scope, `watchLocalApplications`), `rt.NamespaceScope`.
- `rt.CheckInstanceID(ctx)` — rule C-25; **call first in every evaluation** (all kinds except CC); on error the
  evaluation fails with it.
- `rt.LiveConfig(ctx)` — current CC (C-11); errors already read `failed to get global promotion configuration: …`
  (C-17). `rt.RequeueDuration(ctx, core.SectionX)` — live `workQueue.requeueDuration`.
  `rt.ClusterScmProviderEnabled(ctx)` (used by resolve).
- `rt.ControllerOptions(core.SectionX)` — controller options with the C-15 rate limiter from the start-up CC and
  `maxConcurrentReconciles` (`""` for kinds without a section). Always pass it via `WithOptions`.
- `rt.Trigger(core.KindX)` — cross-controller wake-ups (section 4).
- `rt.Events` — Events (C-40..C-43): `rt.Events.Normal(obj, reason, msg)`, `rt.Events.Warning(obj, reason, msg)`,
  `rt.Events.Event(obj, type, reason, action, msg)`. Ready-transition Events are emitted by WriteStatus; do not
  emit them yourself.
- `rt.Apply(ctx, u, core.FieldManager(kind))` / `rt.ApplyInto(...)` — server-side apply with force for child
  objects you own (C-24 instance label and C-26 adoption handled). Build `u` with
  `core.NewApplyObject(kind, ns, name)` and set only the fields you own; owner refs via `rt.OwnerReference(owner)`.
- `rt.AddFinalizer / rt.RemoveFinalizer(ctx, obj, f)` (optimistic-locked, retried on conflict),
  `rt.PatchFinalizersOnce` (Secrets, SP-10). Finalizer names: `core.Finalizer*`. Labels: `core.Label*`.
- `rt.HTTPClient(timeout)` / `rt.HTTPTransport()` / `rt.TLSConfig()` — trust `SSL_CERT_FILE` (C-8). Use these
  for every outgoing HTTPS call. git gets `GIT_SSL_CAINFO` from the inherited environment.
- `rt.GitWorkDir` — private temp dir for local git copies (M1).
- `rt.Shutdown(reason)` — process exit 0 (only the CC controller uses it).
- Names: `core.SafeName`, `core.SafeLabel`, `core.SafeNameWithHash`, `core.CTPName`, `core.HistoryName`,
  `core.GateChildName`, `core.Quote`, `core.ShortSHA`. Durations: `core.ParseDuration`, `core.FormatDuration`.
  C-55: `core.DependentsError`.
- Resolution: `resolve.Resolve(ctx, rt, ns, gitRepoName)` → `*resolve.Result` (GitRepository, provider spec/kind/
  name, Secret) or the exact C-82 error; `resolve.AsMissing(err)` for PR-14.
- Templates: `tmpl.Render(text, data, options...)`; expressions: `exprlang.CompileUntyped/CompileTyped/Run`.

## 4. Writing a controller (pattern)

```go
func Setup(rt *core.Runtime) error {
    r := &reconciler{rt: rt}
    return ctrl.NewControllerManagedBy(rt.Mgr).
        Named("changetransferpolicy").                       // lower-case kind, unique
        For(&v1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(/* spec says when to evaluate */)).
        Owns(&v1alpha1.PullRequest{}) / Watches(&X{}, handler.EnqueueRequestsFromMapFunc(f)).
        WatchesRawSource(rt.Trigger(core.KindChangeTransferPolicy).Source()). // required if anyone triggers you
        WithOptions(rt.ControllerOptions(core.SectionChangeTransferPolicy)).
        Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    obj := &v1alpha1.ChangeTransferPolicy{}
    if err := r.rt.GetFresh(ctx, req.NamespacedName, obj); err != nil {   // not the cache: see NOTES.md
        if apierrors.IsNotFound(err) { return ctrl.Result{}, nil }
        return ctrl.Result{}, err
    }
    orig := obj.DeepCopy()
    res, child, err := r.evaluate(ctx, obj)        // first step: r.rt.CheckInstanceID(ctx)
    // evaluate fills obj.Status (on failure: whatever the spec says survives); child from core.ChildReadiness
    if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
        return ctrl.Result{}, werr                  // failed evaluation -> C-15 back-off retry
    }
    return res, nil                                 // res.RequeueAfter = periodic re-evaluation
}
```

- **Status** is written **only** through `rt.WriteStatus(ctx, orig, obj, evalErr, child)`: it sets Ready
  (C-31/C-32/C-33), `observedGeneration`, `instanceID`, merge-patches the status diff (no write if unchanged,
  C-38), falls back to a Ready-only write when the API server rejects the status (C-37), emits the Ready
  transition Event (C-42), and returns the error to return from Reconcile. Never call `Status().Update`.
- **Retries**: returning an error = failed evaluation → C-15 back-off (per-section rate limiter). Periodic
  evaluation = `ctrl.Result{RequeueAfter: d}` with `d` from `rt.RequeueDuration`. Do not return both.
- **Triggers** (in-process wake-ups, not rate limited): `rt.Trigger(core.KindX).Enqueue(ns, name)` /
  `EnqueueAfter(ns, name, d)`. Known uses: webhook → CTP (M3→M2), PS nudge → CTP (M2), CTP → PullRequest wake
  (M2→M3), CTP → CTPH (M2), gates/CommitStatus changes reach CTPs through watches (M2 watches CommitStatus
  by label `promoter.argoproj.io/commit-status` etc.). The owning controller must add `WatchesRawSource`.
- **Predicates**: follow the spec's "When to evaluate" exactly (generation changes vs. any change). Deletion
  events of the main kind are usually not needed (finalizers make deletion an update).
- **Children**: SSA with `rt.Apply` and the field manager `core.FieldManager(kind)` (C-56). Child names via
  `core.SafeName*`/`core.GateChildName`. GATE-7: an explicit `publishTo: []` must be written as empty list (SSA
  drops it only if you omit it; M4 handles).
- **Events** besides Ready: `rt.Events.Normal/Warning(obj, reason, message)` with exact reasons from the spec.
- **Errors**: keep the spec's exact wrapping texts (`fmt.Errorf("failed to …: %w", err)`).
- Remote/local Argo CD clusters (M4): build your own caches/clients (e.g. `cluster.New`) and `rt.Mgr.Add` them;
  do **not** add Application types to the main cache (the CRD may be absent; manager creation would fail).

## 5. Frozen cross-module APIs

- `internal/git/api.go` (M1 implements; M2/M3/M4 call): `git.AccessFor(ctx, rt, res)`, `git.For(rt).Open(ctx,
  acc, identity)` → `*git.Repo` (`Close()` it) with `BranchTip`, `BranchTips`, `FetchNotes`, `CommitMetadata`,
  `DryMetadata`, `HydratorNote`, `History`, `HistoryOrTrailers`, `FirstParentLog`, `IsAncestor`,
  `HasConflict`, `ResolveConflict`, `WriteHistoryNote`, `Restore`, `GetRestoreState`, `Unblock`; pure helpers
  `ParseTrailers`, `TrailerMap`, `First`, `AddTrailer`, `EncodeHistoryNote`, `Trailer*` key constants.
- `internal/scm/api.go` (M1 implements; M3 and M4 call): `scm.NewProvider(ctx, rt, res)` → `scm.Provider`
  (`FindOpenPullRequest`, `GetPullRequest`, `CreatePullRequest`, `UpdatePullRequest`, `MergePullRequest`,
  `ClosePullRequest`, `AddLabels`, `RemoveLabels`, `PullRequestURL`, `SetCommitStatus`), and
  `scm.NewHTTPAuth(ctx, rt, res)` (WRCS-66/67).
- `internal/webhook.NewHandler(rt) http.Handler` (M3; main serves it on `PROMOTER_WEBHOOK_RECEIVER_ADDR`, opened
  only after caches synced and controllers started).

Until M1 lands, the stubs return `ErrNotImplemented`; consumers code against the signatures. Signature changes
need the lead (or: add a new function next to the old one, never break callers).

## 6. Dependencies

Already in go.mod: controller-runtime, client-go, apimachinery, apiextensions, expr, slim-sprig, json-patch,
golang-jwt/jwt/v5, robfig/cron/v3 (pinned via `internal/deps`). Prefer the standard library (`net/http`,
`encoding/json`) for SCM APIs: the fake SCM server's behaviour is specified at the HTTP level. If you must add
a module: import it, run `hack/deps.sh` (pins cached versions), and report it (go.mod is shared).

## 7. Process (lead, for reference)

Start-up: KUBECONFIG current context (namespace required, else exit 1) → `SSL_CERT_FILE` (exit 1 if bad) →
read CC with 15 s retry (missing → exit 1) → manager with cache `DefaultLabelSelector` = instance selector,
`DefaultNamespaces` = controller namespace when scope=Namespace, CC watched only by name in the controller
namespace with no label filter → register controllers → start → after controllers start and caches sync, bind
the webhook listener (bind failure → exit 1). SIGTERM/SIGINT → exit 0 (hard deadline 12 s). CC
`spec.instanceID` drift → CC status written, exit 0 (hard deadline 12 s).
