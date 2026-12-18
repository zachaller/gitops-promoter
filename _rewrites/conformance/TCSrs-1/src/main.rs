mod types;
mod util;

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use chrono::{DateTime, SecondsFormat, Utc};
use futures::{StreamExt, future};
use k8s_openapi::api::core::v1::Event;
use kube::api::{DeleteParams, ListParams, Patch, PatchParams, PostParams};
use kube::config::{KubeConfigOptions, Kubeconfig};
use kube::runtime::controller::Action;
use kube::runtime::reflector::{self, ObjectRef};
use kube::runtime::{Controller, WatchStreamExt, predicates, watcher};
use kube::{Api, Client, Config, ResourceExt};
use serde_json::{Value, json};
use tracing::{error, info, warn};

use types::*;
use util::*;

const CC_NAME: &str = "promoter-controller-configuration";
const INSTANCE_LABEL: &str = "promoter.argoproj.io/instance-id";
const TCS_LABEL: &str = "promoter.argoproj.io/timed-commit-status";
const ENV_LABEL: &str = "promoter.argoproj.io/environment";
const KEY_LABEL: &str = "promoter.argoproj.io/commit-status";
const FIELD_MANAGER: &str = "promoter.argoproj.io/timedcommitstatus-controller";
const API_VERSION: &str = "promoter.argoproj.io/v1alpha1";
const NOT_READY_REASON: &str = "CommitStatusesNotReady";

#[derive(thiserror::Error, Debug)]
#[error("{0}")]
pub struct Error(String);

fn err<S: Into<String>>(s: S) -> Error {
    Error(s.into())
}

struct Ctx {
    client: Client,
    controller_ns: String,
    instance_id: Option<String>,
    failures: Mutex<HashMap<(String, String), u32>>,
}

impl Ctx {
    fn in_partition(&self, labels: &BTreeMap<String, String>) -> bool {
        match &self.instance_id {
            None => !labels.contains_key(INSTANCE_LABEL),
            Some(id) => labels.get(INSTANCE_LABEL) == Some(id),
        }
    }

    fn label_selector(&self) -> String {
        match &self.instance_id {
            None => format!("!{}", INSTANCE_LABEL),
            Some(id) => format!("{}={}", INSTANCE_LABEL, id),
        }
    }
}

fn now_rfc3339() -> String {
    Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true)
}

/// Emits a core/v1 Event about the TimedCommitStatus. Best effort.
async fn emit_event(ctx: &Ctx, tcs: &TimedCommitStatus, type_: &str, reason: &str, message: &str) {
    let ns = tcs.namespace().unwrap_or_default();
    let name = tcs.name_any();
    let mut prefix: String = name.chars().take(200).collect();
    prefix.push('.');
    let now = now_rfc3339();
    let ev = json!({
        "apiVersion": "v1",
        "kind": "Event",
        "metadata": { "generateName": prefix, "namespace": ns },
        "involvedObject": {
            "apiVersion": API_VERSION,
            "kind": "TimedCommitStatus",
            "name": name,
            "namespace": ns,
            "uid": tcs.uid().unwrap_or_default(),
            "resourceVersion": tcs.resource_version().unwrap_or_default(),
        },
        "reason": reason,
        "message": message,
        "type": type_,
        "firstTimestamp": now,
        "lastTimestamp": now,
        "count": 1,
        "source": { "component": "timedcommitstatus-controller" },
        "reportingComponent": "timedcommitstatus-controller",
        "reportingInstance": "timedcommitstatus-controller",
    });
    let ev: Event = match serde_json::from_value(ev) {
        Ok(e) => e,
        Err(e) => {
            warn!("building event failed: {e}");
            return;
        }
    };
    let api: Api<Event> = Api::namespaced(ctx.client.clone(), &ns);
    if let Err(e) = api.create(&PostParams::default(), &ev).await {
        warn!("creating event {reason} for {ns}/{name} failed: {e}");
    }
}

struct ReadyCond {
    status: String,
    reason: String,
    message: String,
}

struct Outcome {
    environments: Vec<Value>,
    children: Vec<CommitStatus>,
    requeue: Duration,
}

fn str_at<'a>(v: &'a Value, path: &[&str]) -> Option<&'a str> {
    let mut cur = v;
    for p in path {
        cur = cur.get(*p)?;
    }
    cur.as_str()
}

