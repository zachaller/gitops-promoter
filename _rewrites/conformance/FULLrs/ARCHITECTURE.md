# GitOps Promoter (Rust rewrite) — architecture and module guide

Read this whole file before writing code. Specs (`WORKDIR/specs/*.md`) are the requirements; rule IDs (C-*, PR-*,
CTP-*, ...) are quoted in code comments next to the code that implements them. Never edit `WORKDIR/specs`,
`WORKDIR/crds`, `WORKDIR/tools`. Never read anything outside WORKDIR except third-party crates.

## 1. Layout (cargo workspace, one binary)

| Crate (dir) | Owner | Contents |
| --- | --- | --- |
| `crates/core` (`promoter-core`) | LEAD | everything shared: k8s access, caches, work queues, Context, typed CRD models, common.md helpers, status/Ready/Events, SCM resolution (C-80..C-84), git/SCM **service traits**, template language, expression language, value model |
| `crates/promoter` (bin `promoter`) | LEAD | `main.rs` (process: C-1..C-17, C-28, signals), `base/` controllers: ControllerConfiguration, ScmProvider, ClusterScmProvider, GitRepository |
| `crates/gitscm` (`promoter-gitscm`) | **M1** | git.md + scm.md + scm-*.md: implements `GitService`/`GitRepo`/`ScmService`/`ScmClient` |
| `crates/promotion` (`promoter-promotion`) | **M2** | PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, RestoreActiveCommit |
| `crates/pullrequest` (`promoter-pullrequest`) | **M3** | PullRequest controller, CommitStatus controller (commit-status.md Part 1), webhook receiver |
| `crates/gates` (`promoter-gates`) | **M4** | ArgoCD (incl. remote clusters C-70..C-72), Git, WebRequest, Scheduled, Timed, DependentsSuccessful gates (+ shared gate conventions, commit-status.md Part 2, as a module inside this crate) |

Files are disjoint: **only edit files inside your own crate.** If you need something in `promoter-core`
(a new helper, a field missing on a typed model, a bug), do NOT edit core: write it locally in your crate
(e.g. read the raw JSON with `serde_json::Value` or `kube::api::DynamicObject`), and list the request in
your final report; the lead integrates in stage 2. M2/M3/M4 depend only on `promoter-core` (never on each
other or on `promoter-gitscm`); they reach git/SCM only through the traits in `core/src/services.rs`.

Module files (stubs exist and build; replace their bodies, add more files freely inside your crate):

- M1 `crates/gitscm/src/`: `lib.rs` (`install(ctx)` — keep the signature), `git.rs` (`GitServiceImpl`),
  `scm/mod.rs` (`ScmServiceImpl`, dispatch), add `scm/github.rs`, `gitlab.rs`, `bitbucket_cloud.rs`,
  `bitbucket_datacenter.rs`, `gitea.rs` (gitea + forgejo), `azuredevops.rs`, `fake.rs`, git helpers, ...
- M2 `crates/promotion/src/`: `lib.rs` (`register(ctx)`), `promotionstrategy.rs`, `changetransferpolicy.rs`,
  `ctphistory.rs`, `restoreactivecommit.rs`.
- M3 `crates/pullrequest/src/`: `lib.rs` (`register(ctx)`), `pullrequest.rs`, `commitstatus.rs`,
  `webhook.rs` (`pub async fn serve(ctx: Arc<Context>, listener: tokio::net::TcpListener)` — keep it).
- M4 `crates/gates/src/`: `lib.rs` (`register(ctx)`), `argocd.rs`, `gitgate.rs`, `webrequest.rs`,
  `scheduled.rs`, `timed.rs`, `dependents.rs`; add e.g. `common.rs` (GATE-* helpers), `remote.rs` (C-70..C-72).

The process (`crates/promoter/src/main.rs`) calls, in order: `promoter_gitscm::install`, base controllers,
`promoter_promotion::register`, `promoter_pullrequest::register`, `promoter_gates::register`, then starts all
caches, waits for them to sync, starts all work queues, binds the webhook listener and spawns
`promoter_pullrequest::webhook::serve`. **`register` must only register controllers and watch handlers; do not
spawn tasks that read the caches before they are synced** (spawn background tasks from inside your first
evaluation, or wait with `ctx.cache.wait_synced().await` inside the spawned task).

