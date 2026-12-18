# Common rules

These rules apply to every GitOps Promoter controller. Feature specs refer to them by ID.

API group and version for every promoter resource: `promoter.argoproj.io/v1alpha1`. The schemas are in
`config/crd/bases/`.

## Process contract

- **C-1** The program is started with the environment variable `KUBECONFIG` set to the path of a kubeconfig
  file. It MUST connect to the cluster through that file's current context. The file may authenticate with a
  client certificate, a bearer token, or both.
- **C-2** The *controller namespace* is the namespace set in the kubeconfig's current context. The program MUST
  read it from there. If the context sets no namespace, the program MUST exit with a non-zero status.
- **C-3** The program MUST keep running until it receives `SIGTERM` or `SIGINT`. It MUST then exit within 15
  seconds. Errors that happen while it handles resources (API errors, missing objects, bad input) MUST NOT stop
  the process. It records them as described in the feature spec, retries, and goes on serving other objects.
- **C-4** The program MUST NOT need a fixed network port. Metrics and health endpoints are optional, and if
  present they MUST be off by default or bind to a free port.
- **C-5** The program MAY log anything to stdout or stderr. Log text is not checked.
- **C-6** The program watches objects in all namespaces, not only the controller namespace.

## Controller configuration

- **C-10** Settings live in a `ControllerConfiguration` object named `promoter-controller-configuration` in the
  controller namespace. It exists before the program starts.
- **C-11** Apart from `spec.instanceID` (rule C-20), the program MUST use the *current* values of this object.
  A change to a setting MUST take effect no later than the next re-evaluation that the setting affects; a restart
  MUST NOT be needed. Reading the object again for each evaluation is acceptable, and so is watching it.
- **C-12** Durations in this object, and in every promoter resource, are strings in the duration format below
  (rule C-60).

## Instance-ID partitioning

Several controller instances can share one cluster. Each one manages only its own share of the objects, chosen
by the label `promoter.argoproj.io/instance-id`.

- **C-20** At start-up the program reads `spec.instanceID` from the ControllerConfiguration (rule C-10). This
  is the *instance ID* for the life of the process. It may be absent, meaning there is no instance ID.
- **C-21** With no instance ID, the program MUST act only on promoter objects that do **not** carry the label
  `promoter.argoproj.io/instance-id`. Objects with that label, whatever its value, MUST be treated as if they
  did not exist: never evaluated, never written, never used as input.
- **C-22** With instance ID `<id>`, the program MUST act only on promoter objects whose label
  `promoter.argoproj.io/instance-id` equals `<id>`. All others MUST be treated as if they did not exist.
- **C-23** Rules C-21 and C-22 do not apply to the ControllerConfiguration. It is always read.
- **C-24** With an instance ID, every promoter object the program creates or updates MUST carry the label
  `promoter.argoproj.io/instance-id: <id>`. With no instance ID it MUST NOT add that label.
- **C-25** Each time it evaluates a resource, the program MUST check that the ControllerConfiguration's current
  `spec.instanceID` is still the start-up value (two absent values count as equal). If not, the evaluation fails
  with an error (rule C-31) and changes nothing else. The process MUST keep running.

## The Ready condition

Every promoter resource the program evaluates reports its state in `status.conditions`, a list of standard
Kubernetes conditions (`type`, `status`, `reason`, `message`, `observedGeneration`, `lastTransitionTime`).

- **C-30** After each evaluation the program MUST write the resource's status (through the `status`
  subresource), including exactly one condition of type `Ready`, with `observedGeneration` equal to the
  `metadata.generation` it evaluated. It MUST also set `status.observedGeneration` to that generation, and set
  `status.instanceID` to the instance ID (rule C-20), or leave it out when there is none.
- **C-31** If the evaluation failed: `status: "False"`, `reason: ReconciliationError`, `message:
  "Reconciliation failed: <error description>"`. The error description SHOULD name the object that caused it. The
  feature spec may require it to.
- **C-32** If the evaluation succeeded and the feature spec has a *child readiness* rule, that rule decides
  (rule C-33). Otherwise: `status: "True"`, `reason: ReconciliationSuccess`, `message: "Reconciliation successful"`.
- **C-33** *Child readiness.* Take the child objects named by the feature spec, sorted by `metadata.name`
  (byte order). The first child that matches one of these cases decides; if none matches, rule C-32's success
  values apply:
  1. The child has no `Ready` condition: `status: "Unknown"`, `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" Ready condition is missing"`.
  2. The child's `Ready` condition has an `observedGeneration` other than the child's `metadata.generation`:
     `status: "Unknown"`, `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" Ready condition is not up to date"`.
  3. The child's `Ready` status is not `"True"`: the child's status (`"False"` or `"Unknown"`),
     `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" is not Ready because \"<child reason>\": <child message>"`.

  The feature spec gives `<not-ready reason>` and the child kind.