fn status_array(status: &Option<Value>, field: &str) -> Vec<Value> {
    status
        .as_ref()
        .and_then(|s| s.get(field))
        .and_then(|v| v.as_array())
        .cloned()
        .unwrap_or_default()
}

async fn evaluate(tcs: &TimedCommitStatus, ctx: &Ctx) -> Result<Outcome, Error> {
    let ns = tcs.namespace().unwrap_or_default();
    let tcs_name = tcs.name_any();
    let client = ctx.client.clone();

    // TCS-2 / C-25: instance ID drift.
    let cc_api: Api<ControllerConfiguration> = Api::namespaced(client.clone(), &ctx.controller_ns);
    let cc = cc_api.get(CC_NAME).await.map_err(|e| {
        err(format!(
            "failed to get ControllerConfiguration \"{}/{}\": {}",
            ctx.controller_ns, CC_NAME, e
        ))
    })?;
    let current_id = cc.spec.instance_id();
    if current_id != ctx.instance_id {
        return Err(err(format!(
            "instance ID drift: ControllerConfiguration \"{}\" spec.instanceID is {} but this controller started with {}; restart the controller",
            CC_NAME,
            current_id.map(|s| format!("\"{s}\"")).unwrap_or_else(|| "unset".into()),
            ctx.instance_id.as_ref().map(|s| format!("\"{s}\"")).unwrap_or_else(|| "unset".into()),
        )));
    }

    // TCS-3: the PromotionStrategy.
    let ps_name = tcs.spec.promotion_strategy_ref.name.clone();
    let ps_api: Api<PromotionStrategy> = Api::namespaced(client.clone(), &ns);
    let ps = match ps_api.get_opt(&ps_name).await {
        Ok(Some(ps)) if ctx.in_partition(ps.labels()) => ps,
        Ok(_) => {
            return Err(err(format!(
                "PromotionStrategy \"{}\" not found in namespace \"{}\"",
                ps_name, ns
            )));
        }
        Err(e) => {
            return Err(err(format!("failed to get PromotionStrategy \"{}\": {}", ps_name, e)));
        }
    };
    let ps_envs = status_array(&ps.status, "environments");
    let git_repo = ps
        .spec
        .rest
        .get("gitRepositoryRef")
        .and_then(|g| g.get("name"))
        .and_then(|n| n.as_str())
        .unwrap_or("")
        .to_string();

    let key = tcs.spec.key.clone().filter(|k| !k.is_empty()).unwrap_or_else(|| "timer".to_string());
    let prev_envs = status_array(&tcs.status, "environments");
    let uid = tcs.uid().unwrap_or_default();
    let tcs_label = safe_label(&tcs_name);
    let cs_api: Api<CommitStatus> = Api::namespaced(client.clone(), &ns);

    let mut environments = Vec::new();
    let mut children: Vec<CommitStatus> = Vec::new();
    let mut written: HashSet<String> = HashSet::new();
    let mut seen_branches: HashSet<String> = HashSet::new();
    let mut min_pending: Option<i64> = None;

    for env in &tcs.spec.environments {
        let branch = env.branch.clone();
        if !seen_branches.insert(branch.clone()) {
            // Duplicate branch: status.environments is a map keyed by branch; keep the first entry.
            continue;
        }
        // TCS-4.1
        let Some(ps_env) = ps_envs.iter().find(|e| str_at(e, &["branch"]) == Some(branch.as_str())) else {
            continue;
        };
        let sha = str_at(ps_env, &["active", "hydrated", "sha"]).unwrap_or("");
        if sha.is_empty() {
            continue;
        }
        let Some(commit_time_raw) = str_at(ps_env, &["active", "hydrated", "commitTime"]) else {
            continue;
        };
        let commit_time: DateTime<Utc> = DateTime::parse_from_rfc3339(commit_time_raw)
            .map_err(|e| {
                err(format!(
                    "PromotionStrategy \"{}\" environment {}: invalid commitTime \"{}\": {}",
                    ps_name, branch, commit_time_raw, e
                ))
            })?
            .with_timezone(&Utc);
        let required = parse_duration(&env.duration).map_err(|e| {
            err(format!(
                "invalid duration \"{}\" for environment {}: {}",
                env.duration, branch, e
            ))
        })?;
        // TCS-4.2/3
        let now = Utc::now();
        let elapsed: i64 = (now - commit_time).num_nanoseconds().unwrap_or_else(|| {
            if now >= commit_time { i64::MAX } else { i64::MIN }
        });
        let phase = if elapsed >= required { "success" } else { "pending" };
        let remaining = required.saturating_sub(elapsed).max(0);
        if phase == "pending" && remaining > 0 {
            min_pending = Some(min_pending.map_or(remaining, |m| m.min(remaining)));
        }
        let required_str = format_duration(required);
        // TCS-4.4
        environments.push(json!({
            "branch": branch,
            "sha": sha,
            "commitTime": commit_time.to_rfc3339_opts(SecondsFormat::Secs, true),
            "requiredDuration": required_str,
            "phase": phase,
            "atMostDurationRemaining": format_duration(remaining),
        }));

        // TCS-4.5 / TCS-20
        let cs_name = safe_name(&format!("{}-{}-timed", tcs_name, branch));
        let mut labels = serde_json::Map::new();
        labels.insert(TCS_LABEL.into(), json!(tcs_label));
        labels.insert(ENV_LABEL.into(), json!(safe_label(&branch)));
        labels.insert(KEY_LABEL.into(), json!(key));
        if let Some(id) = &ctx.instance_id {
            labels.insert(INSTANCE_LABEL.into(), json!(id));
        }
        let description = if phase == "success" {
            format!("Time-based gate requirement met for {} environment", branch)
        } else {
            format!(
                "Waiting for {} duration gate to complete on {} environment",
                required_str, branch
            )
        };
        let mut spec = json!({
            "gitRepositoryRef": { "name": git_repo },
            "name": format!("{}/{}", key, branch),
            "sha": sha,
            "phase": phase,
            "description": description,
        });
        if let Some(pt) = &tcs.spec.publish_to {
            spec["publishTo"] = json!(pt);
        }
        let body = json!({
            "apiVersion": API_VERSION,
            "kind": "CommitStatus",
            "metadata": {
                "name": cs_name,
                "namespace": ns,
                "labels": labels,
                "ownerReferences": [{
                    "apiVersion": API_VERSION,
                    "kind": "TimedCommitStatus",
                    "name": tcs_name,
                    "uid": uid,
                    "controller": true,
                    "blockOwnerDeletion": true,
                }],
            },
            "spec": spec,
        });
        let mut applied = cs_api
            .patch(&cs_name, &PatchParams::apply(FIELD_MANAGER).force(), &Patch::Apply(&body))
            .await
            .map_err(|e| err(format!("failed to apply CommitStatus \"{}\": {}", cs_name, e)))?;
        // TCS-22: server-side apply drops an explicit empty list when the field previously held
        // items (the CRD default then comes back). Force the exact value with a merge patch.
        if let Some(pt) = &tcs.spec.publish_to {
            let want = json!(pt);
            if applied.spec.rest.get("publishTo") != Some(&want) {
                let mut pp = PatchParams::default();
                pp.field_manager = Some(FIELD_MANAGER.to_string());
                applied = cs_api
                    .patch(&cs_name, &pp, &Patch::Merge(&json!({ "spec": { "publishTo": want } })))
                    .await
                    .map_err(|e| err(format!("failed to update CommitStatus \"{}\": {}", cs_name, e)))?;
            }
        }
        written.insert(cs_name.clone());
        children.push(applied);

        // TCS-4.6 / TCS-30
        let old_phase = prev_envs
            .iter()
            .find(|e| str_at(e, &["branch"]) == Some(branch.as_str()))
            .map(|e| str_at(e, &["phase"]).unwrap_or("<none>").to_string())
            .unwrap_or_else(|| "<none>".to_string());
        if old_phase != phase {
            emit_event(
                ctx,
                tcs,
                "Normal",
                "CommitStatusPhaseChanged",
                &format!(
                    "Commit status \"{}\" for environment branch {} changed from {} to {}",
                    key, branch, old_phase, phase
                ),
            )
            .await;
        }
    }

    // TCS-5 / TCS-25: orphans.
    let selector = format!("{}={},{}", TCS_LABEL, tcs_label, ctx.label_selector());
    let list = cs_api
        .list(&ListParams::default().labels(&selector))
        .await
        .map_err(|e| err(format!("failed to list CommitStatuses for orphan cleanup: {}", e)))?;
    for cs in list.items {
        let cs_name = cs.name_any();
        if written.contains(&cs_name) {
            continue;
        }
        if cs.labels().get(TCS_LABEL) != Some(&tcs_label) {
            continue;
        }
        let owned = cs
            .owner_references()
            .iter()
            .any(|o| o.controller == Some(true) && o.uid == uid);
        if !owned {
            continue;
        }
        match cs_api.delete(&cs_name, &DeleteParams::default()).await {
            Ok(_) => {}
            Err(kube::Error::Api(ae)) if ae.code == 404 => continue,
            Err(e) => {
                return Err(err(format!(
                    "failed to delete orphaned CommitStatus \"{}\": {}",
                    cs_name, e
                )));
            }
        }
        emit_event(
            ctx,
            tcs,
            "Normal",
            "OrphanedCommitStatusDeleted",
            &format!("Deleted orphaned CommitStatus {}", cs_name),
        )
        .await;
    }

    // TCS-42
    let configured = cc
        .spec
        .tcs_requeue_duration()
        .and_then(|s| parse_duration(&s).ok())
        .filter(|d| *d > 0)
        .map(|d| Duration::from_nanos(d as u64))
        .unwrap_or(Duration::from_secs(3600));
    let requeue = match min_pending {
        Some(rem) => {
            let r = Duration::from_nanos(rem as u64) + Duration::from_millis(100);
            r.min(Duration::from_secs(60)).min(configured)
        }
        None => configured,
    };

    Ok(Outcome {
        environments,
        children,
        requeue,
    })
}

