# TimedCommitStatus controller (Rust)

## Design
- Stack: kube-rs 5.3 (rustls + ring, `unstable-runtime` for `Controller::for_stream`), k8s-openapi 0.29, tokio.
- `src/types.rs`: minimal CRD types (only used fields are typed; the rest is raw JSON).
- `src/util.rs`: Go-compatible `ParseDuration` / `Duration.String()` (C-60/C-61), `SafeName`, `SafeLabel`, with unit tests for every spec example.
- `src/main.rs`: start-up (kubeconfig, namespace from the current context, else exit 1), reads `spec.instanceID` once,
  then runs one kube-runtime `Controller` for TimedCommitStatus:
  - All watches (TCS, PS, CommitStatus) use a label selector for the partition (`!instance-id` or `instance-id=<id>`); each
    evaluation also re-checks labels of the freshly fetched TCS and PS.
  - TCS triggers are filtered by (uid, generation), so our own status writes do not cause re-evaluation loops (TCS-40).
  - PS changes (any, incl. delete) map to the TCSs in the same namespace that reference them (TCS-41).
  - CommitStatuses owned by a TCS also trigger evaluation (allowed; makes Ready converge quickly when the CommitStatus controller marks them Ready).
  - Any change to the ControllerConfiguration re-evaluates all TCSs (so requeueDuration / instance-ID drift changes take effect at once).
- Evaluation follows TCS-1..7 literally. CommitStatuses are written by server-side apply (field manager
  `promoter.argoproj.io/timedcommitstatus-controller`, force). Status is written with a JSON merge patch on the
  status subresource (whole `conditions`/`environments` lists; other condition types kept). Events are core/v1 Events.
- Requeue after success: pending -> min(remaining + 100ms, 60s, requeueDuration); otherwise requeueDuration read in that
  evaluation (1h if missing, unparsable or <= 0). Failures: exponential back-off 0.5s doubling to a 10s cap.
- SIGTERM/SIGINT: immediate `exit(0)`.

## Ambiguities / decisions
- SSA drops an explicit empty `publishTo: []` when the field previously held items (CRD default `["scm"]` comes back).
  When the applied object's `spec.publishTo` differs from the TCS value, a follow-up merge patch sets it exactly (TCS-22).
- `spec.publishTo` "absent" is practically unreachable because the TCS CRD itself defaults it to `["scm"]`; if absent we omit it.
- `status.environments[].commitTime` is written as UTC RFC3339 with second precision (like Go's metav1.Time); elapsed time uses full precision.
- Duplicate branches in `spec.environments`: only the first is used (status list is a map keyed by branch).
- Unparsable `duration` or `commitTime` of an environment that is otherwise eligible fails the evaluation (error names the branch).
- Instance-ID drift error and PS-not-found error messages are my own wording; the PS one contains the PS name.
- A Ready condition with no `observedGeneration` on a child counts as generation 0 (thus "not up to date" if the child's generation differs).
- HTTPS proxy environment variables are ignored for the API-server connection (kube-rs would otherwise pick up HTTPS_PROXY).
- Orphan listing also applies the partition label selector, so CommitStatuses of other instances are never deleted.

## Not done
- No metrics/health endpoints, no leader election.
