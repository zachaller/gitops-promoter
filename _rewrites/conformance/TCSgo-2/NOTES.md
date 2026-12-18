# TimedCommitStatus controller (Go)

## Design
- Plain client-go (dynamic client + unstructured objects, no generated types, no controller-runtime).
- `main.go`: reads KUBECONFIG via clientcmd; the controller namespace is the current context's
  `namespace` (exit 1 if missing). Reads `spec.instanceID` of `promoter-controller-configuration` once at
  start-up (retries until readable). Informers (all namespaces) on TimedCommitStatus, PromotionStrategy and
  CommitStatus, label-filtered by the instance-ID partition (`!promoter.argoproj.io/instance-id` or
  `promoter.argoproj.io/instance-id=<id>`), plus one on the ControllerConfiguration. A rate-limited
  workqueue (exponential 500ms..5m on failure) with 4 workers. SIGTERM/SIGINT shut down the queue and exit.
- Triggers: TCS add / generation or label change; PS add/delete/generation/label/`status.environments[].active.hydrated`
  change (enqueues TCSs referencing it via an index); CommitStatus status change or deletion (enqueues the
  controlling TCS; allowed as "MAY evaluate more often", makes Ready converge once CommitStatuses become Ready);
  any ControllerConfiguration spec change re-enqueues every TCS (so requeue/instance-ID changes act at once).
- Evaluation always reads TCS, PS and ControllerConfiguration fresh from the API server (no cache staleness).
- Status is written with a JSON merge patch on the `status` subresource (no conflicts); other condition types
  are kept. Events are core/v1 Events created directly (one per occurrence, no folding).
- Re-evaluation: pending -> after min(remaining+50ms, 1m); otherwise after the CC's current
  `spec.timedCommitStatus.workQueue.requeueDuration` (1h if missing/invalid/<=0).

## Ambiguities and choices
- CommitStatus write: get-then-create/update instead of server-side apply (SSA is only "recommended").
  This guarantees exactly one ownerReference and leaves all other fields (other labels, `spec.url`, status)
  alone. Our labels are merged into existing labels. If `T.spec.publishTo` is absent (practically impossible
  because the TCS CRD defaults it) the field is removed so the CRD default re-applies.
- If an existing CommitStatus with the target name is outside our instance partition, the evaluation fails
  (it is "nonexistent" to us, yet we cannot create it).
- Duplicate branches in `spec.environments`: only the first is used (status list is a map keyed by branch).
- Invalid `duration` or unparsable PS `commitTime` for a non-skipped environment fails the evaluation.
- On any failure `status.environments` is left unchanged (not only for the missing-PS case).
- PS hidden by the partition gives the same "not found" error (containing the PS name) as a missing PS.
- Orphan event is emitted only when the delete actually removed the object (NotFound is silently ignored).
- Phase-change Events emitted before a later step fails can repeat on the retry (spec emits them inside
  the loop, before the status write).
- Empty resulting environment list: `status.environments` is removed rather than written as `[]`.
- `atMostDurationRemaining` keeps full nanosecond precision in canonical form (e.g. `4.733090288s`).

## Not done
- No metrics/health endpoints, no leader election.
