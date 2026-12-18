//! TimedCommitStatus controller (see NOTES.md).

mod util;

use std::collections::{hash_map::DefaultHasher, BTreeMap, HashMap, HashSet};
use std::hash::{Hash, Hasher};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures::StreamExt;
use jiff::Timestamp;
use kube::api::{
    Api, ApiResource, DeleteParams, DynamicObject, GroupVersionKind, ListParams, Patch, PatchParams,
    PostParams,
};
use kube::config::{KubeConfigOptions, Kubeconfig};
use kube::runtime::controller::{Action, Controller};
use kube::runtime::reflector::{self, ObjectRef};
use kube::runtime::{watcher, WatchStreamExt};
use kube::{Client, Config, ResourceExt};
use serde_json::{json, Value};

use util::{format_duration, parse_duration, safe_label, safe_name};

const GROUP: &str = "promoter.argoproj.io";
const VERSION: &str = "v1alpha1";
const API_VERSION: &str = "promoter.argoproj.io/v1alpha1";
const LABEL_INSTANCE: &str = "promoter.argoproj.io/instance-id";
const LABEL_TCS: &str = "promoter.argoproj.io/timed-commit-status";
const LABEL_ENV: &str = "promoter.argoproj.io/environment";
const LABEL_CS: &str = "promoter.argoproj.io/commit-status";
const FIELD_MANAGER: &str = "promoter.argoproj.io/timedcommitstatus-controller";
const CC_NAME: &str = "promoter-controller-configuration";
const NOT_READY_REASON: &str = "CommitStatusesNotReady";
const SEC_NS: i128 = 1_000_000_000;

fn ar(kind: &str, plural: &str) -> ApiResource {
    ApiResource::from_gvk_with_plural(&GroupVersionKind::gvk(GROUP, VERSION, kind), plural)
}

struct Ctx {
    client: Client,
    ns: String,
    instance_id: Option<String>,
    tcs_ar: ApiResource,
    ps_ar: ApiResource,
    cs_ar: ApiResource,
    cc_ar: ApiResource,
    ev_ar: ApiResource,
    failures: Mutex<HashMap<String, u32>>,
}

impl Ctx {
    fn partition_selector(&self) -> String {
        match &self.instance_id {
            Some(id) => format!("{LABEL_INSTANCE}={id}"),
            None => format!("!{LABEL_INSTANCE}"),
        }
    }
    fn visible(&self, labels: &BTreeMap<String, String>) -> bool {
        labels.get(LABEL_INSTANCE) == self.instance_id.as_ref()
    }
}

#[derive(Debug)]
struct EvalError(String);
impl std::fmt::Display for EvalError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}
impl std::error::Error for EvalError {}

fn now_rfc3339() -> String {
    let now = Timestamp::now();
    Timestamp::from_second(now.as_second())
        .unwrap_or(now)
        .to_string()
}

fn str_at<'a>(v: &'a Value, path: &[&str]) -> Option<&'a str> {
    let mut cur = v;
    for p in path {
        cur = cur.get(*p)?;
    }
    cur.as_str()
}

fn arr_at<'a>(v: &'a Value, path: &[&str]) -> Vec<Value> {
    let mut cur = v;
    for p in path {
        match cur.get(*p) {
            Some(x) => cur = x,
            None => return vec![],
        }
    }
    cur.as_array().cloned().unwrap_or_default()
}

fn non_empty(s: Option<&str>) -> Option<String> {
    s.filter(|x| !x.is_empty()).map(|x| x.to_string())
}