/// Rule C-33 with the CommitStatuses as children.
fn child_readiness(children: &[CommitStatus]) -> ReadyCond {
    let mut sorted: Vec<&CommitStatus> = children.iter().collect();
    sorted.sort_by(|a, b| a.name_any().as_bytes().cmp(b.name_any().as_bytes()));
    for cs in sorted {
        let name = cs.name_any();
        let conds = status_array(&cs.status, "conditions");
        let ready = conds.iter().find(|c| str_at(c, &["type"]) == Some("Ready"));
        let Some(ready) = ready else {
            return ReadyCond {
                status: "Unknown".into(),
                reason: NOT_READY_REASON.into(),
                message: format!("CommitStatus \"{}\" Ready condition is missing", name),
            };
        };
        let og = ready.get("observedGeneration").and_then(|v| v.as_i64()).unwrap_or(0);
        if og != cs.metadata.generation.unwrap_or(0) {
            return ReadyCond {
                status: "Unknown".into(),
                reason: NOT_READY_REASON.into(),
                message: format!("CommitStatus \"{}\" Ready condition is not up to date", name),
            };
        }
        let st = str_at(ready, &["status"]).unwrap_or("Unknown");
        if st != "True" {
            let st = if st == "False" { "False" } else { "Unknown" };
            return ReadyCond {
                status: st.into(),
                reason: NOT_READY_REASON.into(),
                message: format!(
                    "CommitStatus \"{}\" is not Ready because \"{}\": {}",
                    name,
                    str_at(ready, &["reason"]).unwrap_or(""),
                    str_at(ready, &["message"]).unwrap_or("")
                ),
            };
        }
    }
    ReadyCond {
        status: "True".into(),
        reason: "ReconciliationSuccess".into(),
        message: "Reconciliation successful".into(),
    }
}

