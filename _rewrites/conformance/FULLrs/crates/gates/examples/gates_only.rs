//! Test harness (M4 development only): runs ONLY the gate controllers, a stand-in CommitStatus controller
//! (copies spec.sha/phase to status, Ready=True, never contacts an SCM) and fake git/SCM services
//! (branch tips from the test SCM server's admin API). It lets the gates be tested against the devcluster
//! with hand-written PromotionStrategy status. Not part of the product.

use async_trait::async_trait;
use kube::config::{KubeConfigOptions, Kubeconfig};
use promoter_core::config::StartupSettings;
use promoter_core::k8s;
use promoter_core::names::CC_NAME;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::status::{self, Readiness};
use promoter_core::types::*;
use promoter_core::{ControllerId, Context, Error, ObjectKey, Outcome, Reconciler};
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

struct FakeGit;

#[async_trait]
impl GitService for FakeGit {
    async fn open(&self, _ctx: &Arc<Context>, _scm: &ScmContext) -> Result<Arc<dyn GitRepo>, GitOpenError> {
        Err(GitOpenError::Clone(Error::new("not implemented in harness")))
    }
    async fn branch_tips(&self, _ctx: &Arc<Context>, scm: &ScmContext, branches: &[String]) -> Result<BTreeMap<String, String>, Error> {
        let gh = scm.git_repository.spec.github.clone().unwrap_or_default();
        let repos: serde_json::Value = reqwest::get("http://127.0.0.1:9200/api/repos")
            .await
            .map_err(|e| Error::new(e.to_string()))?
            .json()
            .await
            .map_err(|e| Error::new(e.to_string()))?;
        let repo = repos
            .as_array()
            .and_then(|a| a.iter().find(|r| r["owner"] == gh.owner.as_str() && r["name"] == gh.name.as_str()))
            .ok_or_else(|| Error::new("repo not found"))?;
        let mut out = BTreeMap::new();
        let mut missing = Vec::new();
        for b in branches {
            match repo["branches"][b].as_str() {
                Some(s) => {
                    out.insert(b.clone(), s.to_string());
                }
                None => missing.push(b.clone()),
            }
        }
        if !missing.is_empty() {
            return Err(Error::new(format!("couldn't find remote ref refs/heads/{}", missing.join(", refs/heads/"))));
        }
        Ok(out)
    }
}

struct FakeScm;

#[async_trait]
impl ScmService for FakeScm {
    async fn client(&self, _ctx: &Arc<Context>, _scm: &ScmContext) -> Result<Arc<dyn ScmClient>, Error> {
        Err(Error::new("not implemented in harness"))
    }
    async fn api_auth_headers(&self, _ctx: &Arc<Context>, scm: &ScmContext) -> Result<AuthHeaders, Error> {
        Ok(vec![("Authorization".into(), format!("Bearer {}", scm.secret_value("token").unwrap_or("x")))])
    }
    fn allowed_api_host(&self, scm: &ScmContext) -> String {
        scm.domain()
    }
}

struct StandInCs;

#[async_trait]
impl Reconciler for StandInCs {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        let Some(cs) = k8s::get_visible::<CommitStatus>(&ctx, &key.namespace, &key.name).await? else { return Ok(None) };
        let mut st = cs.status.clone();
        st.sha = cs.spec.sha.clone();
        st.phase = cs.spec.phase.clone();
        status::finish(&ctx, &cs, &st, &Ok(()), Readiness::Default).await?;
        Ok(None)
    }
}

#[tokio::main]
async fn main() {
    tracing_subscriber::fmt()
        .with_env_filter(tracing_subscriber::EnvFilter::try_from_env("PROMOTER_LOG").unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")))
        .init();
    let kc = Kubeconfig::read().unwrap();
    let current = kc.current_context.clone().unwrap_or_default();
    let namespace = kc.contexts.iter().find(|c| c.name == current).and_then(|c| c.context.as_ref()).and_then(|c| c.namespace.clone()).unwrap();
    let ca_pem = std::env::var("SSL_CERT_FILE").ok().map(|p| std::fs::read(p).unwrap());
    let config = kube::Config::from_custom_kubeconfig(kc, &KubeConfigOptions::default()).await.unwrap();
    let client = kube::Client::try_from(config).unwrap();
    let api: kube::Api<ControllerConfiguration> = kube::Api::namespaced(client.clone(), &namespace);
    let cc = api.get(CC_NAME).await.unwrap();
    let instance_id = cc.spec.instance_id.clone().filter(|s| !s.is_empty());
    let startup = StartupSettings::from_spec(&cc.spec);
    let ctx = Context::new(client, namespace, instance_id, startup, ca_pem);
    ctx.set_git_service(Arc::new(FakeGit));
    ctx.set_scm_service(Arc::new(FakeScm));
    ctx.add_controller(ControllerId::CommitStatus, Arc::new(StandInCs));
    ctx.cache.commit_statuses.on_change(|ctx, old, new| {
        if let Some(n) = new {
            if old.map(|o| o.metadata.generation != n.metadata.generation).unwrap_or(true) {
                ctx.enqueue(ControllerId::CommitStatus, ObjectKey::new(k8s::namespace_of(&n.metadata).to_string(), k8s::name_of(&n.metadata).to_string()));
            }
        }
    });
    promoter_gates::register(&ctx);
    promoter_core::cache::Cache::start(&ctx);
    let _ = tokio::time::timeout(Duration::from_secs(90), ctx.cache.wait_synced()).await;
    ctx.start_queues();
    tracing::info!("harness started");
    let _ = tokio::signal::ctrl_c().await;
}