/// Emit a core/v1 Event about `obj` (best effort).
async fn emit_event(ctx: &Ctx, obj: &DynamicObject, etype: &str, reason: &str, message: &str) {
    let ns = obj.namespace().unwrap_or_default();
    let name = obj.name_any();
    let mut prefix: String = name.chars().take(200).collect();
    prefix.push('.');
    let now = now_rfc3339();
    let body = json!({
        "apiVersion": "v1",
        "kind": "Event",
        "metadata": {"generateName": prefix, "namespace": ns},
        "involvedObject": {
            "apiVersion": API_VERSION,
            "kind": "TimedCommitStatus",
            "name": name,
            "namespace": ns,
            "uid": obj.metadata.uid.clone().unwrap_or_default(),
            "resourceVersion": obj.metadata.resource_version.clone().unwrap_or_default(),
        },
        "reason": reason,
        "message": message,
        "type": etype,
        "count": 1,
        "firstTimestamp": now,
        "lastTimestamp": now,
        "source": {"component": "timedcommitstatus-controller"},
        "reportingComponent": "timedcommitstatus-controller",
    });
    let ev: DynamicObject = match serde_json::from_value(body) {
        Ok(e) => e,
        Err(e) => {
            eprintln!("event build error: {e}");
            return;
        }
    };
    let api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), &ns, &ctx.ev_ar);
    if let Err(e) = api.create(&PostParams::default(), &ev).await {
        eprintln!("failed to emit event {reason} for {ns}/{name}: {e}");
    }
}

struct EvalOk {
    envs: Vec<Value>,
    children: Vec<Value>,
    requeue: Duration,
}

/// (status, reason, message)
type ReadyCond = (String, String, String);

async fn reconcile(obj: Arc<DynamicObject>, ctx: Arc<Ctx>) -> Result<Action, EvalError> {
    let ns = obj.namespace().unwrap_or_default();
    let name = obj.name_any();
    let key = format!("{ns}/{name}");
    let api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), &ns, &ctx.tcs_ar);
    // TCS-1: fetch the current object.
    let tcs = match api.get_opt(&name).await {
        Ok(Some(t)) => t,
        Ok(None) => {
            ctx.failures.lock().unwrap().remove(&key);
            return Ok(Action::await_change());
        }
        Err(e) => return Err(EvalError(format!("failed to get TimedCommitStatus {key}: {e}"))),
    };
    if !ctx.visible(tcs.labels()) {
        ctx.failures.lock().unwrap().remove(&key);
        return Ok(Action::await_change());
    }
    match evaluate(&ctx, &tcs).await {
        Ok(ok) => {
            let ready = child_readiness(&ok.children);
            write_status(&ctx, &api, &tcs, Some(&ok.envs), ready)
                .await
                .map_err(|e| EvalError(format!("failed to update status of TimedCommitStatus {key}: {e}")))?;
            ctx.failures.lock().unwrap().remove(&key);
            Ok(Action::requeue(ok.requeue))
        }
        Err(msg) => {
            eprintln!("evaluation of {key} failed: {msg}");
            let cond = (
                "False".to_string(),
                "ReconciliationError".to_string(),
                format!("Reconciliation failed: {msg}"),
            );
            if let Err(e) = write_status(&ctx, &api, &tcs, None, cond).await {
                eprintln!("failed to write error status for {key}: {e}");
            }
            Err(EvalError(msg))
        }
    }
}

fn error_policy(obj: Arc<DynamicObject>, err: &EvalError, ctx: Arc<Ctx>) -> Action {
    let key = format!("{}/{}", obj.namespace().unwrap_or_default(), obj.name_any());
    let mut f = ctx.failures.lock().unwrap();
    let n = f.entry(key.clone()).or_insert(0);
    let delay_ms: u64 = 500u64.saturating_mul(1u64 << (*n).min(20)).min(300_000);
    *n = n.saturating_add(1);
    eprintln!("retrying {key} in {delay_ms}ms after error: {err}");
    Action::requeue(Duration::from_millis(delay_ms))
}

