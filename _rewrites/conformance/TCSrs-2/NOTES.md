# TimedCommitStatus controller (Rust)

## Design
- kube-rs 5.3 (`client`, `runtime`, `rustls-tls` + `ring`, `http-proxy`), tokio. All promoter resources are
  handled as `DynamicObject`/`serde_json::Value` so an explicit `publishTo: []` is kept apart from a missing one.
- Start-up: read `KUBECONFIG`, take the namespace from the current context (exit 1 if none), read
  `spec.instanceID` from `promoter-controller-configuration` once (retrying until the object can be read).
  Requests to loopback API servers never go through an HTTP(S) proxy, as in Go's net/http.
- kube-runtime `Controller` on TimedCommitStatuses (all namespaces). The partition rule is applied as a label
  selector on every watch (`!promoter.argoproj.io/instance-id` or `...=<id>`), and checked again on each GET.
  - The TCS trigger stream is filtered on (uid, generation, labels), so our own status writes do not cause loops.
  - PromotionStrategy watch (any change, including delete) -> every TCS in that namespace that references it.
  - CommitStatus watch (labelled ones) -> the controlling TCS. TCS-44 doesn't require this; it just makes child
    readiness converge without waiting for the requeue.
  - ControllerConfiguration watch (on spec change) -> re-evaluate all TCSs, so a new requeueDuration applies
    straight away and instance-ID drift shows up quickly.
- Evaluation follows TCS-1..TCS-7: fresh GET of the TCS, drift check (also reads requeueDuration), GET PS,
  build environments, server-side apply each CommitStatus (field manager
  `promoter.argoproj.io/timedcommitstatus-controller`, force), phase events, orphan deletion (label selector plus
  controller-owner uid check), then the status is written as a JSON merge patch on `/status`. Other condition
  types are kept. On failure only conditions/observedGeneration/instanceID are written, so
  `status.environments` stays as it was.
- Requeue after success: min(requeueDuration, remaining+100ms, 60s) if some env is pending with remaining > 0,
  otherwise requeueDuration (1h if it is missing, can't be parsed or isn't positive). Failures: per-object
  exponential back-off of 0.5s, 1s, 2s, ... up to 5 min, reset after a success.
- Events are core/v1 Events (generateName `<tcs>.`) whose involved object is the TCS, including
  `OrphanedCommitStatusDeleted`.
- SIGTERM/SIGINT end the process at once (exit 0).

## Ambiguities and how I resolved them
- Server-side apply cannot change an existing `publishTo: ["scm"]` to `[]`. The API server drops the empty
  set and the CRD default comes back. When the TCS asks for `[]` and the apply result is not `[]`, the controller
  sends a JSON merge patch `{"spec":{"publishTo":[]}}` with the same field manager (TCS-22).
- Child readiness uses the objects returned by the apply, as TCS-6 says. When the phase changes, the CommitStatus
  generation goes up, so Ready briefly reads "Ready condition is not up to date" (Unknown) and then turns True on
  the next evaluation, which the CommitStatus watch triggers.
- A missing `observedGeneration` on a child Ready condition counts as 0, so it never matches the generation.
- Duplicate branches in `spec.environments`: the first one wins and later ones are skipped. Otherwise the
  list-map status would be rejected.
- An empty-string `spec.instanceID` counts as absent.
- Drift error text: `ControllerConfiguration <ns>/<name> spec.instanceID changed from "<old>" to "<new>" ...`.
  Missing PS: `PromotionStrategy "<name>" not found in namespace "<ns>"`. A PS hidden by its label gives the
  same message.
- Durations: Go `time.ParseDuration` syntax, computed with nanosecond precision. `atMostDurationRemaining`
  therefore often has nine decimals, e.g. `59m58.951609238s`. The PS `commitTime` string is copied into status
  unchanged.
- An unparsable `duration` or `commitTime` fails the evaluation (Ready=False). CommitStatuses already written in
  that pass stay.

## Not done / limitations
- No metrics or health endpoints.
- No leader election.
- If a TCS goes from an explicit `publishTo` to absent (only possible by getting around the CRD default), a
  CommitStatus that was fixed up to `[]` by merge patch keeps `[]`.
