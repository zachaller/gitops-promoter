//! promoter-gates: see ARCHITECTURE.md for ownership and interfaces.

pub mod common;
pub mod cron;
pub mod remote;
pub mod selector;
pub mod argocd;
pub mod gitgate;
pub mod webrequest;
pub mod wrhttp;
pub mod scheduled;
pub mod timed;
pub mod dependents;

use promoter_core::Context;
use std::sync::Arc;

/// Registers every controller of this module (called once by the process before the caches start).
pub fn register(ctx: &Arc<Context>) {
    common::watch_children(ctx);
    argocd::register(ctx);
    gitgate::register(ctx);
    webrequest::register(ctx);
    scheduled::register(ctx);
    timed::register(ctx);
    dependents::register(ctx);
}
