//! Minimal Rust views of the promoter custom resources. Only the fields this controller uses are typed;
//! everything else is kept as raw JSON.

use kube::CustomResource;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

#[derive(Deserialize, Serialize, Clone, Debug, Default)]
pub struct NameRef {
    #[serde(default)]
    pub name: String,
}

#[derive(Deserialize, Serialize, Clone, Debug, Default)]
pub struct TcsEnvironment {
    #[serde(default)]
    pub branch: String,
    #[serde(default)]
    pub duration: String,
}

#[derive(CustomResource, Deserialize, Serialize, Clone, Debug, Default)]
#[kube(
    group = "promoter.argoproj.io",
    version = "v1alpha1",
    kind = "TimedCommitStatus",
    namespaced,
    status = "Value",
    schema = "disabled"
)]
#[serde(rename_all = "camelCase")]
pub struct TimedCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub environments: Vec<TcsEnvironment>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(CustomResource, Deserialize, Serialize, Clone, Debug, Default)]
#[kube(
    group = "promoter.argoproj.io",
    version = "v1alpha1",
    kind = "PromotionStrategy",
    namespaced,
    status = "Value",
    schema = "disabled"
)]
pub struct PromotionStrategySpec {
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

#[derive(CustomResource, Deserialize, Serialize, Clone, Debug, Default)]
#[kube(
    group = "promoter.argoproj.io",
    version = "v1alpha1",
    kind = "CommitStatus",
    namespaced,
    status = "Value",
    schema = "disabled"
)]
pub struct CommitStatusSpec {
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

#[derive(CustomResource, Deserialize, Serialize, Clone, Debug, Default)]
#[kube(
    group = "promoter.argoproj.io",
    version = "v1alpha1",
    kind = "ControllerConfiguration",
    namespaced,
    status = "Value",
    schema = "disabled"
)]
pub struct ControllerConfigurationSpec {
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

impl ControllerConfigurationSpec {
    /// `spec.instanceID`; an empty string counts as absent.
    pub fn instance_id(&self) -> Option<String> {
        match self.rest.get("instanceID") {
            Some(Value::String(s)) if !s.is_empty() => Some(s.clone()),
            _ => None,
        }
    }

    /// `spec.timedCommitStatus.workQueue.requeueDuration`, raw.
    pub fn tcs_requeue_duration(&self) -> Option<String> {
        self.rest
            .get("timedCommitStatus")?
            .get("workQueue")?
            .get("requeueDuration")?
            .as_str()
            .map(|s| s.to_string())
    }
}