## 2. Building

```
cd WORKDIR/impl && PATH=/root/.cargo/bin:$PATH cargo build -j 2            # debug build, all crates
PATH=/root/.cargo/bin:$PATH cargo build -j 2 -p promoter-gates             # just your crate (+ core)
PATH=/root/.cargo/bin:$PATH cargo test  -j 2 -p promoter-gates             # unit tests
./build.sh                                                                  # release build -> bin/promoter
```

Always `-j 2`. Only one cargo build at a time on the machine: cargo's own target-dir lock serialises the four
agents (a "Blocking waiting for file lock" message is normal; wait, do not kill other builds). Keep the
workspace building: never leave your crate in a state that breaks `cargo build` for more than a few minutes.
Allowed third-party crates are already in `Cargo.toml` `[workspace.dependencies]`; if you need another one, add
it to **your crate's** Cargo.toml with an explicit version (`foo = "1"`), not to the workspace.

## 3. Core API you use (crate `promoter_core`)

### Context (`ctx.rs`) — `Arc<Context>` is passed to every reconcile
- `ctx.client: kube::Client`, `ctx.controller_namespace`, `ctx.instance_id: Option<String>` (start-up C-20),
  `ctx.startup` (C-13 start-up settings: `namespace_scope`, `cluster_scm_provider_enabled`,
  `watch_local_applications`, `spec`), `ctx.cache`, `ctx.events`, `ctx.ca_pem`, `ctx.shutdown` (CancellationToken).
- `ctx.check_instance_id()?` — rule C-25; call it first in every evaluation (after the "object gone" check).
- `ctx.config()?` — current CC (live settings, C-11; error text of C-17 when missing).
  `ctx.requeue_duration(Section::X)?` — live `requeueDuration` (C-17 error prefix included).
- `ctx.is_visible(&meta)` — C-14/C-21/C-22 visibility; `ctx.instance_labels()` — the C-24 label map to put on
  every object you create/update (`k8s::apply_body` adds it for you).
- `ctx.add_controller(ControllerId::X, Arc::new(MyReconciler))` — registers a work queue (rate limiter and
  concurrency from the CC section of C-15; kinds without a section: exponential 1s..60s).
- `ctx.enqueue(ControllerId::X, ObjectKey::new(ns, name))`, `ctx.enqueue_after(id, key, delay)` — trigger an
  evaluation (deduplicated; earliest wins; never overlaps with a running evaluation of the same key; a trigger
  during a run re-runs it afterwards). Cross-controller triggers use the same calls.
- `ctx.git()` / `ctx.scm()` — services installed by M1 (traits in `services.rs`).
- `ctx.http_client_builder()` — reqwest builder trusting exactly `SSL_CERT_FILE` (C-8). Use it for ALL
  outgoing HTTPS you make yourself (SCM APIs, web requests). Proxy env vars are honoured by reqwest.

### Reconciler contract (`queue.rs`)
```rust
#[async_trait] impl Reconciler for R { async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome }
// Outcome = Result<Option<Duration>, Error>
```
- `Ok(None)`: done; `Ok(Some(d))`: evaluate again after `d` (periodic requeue); `Err(e)`: failed — retried after
  `L(n)` of C-15 (n = consecutive failures; reset by any `Ok`). Panics are caught and count as failures.
- Typical shape (status is written by `status::finish`, which also emits the C-42 Event):
```rust
let Some(obj) = k8s::get_visible::<GitCommitStatus>(&ctx, &key.namespace, &key.name).await? else { return Ok(None) };
let mut st = obj.status.clone();                    // compute the full new status into `st`
let res: Result<(), Error> = evaluate(&ctx, &obj, &mut st).await;   // C-31: Err(description)
status::finish(&ctx, &obj, &st, &res, Readiness::Default).await?;   // C-30..C-38, C-42; returns res
Ok(Some(ctx.requeue_duration(Section::GitCommitStatus)?))
```
- Always read the primary object fresh (`get_visible`, an API GET filtered by visibility) at the start of an
  evaluation; use caches (`ctx.cache.<store>`) for other objects/listing.

