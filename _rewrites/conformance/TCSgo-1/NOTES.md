# TimedCommitStatus controller (Go)

## Design

- Plain client-go (dynamic client + unstructured objects), no controller-runtime. No network port is opened.
- `main.go`: loads `KUBECONFIG`, takes the namespace from the current context (exits 1 if none), reads
  `spec.instanceID` from `promoter-controller-configuration` once at start-up (retries for up to ~60s), then starts
  label-filtered dynamic informers (`!promoter.argoproj.io/instance-id` or `promoter.argoproj.io/instance-id=<id>`)
  for TimedCommitStatus, PromotionStrategy and CommitStatus, plus an informer for the ControllerConfiguration.
  4 workers drain a rate-limited work queue (per-item exponential back-off 500ms → 5m, C-35).
  SIGTERM/SIGINT shuts the queue down and exits (about 2s).
- Triggers: TCS create / generation change (status writes do not trigger); PS create/delete/generation/
  `status.environments[].active.hydrated` change → all TCS in the namespace that reference it (indexer);
  any ControllerConfiguration change → all TCS (so requeue/instance-ID changes take effect right away);
  owned CommitStatus changes → owner TCS (allowed "MAY evaluate more often"; makes Ready converge fast once the
  CommitStatus controller marks children Ready).
- `controller.go`: evaluation follows TCS-1..TCS-7. Objects are read live from the API server (not the cache)
  and hidden objects are filtered by label in code. The CC is read live on every evaluation (drift check C-25
  and requeue duration C-11). CommitStatuses are written with server-side apply, field manager
  `promoter.argoproj.io/timedcommitstatus-controller`, force. The TCS status is written with a full
  `UpdateStatus` (retries on conflict by re-reading) so `status.environments` is replaced exactly; other
  condition types are kept; the write is skipped when nothing changed.
- Requeue after success: CC `requeueDuration` (1h if missing/unparseable/≤0); if something is pending, the
  minimum of that, 1 minute and (smallest remaining + 100ms).
- Events: core/v1 Events created directly (no client-side aggregation/spam filter), involved object = the TCS.
  Orphan-deletion Events are also about the TCS.
- Durations: Go `time.ParseDuration` / `Duration.String()` match C-60/C-61 exactly.

## Ambiguities and choices

- Phase-change Events are emitted at TCS-4 step 6 (before the status write), as written in the spec.
- Orphan Event emitted only when the delete actually removed the object (NotFound/UID-precondition conflict are
  silently skipped).
- Orphan candidates are listed with the instance-ID label selector too (C-21/22: CommitStatuses of another
  partition are treated as nonexistent).
- `atMostDurationRemaining` is written with full nanosecond precision in canonical form (e.g. `8.992896729s`).
- `commitTime` is copied verbatim from the PromotionStrategy.
- Duplicate branches in `spec.environments`: only the first is used (status.environments is a map keyed by
  branch, a duplicate would make the status write fail).
- An empty `status.environments` result removes the field rather than writing `[]`.
- `spec.publishTo` absent: not set on the CommitStatus. Note the TCS CRD itself defaults `publishTo` to `["scm"]`,
  so through the API server it is never actually absent; an explicit `[]` is copied as `[]` (verified).
- CommitStatus Ready condition without `observedGeneration` counts as "not up to date".
- On failure, `status.observedGeneration`/`status.instanceID` are still written along with Ready=False
  (C-30), `status.environments` is left unchanged.
- The ControllerConfiguration missing at start-up → exit 1 after ~60s of retries.

## Not done / limitations

- No metrics/health endpoints, no leader election.
- Child-readiness cases 1 and 2 were observed end to end (the stand-in CommitStatus controller lags a write);
  case 3 (child Ready False) was only reviewed, not exercised.