/// Rules C-30, C-34, C-36, C-42.
async fn write_status(
    ctx: &Ctx,
    tcs: &TimedCommitStatus,
    environments: Option<Vec<Value>>,
    cond: ReadyCond,
) -> Result<(), Error> {
    let ns = tcs.namespace().unwrap_or_default();
    let name = tcs.name_any();
    let generation = tcs.metadata.generation.unwrap_or(0);
    let prev_conds = status_array(&tcs.status, "conditions");
    let prev_ready = prev_conds.iter().find(|c| str_at(c, &["type"]) == Some("Ready")).cloned();

    let ltt = match &prev_ready {
        Some(p) if str_at(p, &["status"]) == Some(cond.status.as_str()) => str_at(p, &["lastTransitionTime"])
            .map(|s| s.to_string())
            .unwrap_or_else(now_rfc3339),
        _ => now_rfc3339(),
    };
    let new_ready = json!({
        "type": "Ready",
        "status": cond.status,
        "reason": cond.reason,
        "message": cond.message,
        "observedGeneration": generation,
        "lastTransitionTime": ltt,
    });
    let mut conds: Vec<Value> = Vec::new();
    let mut placed = false;
    for c in prev_conds {
        if str_at(&c, &["type"]) == Some("Ready") {
            if !placed {
                conds.push(new_ready.clone());
                placed = true;
            }
        } else {
            conds.push(c);
        }
    }
    if !placed {
        conds.push(new_ready);
    }

    let mut status = json!({
        "conditions": conds,
        "observedGeneration": generation,
        "instanceID": ctx.instance_id.clone().map(Value::String).unwrap_or(Value::Null),
    });
    if let Some(envs) = environments {
        status["environments"] = Value::Array(envs);
    }
    let api: Api<TimedCommitStatus> = Api::namespaced(ctx.client.clone(), &ns);
    api.patch_status(
        &name,
        &PatchParams::default(),
        &Patch::Merge(&json!({ "status": status })),
    )
    .await
    .map_err(|e| err(format!("failed to update status of TimedCommitStatus \"{}\": {}", name, e)))?;

    let changed = match &prev_ready {
        None => true,
        Some(p) => {
            str_at(p, &["status"]) != Some(cond.status.as_str())
                || str_at(p, &["reason"]) != Some(cond.reason.as_str())
        }
    };
    if changed {
        let t = if cond.status == "False" { "Warning" } else { "Normal" };
        emit_event(ctx, tcs, t, &cond.reason, &cond.message).await;
    }
    Ok(())
}