### Caches and triggers (`cache.rs`)
`ctx.cache` has a watch-backed `Store<K>` per promoter kind plus `secrets`:
`controller_configurations, scm_providers, cluster_scm_providers, git_repositories, commit_statuses,
pull_requests, promotion_strategies, change_transfer_policies, change_transfer_policy_histories,
restore_active_commits, timed_commit_statuses, argocd_commit_statuses, git_commit_statuses,
dependents_successful_commit_statuses, scheduled_commit_statuses, web_request_commit_statuses, secrets`.
- `get(ns, name)`, `list()`, `list_ns(ns)` return `Arc<K>`; objects invisible to this instance (C-14/C-21/C-22)
  are never in a store (they look deleted).
- `store.on_change(|ctx, old: Option<&Arc<K>>, new: Option<&Arc<K>>| { ... })` — register in `register()`.
  Called for every add (old=None; includes the initial list at start-up => "evaluate at start-up"), update
  (both), delete or becoming invisible (new=None). Keep handlers cheap: compare fields and `ctx.enqueue`.
- Not in core: Argo CD Applications, Namespaces, remote clusters — M4 creates its own watches
  (`kube::runtime::watcher`) inside its crate (start them from a spawned task that first awaits
  `ctx.cache.wait_synced()`).

### k8s helpers (`k8s.rs`)
`get_visible`, `get_required`, `api_for::<K>(ctx, ns)` (`Api<K>`), `apply(ctx, ns, name, &body, manager)`
(server-side apply, force; manager `promoter.argoproj.io/<kind>-controller`, C-56), `apply_body::<K>(ctx, ns,
name, labels)` (SSA skeleton with the instance label), `merge_patch`, `delete_ignore_missing`,
`add_finalizer`/`remove_finalizer` (conflict-retrying), `patch_finalizers` (optimistic lock, no retry),
`controller_owner_ref(&owner)`, `is_controlled_by`, `has_finalizer`, `is_terminating`, `api_error_text(&e)` (the
API server's message, e.g. `secrets "x" not found`), `is_not_found`, `is_conflict`, `name_of`, `namespace_of`.
`Error` (`errors.rs`): `Error::new(msg)`, `.prefix("failed to x")` => `failed to x: <msg>`, `Wrap` trait
(`res.wrap("failed to x")?`), `From<kube::Error>`; `conflict` flag set for HTTP 409 (C-42 may skip Events).

### Status, Ready, Events (`status.rs`, `events.rs`)
- `status::finish(ctx, &obj, &new_status, &result, readiness)` implements C-30..C-38 and C-42 exactly; never
  write `status.conditions`/`observedGeneration`/`instanceID` yourself. `Readiness::Default` (C-32),
  `Readiness::Children{kind, not_ready_reason, children: Vec<Child>}` (C-33; `Child::of(&obj)`),
  `Readiness::Explicit{status, reason, message}` for custom success values.
- Other Events: `ctx.events.emit(&obj, EventType::Normal|Warning, reason, message).await` (best effort).
- Typed status structs serialize to the CRD field names; fields that must be absent must be `Option`/skipped.
  If a typed model in `core/src/types` is wrong or incomplete for your spec, tell the lead (and work around
  locally).

### Common helpers
- `names.rs`: label/finalizer constants (C-52, C-54), `safe_name` (C-50), `safe_label` (C-51), `go_quote`
  (C-62), `ctp_name`, `ctph_name`, `clean_path`, `fnv1a32`.
- `duration.rs`: `parse_go_duration` / `format_go_duration` (C-60/C-61; nanoseconds), `parse_std`, `format_std`.
- `time.rs`: `now()`, `format_k8s` (RFC3339 seconds `Z`), `parse`.
- `trailers.rs`: `parse_trailers(text)` / `add_trailer` via `git interpret-trailers` (GIT-35).
- `jsonci.rs`: C-63 case-insensitive JSON keys (`parse`, `CiGet::ci`, `from_str` with known field names). Use it for every JSON object whose fields the program reads; never for data handed on as written. `trailers::get_ci`/`has_ci` do the same for trailer maps.
- `scmresolve.rs`: `resolve(ctx, ns, repo_name)` / `resolve_repository` → `ScmContext` (GitRepository, provider
  spec/kind/type, Secret data) or `ResolveError{message (exact C-82 text), missing: Option<(kind, name)>}`.
- `config.rs`: `Section`, `StartupSettings`, `missing_config_error`.

### Template language (`template/`, commit-status.md Part 3)
`template::render(name, text, &data: &Value, &options) -> Result<String, Error>` (errors
`failed to parse template: ...` / `failed to execute template: ...`, TPL-6), or `Template::parse` + `execute`.
Options = TPL-4 (`missingkey=...`; anything else is an error). Implemented: all TPL-1 actions/operands/built-ins,
TPL-2..TPL-5, the sprig generic set of TPL-9 (+ many more), `urlQueryEscape`.

### Value model (`value/`) — data for templates and expressions
- `Value` (Nil, Missing, Bool, Int, Float, Str, Time, Duration, List, Map, Object, NilObject) with
  `print()` (TPL-5), `truthy()`, `to_json()`, `go_type()` (Go type names for messages like CTP-L2).
- Kubernetes objects: `value::object_from_resource(Some(&obj))` / `object_from_json(kind, Some(&json))` build
  `Object`s with Go field names (TPL-7 exceptions, hoisted metadata `.Name .Namespace .Labels .Annotations .UID
  .Generation`, nil-able objects); `None` gives a nil object (e.g. `PromotionStrategy` absent, CTP-T2).
- JSON documents (HTTP bodies, stored outputs): `value::from_json(&json)` (untyped maps, numbers float64).
- Ad-hoc structs: `ObjType::new("Commit", vec![Field::new("SHA", Type::Str), ...])` + `Value::object(&ty, map)`;
  `Value::map`, `Value::string_map` (missing key → `""`), `Value::string_list_map`, `Value::list`.
- Types: `value::kind_type("ChangeTransferPolicy")` → `Arc<ObjType>`; `ty.field("Spec").unwrap().ty` etc.

### Expression language (`expr/`, commit-status.md Part 4)
`expr::compile(src, typed: Option<&TypeEnv>, expect: Option<&Type>) -> Result<Arc<Program>, Error>` (compile
error; cause only — add your spec's prefix), `program.run(&Env) -> Result<Value, Error>` (run-time error).
`expr::compile_cached` caches untyped programs (EXPR-22). `Env::new().with("Branch", v)`; native functions
(e.g. WRCS `urlValuesEncode`) via `.func(name, Arc::new(|args| ...))`. Typed envs (EXPR-21):
`TypeEnv::new().with("Commit", Type::Object(commit_ty))`, expected result `Some(&Type::Bool)`.

### Git / SCM interfaces (`services.rs`) — implemented by M1, used by M2/M3/M4
- `ctx.scm().client(&ctx, &scm_context).await? -> Arc<dyn ScmClient>`: `find_open_pull_request`,
  `get_pull_request`, `create_pull_request`, `update_pull_request`, `merge_pull_request`, `close_pull_request`,
  `add_labels`, `remove_labels`, `pull_request_url`, `set_commit_status` (scm.md operations of the same name).
  `ctx.scm().api_auth_headers(...)`, `allowed_api_host(...)` for WRCS `scm` authentication.
- `ctx.git().open(&ctx, &scm_context).await -> Arc<dyn GitRepo>` (GitOpenError::Auth / ::Clone, mapped to
  CTP-12 texts by M2) and `branch_tips`. `GitRepo` covers every git.md operation M2/M4 need (branch tips,
  metadata, notes, trailers, ancestry, conflicts, merges, promotion notes, restore/unblock). The doc comments in
  `services.rs` name the git.md rule each method implements. M1 may add methods ONLY by asking the lead; M2/M4
  must not assume behaviour beyond the doc comments — if the interface is insufficient, say so in your report.
- Until M1 lands, the stubs return `not implemented` errors. M2/M3/M4 can unit-test with their own fake
  implementations of these traits (a test can `ctx.set_*_service` only before first use; prefer testing your
  logic as pure functions).

## 4. Controller conventions

- Registration: in `register(ctx)`: `ctx.add_controller(id, reconciler)` + `on_change` handlers for every
  trigger your spec lists ("When to evaluate" sections). Start-up evaluation comes for free (initial list).
- Retry: return `Err` (C-35); back-off is automatic (C-15). Periodic re-evaluation: return `Ok(Some(d))` with
  the live requeue duration (controller-configuration.md table). Zero duration = `Ok(None)`.
- Status: compute the full status, then `status::finish`. Use `Readiness::Children` for child readiness rules.
- Instance ID: `ctx.check_instance_id()?` at the start; every object you create gets `ctx.instance_labels()`
  (apply_body does it); objects you read are already visibility-filtered (caches, `get_visible`). Secrets read
  directly must be checked with `ctx.is_visible` (C-27) — `get_visible::<Secret>` does it.
- Field managers (C-56): `promoter.argoproj.io/<kind lower>-controller`.
- Never block a reconcile on long sleeps; use `Ok(Some(delay))` or `ctx.enqueue_after`.
- Errors: use the exact texts of your spec; `api_error_text` for `<api error>` placeholders.
- Logging: `tracing::{info,warn,debug}`; `PROMOTER_LOG=debug` env var enables debug logs. Log text is free.

## 5. Running against the devcluster (shared by all agents)

One devcluster serves everyone (3 API servers + SCM server, ports 9200-9207, admin API `http://127.0.0.1:9200`,
see `WORKDIR/tools/SCM_SERVER.md`; token `devtoken`). Rules:

1. `impl/dev/ensure-devcluster.sh` — starts it if not running (lock + `scratch/devcluster.pid`). **Never stop
   it, never restart it, never call `POST /api/reset`, never delete other agents' repos/objects.**
2. `eval "$(impl/dev/setup-ns.sh m4)"` — your own namespace (use `m1`, `m2`, `m3`, `m4`): creates the
   namespace, a ControllerConfiguration copy there with `spec.instanceID: m4`, a kubeconfig
   `scratch/m4.kubeconfig` whose context namespace is `m4` (= your controller namespace), and copies of the
   remote-cluster kubeconfig Secrets `dev`/`staging` (C-70) into it with your instance label. It prints the
   exports for KUBECONFIG/SSL_CERT_FILE/GIT_SSL_CAINFO.
3. **Every object you create** (Secrets, ScmProviders, ClusterScmProviders, GitRepositories, PS, gates, ...)
   MUST carry `metadata.labels["promoter.argoproj.io/instance-id"] = <your ns>`, otherwise another agent's
   process (or nobody) handles it. Put namespaced objects in your namespace. Cluster-scoped objects
   (ClusterScmProvider) must have names prefixed with your ns (`m4-csp`); their Secrets live in your controller
   namespace.
4. SCM repositories: use your ns as owner/organisation/workspace/project-key prefix (`m4-org/demo`), unique
   repo names; create them with the admin API (`POST /api/repos`). Point ScmProviders at
   `localhost:<port>` (`curl -s 127.0.0.1:9200/api/info`).
5. `cargo build -j 2` then `PID=$(impl/dev/run-local.sh m4)` runs your debug binary as instance `m4` (logs:
   `scratch/m4.log`; webhook receiver on a free port). Only M3 uses the fixed webhook address:
   `impl/dev/run-local.sh m3 127.0.0.1:3533`. Stop with `kill $PID` (by PID only — never pkill/killall).
   Stop every process you start before you finish.
6. `kubectl` is `WORKDIR/tools/k8s/kubectl`. Remote clusters for M4: `scratch/dev/dev.kubeconfig`,
   `scratch/dev/staging.kubeconfig`.
7. Do not run more than one controller process of your own at a time, and do not run builds in parallel.

Unit tests: put them next to your code (`#[cfg(test)]`); `cargo test -j 2 -p <your crate>`.

## 6. Deliverables of each module agent

- Your crate implements every MUST of your specs with exact strings; SHOULDs where reasonable.
- A section for `NOTES.md`: in your final report list every ambiguity/spec problem you resolved, with file +
  rule ID and your choice (the lead merges them; do not edit `impl/NOTES.md` yourself).
- A list of anything you need from core (helpers, model fields, interface changes) and anything you did in a
  non-final way.