- **C-34** `lastTransitionTime`: if the previous `Ready` condition had the same `status`, keep its
  `lastTransitionTime`. Otherwise use the current time.
- **C-35** A failed evaluation (rule C-31) MUST be retried, with a back-off of the implementer's choice that
  starts at no more than 1 second and grows to no more than 5 minutes.
- **C-36** Conditions of other types already in `status.conditions` SHOULD be kept.

## Events

- **C-40** Events are standard Kubernetes Events (core `v1` Events or `events.k8s.io/v1` Events; either is
  fine). Each one names the resource it is about as its involved/regarding object and has a `type` (`Normal` or
  `Warning`), a `reason` and a `message` (called `note` in `events.k8s.io/v1`).
- **C-41** Events are best-effort. An implementation MAY fold repeated Events with the same reason about the
  same object into one (a count or series). It MUST NOT emit an Event that the rules do not call for.
- **C-42** *Ready transition Event.* After writing the status (rule C-30), if the `Ready` condition's `status` or
  `reason` differs from the previous `Ready` condition (or there was none), emit an Event with `reason` = the new
  condition's reason and `message` = the new condition's message. Its `type` is `Warning` if the new status is
  `"False"`, otherwise `Normal`.

## Names and labels

- **C-50** *Safe unique name* `SafeName(s)`, used for names of objects the program creates. It always gives a
  valid DNS-1123 subdomain of at most 253 characters, and different inputs almost never collide:
  1. `stem` = `s` with every maximal run of characters outside `[a-zA-Z0-9]` replaced by one `-`, then
     lower-cased.
  2. `hash` = the 32-bit FNV-1a hash of the UTF-8 bytes of `stem`, written in lower-case hexadecimal with no
     leading zeros and no prefix (`0` if the hash is zero).
  3. `budget` = 253 − len(`hash`) − 1.
  4. Strip leading and trailing `-` from `stem`. If that leaves it empty, `stem` = `x`.
  5. Keep the first `budget` characters of `stem` (it is ASCII by now), then strip trailing `-`. If that leaves
     it empty, `stem` = `x`.
  6. Result: `stem + "-" + hash`.

  Examples (note that the hash is taken before step 4 strips the dashes):

  | Input | SafeName(input) |
  | --- | --- |
  | `a` | `a-e40c292c` |
  | `my-tcs-environment/development-timed` | `my-tcs-environment-development-timed-5e50204a` |
  | `--Hello World!!` | `hello-world-d01d498` |
  | `abcdefghij` × 30, then `/x` | the first 244 characters of the stem, then `-e355a22c` (253 characters) |

  FNV-1a 32-bit: start at 2166136261; for each byte, XOR it in, then multiply by 16777619 modulo 2^32.
- **C-51** *Safe label value* `SafeLabel(s)`, used for label values derived from names: replace every maximal run
  of characters outside `[a-zA-Z0-9]` with one `-` (case is kept); if the result is longer than 63 characters,
  keep only its **last** 63; then strip leading and trailing `-`. The empty string stays empty.
  Examples: `environment/development` → `environment-development`; `--Hello World!!` → `Hello-World`;
  `prefix/` + `abcdefghij` × 7 + `/env` → `bcdefghij` + `abcdefghij` × 5 + `-env`.

## Durations

- **C-60** Durations are strings made of one or more `<number><unit>` parts with no separators, for example
  `10s`, `1h30m`, `1.5h`, `500ms`, `2h45m30.5s`. Units: `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`. A number may
  have a decimal fraction. A leading `-` makes the duration negative. `0` alone means zero. The program MUST
  accept every such string.
- **C-61** When the program writes a duration, or puts one in a message, it MUST use the *canonical form*:
  - zero is `0s`;
  - under one second: one number with a unit of `ns`, `µs` or `ms` (the largest unit that keeps the number at
    least 1), with a decimal fraction if needed, trailing zeros removed (for example `1.5ms`, `250µs`);
  - otherwise `[<h>h][<m>m]<s>s`, where `<h>` is whole hours (left out when zero), `<m>` whole minutes 0–59
    (left out only when the hours are also left out and the minutes are zero), and `<s>` seconds 0–59 with
    up to nine decimal places, trailing zeros removed and the decimal point removed if nothing follows it;
  - a negative duration has a leading `-`.

  Examples: `1h0m0s`, `24h0m0s`, `1h30m0s`, `2m5s`, `10s`, `1.5s`, `59m59.25s`, `0s`.