async fn reconcile(obj: Arc<TimedCommitStatus>, ctx: Arc<Ctx>) -> Result<Action, Error> {
    let ns = obj.namespace().unwrap_or_default();
    let name = obj.name_any();
    let key = (ns.clone(), name.clone());
    let api: Api<TimedCommitStatus> = Api::namespaced(ctx.client.clone(), &ns);
    // TCS-1
    let tcs = match api.get_opt(&name).await {
        Ok(Some(t)) => t,
        Ok(None) => {
            ctx.failures.lock().unwrap().remove(&key);
            return Ok(Action::await_change());
        }
        Err(e) => return Err(err(format!("failed to get TimedCommitStatus \"{}\": {}", name, e))),
    };
    if !ctx.in_partition(tcs.labels()) || tcs.metadata.deletion_timestamp.is_some() {
        ctx.failures.lock().unwrap().remove(&key);
        return Ok(Action::await_change());
    }
    match evaluate(&tcs, &ctx).await {
        Ok(out) => {
            let cond = child_readiness(&out.children);
            write_status(&ctx, &tcs, Some(out.environments), cond).await?;
            ctx.failures.lock().unwrap().remove(&key);
            info!("evaluated {ns}/{name}; next evaluation in {:?}", out.requeue);
            Ok(Action::requeue(out.requeue))
        }
        Err(e) => {
            warn!("evaluation of {ns}/{name} failed: {e}");
            let cond = ReadyCond {
                status: "False".into(),
                reason: "ReconciliationError".into(),
                message: format!("Reconciliation failed: {}", e),
            };
            if let Err(e2) = write_status(&ctx, &tcs, None, cond).await {
                warn!("{e2}");
            }
            Err(e)
        }
    }
}

fn error_policy(obj: Arc<TimedCommitStatus>, e: &Error, ctx: Arc<Ctx>) -> Action {
    let key = (obj.namespace().unwrap_or_default(), obj.name_any());
    let mut f = ctx.failures.lock().unwrap();
    let n = f.entry(key).or_insert(0);
    *n = n.saturating_add(1);
    let exp = (*n - 1).min(10);
    let delay = Duration::from_millis(500u64 << exp).min(Duration::from_secs(10));
    warn!("retrying {}/{} in {:?}: {}", obj.namespace().unwrap_or_default(), obj.name_any(), delay, e);
    Action::requeue(delay)
}

async fn read_instance_id(client: &Client, ns: &str) -> Option<String> {
    let api: Api<ControllerConfiguration> = Api::namespaced(client.clone(), ns);
    let mut delay = Duration::from_millis(200);
    loop {
        match api.get(CC_NAME).await {
            Ok(cc) => return cc.spec.instance_id(),
            Err(e) => {
                warn!("reading ControllerConfiguration {ns}/{CC_NAME} failed: {e}; retrying");
                tokio::time::sleep(delay).await;
                delay = (delay * 2).min(Duration::from_secs(5));
            }
        }
    }
}