/// Rule C-33 with CommitStatus children.
fn child_readiness(children: &[Value]) -> ReadyCond {
    let mut sorted: Vec<&Value> = children.iter().collect();
    sorted.sort_by(|a, b| {
        let an = str_at(a, &["metadata", "name"]).unwrap_or("");
        let bn = str_at(b, &["metadata", "name"]).unwrap_or("");
        an.as_bytes().cmp(bn.as_bytes())
    });
    for c in sorted {
        let cname = str_at(c, &["metadata", "name"]).unwrap_or("");
        let generation = c
            .get("metadata")
            .and_then(|m| m.get("generation"))
            .and_then(|g| g.as_i64())
            .unwrap_or(0);
        let conds = arr_at(c, &["status", "conditions"]);
        let ready = conds
            .iter()
            .find(|x| x.get("type").and_then(|t| t.as_str()) == Some("Ready"));
        let ready = match ready {
            None => {
                return (
                    "Unknown".into(),
                    NOT_READY_REASON.into(),
                    format!("CommitStatus \"{cname}\" Ready condition is missing"),
                )
            }
            Some(r) => r,
        };
        let og = ready.get("observedGeneration").and_then(|g| g.as_i64()).unwrap_or(0);
        if og != generation {
            return (
                "Unknown".into(),
                NOT_READY_REASON.into(),
                format!("CommitStatus \"{cname}\" Ready condition is not up to date"),
            );
        }
        let st = ready.get("status").and_then(|s| s.as_str()).unwrap_or("");
        if st != "True" {
            let reason = ready.get("reason").and_then(|s| s.as_str()).unwrap_or("");
            let message = ready.get("message").and_then(|s| s.as_str()).unwrap_or("");
            let st = if st == "False" { "False" } else { "Unknown" };
            return (
                st.into(),
                NOT_READY_REASON.into(),
                format!("CommitStatus \"{cname}\" is not Ready because \"{reason}\": {message}"),
            );
        }
    }
    (
        "True".into(),
        "ReconciliationSuccess".into(),
        "Reconciliation successful".into(),
    )
}

/// Rules C-30..C-34 and C-42.
async fn write_status(
    ctx: &Ctx,
    api: &Api<DynamicObject>,
    tcs: &DynamicObject,
    envs: Option<&Vec<Value>>,
    ready: ReadyCond,
) -> Result<(), kube::Error> {
    let (status, reason, message) = ready;
    let generation = tcs.metadata.generation.unwrap_or(0);
    let prev_conds = arr_at(&tcs.data, &["status", "conditions"]);
    let prev_ready = prev_conds
        .iter()
        .find(|c| c.get("type").and_then(|t| t.as_str()) == Some("Ready"))
        .cloned();
    let prev_status = prev_ready.as_ref().and_then(|c| str_at(c, &["status"])).map(String::from);
    let prev_reason = prev_ready.as_ref().and_then(|c| str_at(c, &["reason"])).map(String::from);
    let ltt = match (&prev_ready, &prev_status) {
        (Some(p), Some(s)) if *s == status => str_at(p, &["lastTransitionTime"])
            .map(String::from)
            .unwrap_or_else(now_rfc3339),
        _ => now_rfc3339(),
    };
    let new_ready = json!({
        "type": "Ready",
        "status": status,
        "reason": reason,
        "message": message,
        "observedGeneration": generation,
        "lastTransitionTime": ltt,
    });
    let mut conds: Vec<Value> = Vec::new();
    let mut placed = false;
    for c in prev_conds {
        if c.get("type").and_then(|t| t.as_str()) == Some("Ready") {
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
    let mut st = json!({
        "observedGeneration": generation,
        "conditions": conds,
        "instanceID": match &ctx.instance_id { Some(id) => Value::String(id.clone()), None => Value::Null },
    });
    if let Some(envs) = envs {
        st["environments"] = Value::Array(envs.clone());
    }
    api.patch_status(
        &tcs.name_any(),
        &PatchParams::default(),
        &Patch::Merge(json!({ "status": st })),
    )
    .await?;
    if prev_status.as_deref() != Some(status.as_str()) || prev_reason.as_deref() != Some(reason.as_str()) {
        let etype = if status == "False" { "Warning" } else { "Normal" };
        emit_event(ctx, tcs, etype, &reason, &message).await;
    }
    Ok(())
}

/// TCS-2 .. TCS-5. Returns the error description on failure.
async fn evaluate(ctx: &Ctx, tcs: &DynamicObject) -> Result<EvalOk, String> {
    let ns = tcs.namespace().unwrap_or_default();
    let tcs_name = tcs.name_any();
    let tcs_uid = tcs.metadata.uid.clone().unwrap_or_default();

    // TCS-2 / C-25: instance ID drift check; also read requeueDuration (C-11).
    let cc_api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), &ctx.ns, &ctx.cc_ar);
    let cc = cc_api.get(CC_NAME).await.map_err(|e| {
        format!("failed to get ControllerConfiguration {}/{}: {e}", ctx.ns, CC_NAME)
    })?;
    let cur_id = non_empty(str_at(&cc.data, &["spec", "instanceID"]));
    if cur_id != ctx.instance_id {
        return Err(format!(
            "ControllerConfiguration {}/{} spec.instanceID changed from {:?} to {:?} since start-up; restart the controller",
            ctx.ns,
            CC_NAME,
            ctx.instance_id.clone().unwrap_or_default(),
            cur_id.unwrap_or_default()
        ));
    }
    let requeue_ns: i128 = str_at(
        &cc.data,
        &["spec", "timedCommitStatus", "workQueue", "requeueDuration"],
    )
    .and_then(|s| parse_duration(s).ok())
    .filter(|d| *d > 0)
    .unwrap_or(3600 * SEC_NS);

    // TCS-3
    let ps_name = str_at(&tcs.data, &["spec", "promotionStrategyRef", "name"]).unwrap_or("").to_string();
    let ps_api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), &ns, &ctx.ps_ar);
    let ps = match ps_api.get_opt(&ps_name).await {
        Ok(Some(ps)) if ctx.visible(ps.labels()) => ps,
        Ok(_) => {
            return Err(format!(
                "PromotionStrategy \"{ps_name}\" not found in namespace \"{ns}\""
            ))
        }
        Err(e) => {
            return Err(format!(
                "failed to get PromotionStrategy \"{ps_name}\" in namespace \"{ns}\": {e}"
            ))
        }
    };
    let git_repo = str_at(&ps.data, &["spec", "gitRepositoryRef", "name"]).unwrap_or("").to_string();
    let ps_envs = arr_at(&ps.data, &["status", "environments"]);
    let prev_envs = arr_at(&tcs.data, &["status", "environments"]);
    let key = str_at(&tcs.data, &["spec", "key"]).unwrap_or("timer").to_string();
    let publish_to: Option<Value> = tcs
        .data
        .get("spec")
        .and_then(|s| s.get("publishTo"))
        .filter(|v| !v.is_null())
        .cloned();
    let cs_api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), &ns, &ctx.cs_ar);

    // TCS-4
    let now = Timestamp::now();
    let mut envs: Vec<Value> = Vec::new();
    let mut children: Vec<Value> = Vec::new();
    let mut written: HashSet<String> = HashSet::new();
    let mut seen_branches: HashSet<String> = HashSet::new();
    let mut next: i128 = requeue_ns;
    for e in arr_at(&tcs.data, &["spec", "environments"]) {
        let branch = str_at(&e, &["branch"]).unwrap_or("").to_string();
        let dur_str = str_at(&e, &["duration"]).unwrap_or("").to_string();
        if !seen_branches.insert(branch.clone()) {
            continue; // duplicate branch: first entry wins
        }
        let Some(ps_env) = ps_envs
            .iter()
            .find(|p| str_at(p, &["branch"]) == Some(branch.as_str()))
        else {
            continue;
        };
        let hydrated = ps_env.get("active").and_then(|a| a.get("hydrated"));
        let sha = hydrated.and_then(|h| h.get("sha")).and_then(|s| s.as_str()).unwrap_or("");
        let commit_time = hydrated
            .and_then(|h| h.get("commitTime"))
            .and_then(|s| s.as_str())
            .unwrap_or("");
        if sha.is_empty() || commit_time.is_empty() {
            continue;
        }
        let d = parse_duration(&dur_str).map_err(|err| {
            format!("TimedCommitStatus {ns}/{tcs_name} environment {branch}: {err}")
        })?;
        let ct: Timestamp = commit_time.parse().map_err(|err| {
            format!(
                "PromotionStrategy \"{ps_name}\" environment {branch}: invalid commitTime {commit_time:?}: {err}"
            )
        })?;
        let elapsed = now.as_nanosecond() - ct.as_nanosecond();
        let phase = if elapsed >= d { "success" } else { "pending" };
        let remaining = (d - elapsed).max(0);
        if phase == "pending" && remaining > 0 {
            next = next.min((remaining + 100_000_000).min(60 * SEC_NS));
        }
        envs.push(json!({
            "branch": branch,
            "sha": sha,
            "commitTime": commit_time,
            "requiredDuration": format_duration(d),
            "phase": phase,
            "atMostDurationRemaining": format_duration(remaining),
        }));

        // TCS-20 / TCS-21
        let cs_name = safe_name(&format!("{tcs_name}-{branch}-timed"));
        let mut labels = serde_json::Map::new();
        labels.insert(LABEL_TCS.into(), safe_label(&tcs_name).into());
        labels.insert(LABEL_ENV.into(), safe_label(&branch).into());
        labels.insert(LABEL_CS.into(), key.clone().into());
        if let Some(id) = &ctx.instance_id {
            labels.insert(LABEL_INSTANCE.into(), id.clone().into());
        }
        let description = if phase == "success" {
            format!("Time-based gate requirement met for {branch} environment")
        } else {
            format!(
                "Waiting for {} duration gate to complete on {branch} environment",
                format_duration(d)
            )
        };
        let mut spec = json!({
            "gitRepositoryRef": {"name": git_repo},
            "name": format!("{key}/{branch}"),
            "sha": sha,
            "phase": phase,
            "description": description,
        });
        if let Some(p) = &publish_to {
            spec["publishTo"] = p.clone();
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
                    "uid": tcs_uid,
                    "controller": true,
                    "blockOwnerDeletion": true,
                }],
            },
            "spec": spec,
        });
        let applied = cs_api
            .patch(&cs_name, &PatchParams::apply(FIELD_MANAGER).force(), &Patch::Apply(body))
            .await
            .map_err(|err| format!("failed to apply CommitStatus {ns}/{cs_name}: {err}"))?;
        // Server-side apply cannot turn an existing non-empty set into an explicit empty
        // list (the API server drops it and the CRD default comes back). Fix it up with a
        // merge patch so an explicit `[]` stays `[]` (TCS-22).
        let applied = match &publish_to {
            Some(Value::Array(a))
                if a.is_empty()
                    && applied.data.get("spec").and_then(|s| s.get("publishTo"))
                        != Some(&Value::Array(vec![])) =>
            {
                let mut pp = PatchParams::default();
                pp.field_manager = Some(FIELD_MANAGER.to_string());
                cs_api
                    .patch(&cs_name, &pp, &Patch::Merge(json!({"spec": {"publishTo": []}})))
                    .await
                    .map_err(|err| format!("failed to update CommitStatus {ns}/{cs_name}: {err}"))?
            }
            _ => applied,
        };
        written.insert(cs_name.clone());
        children.push(serde_json::to_value(&applied).unwrap_or(Value::Null));

        // TCS-30
        let old_phase = prev_envs
            .iter()
            .find(|p| str_at(p, &["branch"]) == Some(branch.as_str()))
            .and_then(|p| str_at(p, &["phase"]))
            .map(String::from);
        if old_phase.as_deref() != Some(phase) {
            let msg = format!(
                "Commit status \"{key}\" for environment branch {branch} changed from {} to {phase}",
                old_phase.as_deref().unwrap_or("<none>")
            );
            emit_event(ctx, tcs, "Normal", "CommitStatusPhaseChanged", &msg).await;
        }
    }

    // TCS-5 / TCS-25: orphans
    let selector = format!("{LABEL_TCS}={},{}", safe_label(&tcs_name), ctx.partition_selector());
    let list = cs_api
        .list(&ListParams::default().labels(&selector))
        .await
        .map_err(|err| format!("failed to list CommitStatuses in namespace {ns}: {err}"))?;
    for cs in list.items {
        let cs_name = cs.name_any();
        if written.contains(&cs_name) {
            continue;
        }
        if cs.labels().get(LABEL_TCS) != Some(&safe_label(&tcs_name)) {
            continue;
        }
        let owned = cs
            .metadata
            .owner_references
            .as_ref()
            .map(|refs| refs.iter().any(|r| r.controller == Some(true) && r.uid == tcs_uid))
            .unwrap_or(false);
        if !owned {
            continue;
        }
        match cs_api.delete(&cs_name, &DeleteParams::default()).await {
            Ok(_) => {
                emit_event(
                    ctx,
                    tcs,
                    "Normal",
                    "OrphanedCommitStatusDeleted",
                    &format!("Deleted orphaned CommitStatus {cs_name}"),
                )
                .await;
            }
            Err(kube::Error::Api(s)) if s.code == 404 => {}
            Err(err) => {
                return Err(format!("failed to delete orphaned CommitStatus {ns}/{cs_name}: {err}"))
            }
        }
    }

    let next = next.max(1_000_000);
    Ok(EvalOk {
        envs,
        children,
        requeue: Duration::from_nanos(next as u64),
    })
}