async fn run(client: Client, controller_ns: String) {
    let instance_id = read_instance_id(&client, &controller_ns).await;
    info!("controller namespace {controller_ns}, instance ID {:?}", instance_id);
    let ctx = Arc::new(Ctx {
        client: client.clone(),
        controller_ns: controller_ns.clone(),
        instance_id,
        failures: Mutex::new(HashMap::new()),
    });
    let wc = watcher::Config::default().labels(&ctx.label_selector());

    let tcs_api: Api<TimedCommitStatus> = Api::all(client.clone());
    let (reader, writer) = reflector::store::<TimedCommitStatus>();
    // TCS-40: only spec (generation) changes and new objects trigger; our own status writes do not.
    let tcs_stream = reflector::reflector(writer, watcher(tcs_api, wc.clone()))
        .default_backoff()
        .applied_objects()
        .predicate_filter(predicates::generation, Default::default());

    let controller = Controller::for_stream(tcs_stream, reader);
    let store = controller.store();

    let cc_api: Api<ControllerConfiguration> = Api::namespaced(client.clone(), &controller_ns);
    let cc_trigger = watcher(
        cc_api,
        watcher::Config::default().fields(&format!("metadata.name={}", CC_NAME)),
    )
    .default_backoff()
    .touched_objects()
    .filter_map(|r| future::ready(r.ok().map(|_| ())));

    controller
        // TCS-41
        .watches(
            Api::<PromotionStrategy>::all(client.clone()),
            wc.clone(),
            move |ps: PromotionStrategy| {
                let ns = ps.namespace().unwrap_or_default();
                let name = ps.name_any();
                store
                    .state()
                    .into_iter()
                    .filter(|t| {
                        t.namespace().unwrap_or_default() == ns && t.spec.promotion_strategy_ref.name == name
                    })
                    .map(|t| ObjectRef::from_obj(&*t))
                    .collect::<Vec<_>>()
            },
        )
        // Faster Ready convergence when the CommitStatus controller updates its status (allowed by TCS-44).
        .owns(Api::<CommitStatus>::all(client.clone()), wc.clone())
        // C-11 / C-25: re-evaluate everything when the ControllerConfiguration changes.
        .reconcile_all_on(cc_trigger)
        .run(reconcile, error_policy, ctx)
        .for_each(|res| {
            if let Err(e) = res {
                match e {
                    kube::runtime::controller::Error::ReconcilerFailed(_, _) => {}
                    other => warn!("controller: {other}"),
                }
            }
            future::ready(())
        })
        .await;
}

async fn shutdown_signal() {
    use tokio::signal::unix::{SignalKind, signal};
    let mut term = signal(SignalKind::terminate()).expect("SIGTERM handler");
    let mut int = signal(SignalKind::interrupt()).expect("SIGINT handler");
    tokio::select! {
        _ = term.recv() => {},
        _ = int.recv() => {},
    }
}

#[tokio::main]
async fn main() {
    tracing_subscriber::fmt()
        .with_writer(std::io::stderr)
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")),
        )
        .init();

    // Install signal handlers first so an early SIGTERM is honoured.
    let shutdown = tokio::spawn(shutdown_signal());

    let kubeconfig = match Kubeconfig::read() {
        Ok(k) => k,
        Err(e) => {
            error!("cannot read kubeconfig: {e}");
            std::process::exit(1);
        }
    };
    // C-2: the controller namespace comes from the current context.
    let current = kubeconfig.current_context.clone().unwrap_or_default();
    let ns = kubeconfig
        .contexts
        .iter()
        .find(|c| c.name == current)
        .and_then(|c| c.context.as_ref())
        .and_then(|c| c.namespace.clone())
        .filter(|n| !n.is_empty());
    let Some(ns) = ns else {
        error!("the kubeconfig's current context sets no namespace");
        std::process::exit(1);
    };
    let mut config = match Config::from_custom_kubeconfig(kubeconfig, &KubeConfigOptions::default()).await {
        Ok(c) => c,
        Err(e) => {
            error!("invalid kubeconfig: {e}");
            std::process::exit(1);
        }
    };
    config.proxy_url = None;
    config.default_namespace = ns.clone();
    let client = match Client::try_from(config) {
        Ok(c) => c,
        Err(e) => {
            error!("cannot create client: {e}");
            std::process::exit(1);
        }
    };

    tokio::select! {
        _ = run(client, ns) => {
            error!("controller stopped unexpectedly");
            std::process::exit(1);
        }
        _ = shutdown => {
            info!("signal received, exiting");
            std::process::exit(0);
        }
    }
}