fn tcs_predicate(o: &DynamicObject) -> Option<u64> {
    let mut h = DefaultHasher::new();
    o.metadata.generation.hash(&mut h);
    o.labels().hash(&mut h);
    Some(h.finish())
}

async fn shutdown_signal() {
    use tokio::signal::unix::{signal, SignalKind};
    let mut term = signal(SignalKind::terminate()).expect("sigterm handler");
    let mut int = signal(SignalKind::interrupt()).expect("sigint handler");
    tokio::select! {
        _ = term.recv() => {},
        _ = int.recv() => {},
    }
}

async fn run() -> anyhow::Result<()> {
    // C-1 / C-2
    let kc = Kubeconfig::read()?;
    let current = kc
        .current_context
        .clone()
        .ok_or_else(|| anyhow::anyhow!("kubeconfig has no current-context"))?;
    let ns = kc
        .contexts
        .iter()
        .find(|c| c.name == current)
        .and_then(|c| c.context.as_ref())
        .and_then(|c| c.namespace.clone())
        .filter(|n| !n.is_empty())
        .ok_or_else(|| anyhow::anyhow!("current context {current:?} sets no namespace"))?;
    let mut config = Config::from_custom_kubeconfig(kc, &KubeConfigOptions::default()).await?;
    // Like Go's net/http, never proxy requests to loopback addresses.
    let host = config.cluster_url.host().unwrap_or("").trim_matches(|c| c == '[' || c == ']').to_string();
    let loopback = host == "localhost"
        || host.parse::<std::net::IpAddr>().map(|ip| ip.is_loopback()).unwrap_or(false);
    if loopback {
        config.proxy_url = None;
    }
    let client = Client::try_from(config)?;

    let cc_ar = ar("ControllerConfiguration", "controllerconfigurations");
    // C-20: read the instance ID at start-up (retry until available).
    let cc_api: Api<DynamicObject> = Api::namespaced_with(client.clone(), &ns, &cc_ar);
    let instance_id = loop {
        match cc_api.get(CC_NAME).await {
            Ok(cc) => break non_empty(str_at(&cc.data, &["spec", "instanceID"])),
            Err(e) => {
                eprintln!("cannot read ControllerConfiguration {ns}/{CC_NAME}: {e}; retrying");
                tokio::time::sleep(Duration::from_secs(1)).await;
            }
        }
    };
    eprintln!("controller namespace {ns}, instance ID {instance_id:?}");

    let ctx = Arc::new(Ctx {
        client: client.clone(),
        ns: ns.clone(),
        instance_id,
        tcs_ar: ar("TimedCommitStatus", "timedcommitstatuses"),
        ps_ar: ar("PromotionStrategy", "promotionstrategies"),
        cs_ar: ar("CommitStatus", "commitstatuses"),
        cc_ar: cc_ar.clone(),
        ev_ar: ApiResource::from_gvk_with_plural(&GroupVersionKind::gvk("", "v1", "Event"), "events"),
        failures: Mutex::new(HashMap::new()),
    });
    let sel = ctx.partition_selector();

    // TCS watch (TCS-40)
    let tcs_api: Api<DynamicObject> = Api::all_with(client.clone(), &ctx.tcs_ar);
    let writer = reflector::store::Writer::new(ctx.tcs_ar.clone());
    let reader = writer.as_reader();
    let tcs_stream = watcher(tcs_api, watcher::Config::default().labels(&sel))
        .default_backoff()
        .reflect(writer)
        .touched_objects()
        .predicate_filter(tcs_predicate, Default::default());

    // PS watch (TCS-41)
    let ps_api: Api<DynamicObject> = Api::all_with(client.clone(), &ctx.ps_ar);
    let ps_stream = watcher(ps_api, watcher::Config::default().labels(&sel))
        .default_backoff()
        .touched_objects();
    let ps_reader = reader.clone();
    let tcs_ar_ps = ctx.tcs_ar.clone();
    let ps_mapper = move |ps: DynamicObject| {
        let ns = ps.namespace().unwrap_or_default();
        let name = ps.name_any();
        ps_reader
            .state()
            .iter()
            .filter(|t| {
                t.namespace().as_deref() == Some(ns.as_str())
                    && str_at(&t.data, &["spec", "promotionStrategyRef", "name"]) == Some(name.as_str())
            })
            .map(|t| ObjectRef::new_with(&t.name_any(), tcs_ar_ps.clone()).within(&ns))
            .collect::<Vec<_>>()
    };

    // CommitStatus watch: optional extra trigger (TCS-44 allows it), speeds up child readiness.
    let cs_api: Api<DynamicObject> = Api::all_with(client.clone(), &ctx.cs_ar);
    let cs_stream = watcher(
        cs_api,
        watcher::Config::default().labels(&format!("{LABEL_TCS},{sel}")),
    )
    .default_backoff()
    .touched_objects();
    let tcs_ar_cs = ctx.tcs_ar.clone();
    let cs_mapper = move |cs: DynamicObject| {
        let ns = cs.namespace().unwrap_or_default();
        cs.metadata
            .owner_references
            .clone()
            .unwrap_or_default()
            .into_iter()
            .filter(|r| r.controller == Some(true) && r.kind == "TimedCommitStatus")
            .map(|r| ObjectRef::new_with(&r.name, tcs_ar_cs.clone()).within(&ns))
            .collect::<Vec<_>>()
    };

    // ControllerConfiguration watch: re-evaluate everything when its spec changes (C-11).
    let cc_watch_api: Api<DynamicObject> = Api::namespaced_with(client.clone(), &ns, &cc_ar);
    let cc_stream = watcher(
        cc_watch_api,
        watcher::Config::default().fields(&format!("metadata.name={CC_NAME}")),
    )
    .default_backoff()
    .touched_objects()
    .predicate_filter(
        |o: &DynamicObject| {
            let mut h = DefaultHasher::new();
            o.metadata.generation.hash(&mut h);
            o.data.get("spec").map(|s| s.to_string()).hash(&mut h);
            Some(h.finish())
        },
        Default::default(),
    )
    .filter_map(|r| futures::future::ready(r.ok().map(|_| ())));

    let controller = Controller::for_stream_with(tcs_stream, reader, ctx.tcs_ar.clone())
        .watches_stream_with(ps_stream, ps_mapper, ctx.ps_ar.clone())
        .watches_stream_with(cs_stream, cs_mapper, ctx.cs_ar.clone())
        .reconcile_all_on(cc_stream)
        .run(reconcile, error_policy, ctx.clone())
        .for_each(|res| {
            if let Err(e) = res {
                eprintln!("controller: {e}");
            }
            futures::future::ready(())
        });

    tokio::select! {
        _ = controller => {},
        _ = shutdown_signal() => { eprintln!("signal received, exiting"); },
    }
    Ok(())
}

#[tokio::main]
async fn main() {
    // Install signal handlers early so SIGTERM during start-up is handled promptly.
    let sig = tokio::spawn(shutdown_signal());
    tokio::select! {
        res = run() => {
            if let Err(e) = res {
                eprintln!("fatal: {e}");
                std::process::exit(1);
            }
            std::process::exit(0);
        }
        _ = sig => {
            std::process::exit(0);
        }
    }
}
