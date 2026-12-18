# Conformance specs

These specs describe what a GitOps Promoter controller does **as seen from outside the process**. They do not
say how to build it. Any language works, as long as the program passes the conformance suite for its feature.

## What a spec covers

A spec describes only what the conformance suite can observe:

- Kubernetes objects the controller creates, updates, deletes or leaves alone (spec, status, labels, owner
  references).
- Kubernetes Events it emits.
- Its process behaviour: how it is started, which configuration it reads, how it stops.

Anything else is up to the implementer: library choice, caching, work queues, retries, log format, code layout.
"Re-evaluate" means "bring the objects into the required state again", however that is done.

## Files

| File | Contents |
| --- | --- |
| `common.md` | Rules shared by every controller: process contract, configuration, instance-ID partitioning, the Ready condition, Events, naming and label helpers, duration format. |
| `<feature>.md` | One controller: the resources it reads and writes and the rules it follows. |

The CRD schemas in `config/crd/bases/*.yaml` give the field names, types, defaults and validation. The specs
refer to fields by their JSON path (for example `spec.promotionStrategyRef.name`).

## Conventions

- **MUST**, **MUST NOT**, **SHOULD** and **MAY** are used as in RFC 2119. The suite checks the MUST rules.
  SHOULD rules are good practice that the suite does not check.
- Each rule has an ID (for example `TCS-7`) so test failures and reviews can cite it.
- Strings in `code` font are exact, byte for byte. `<placeholders>` are filled in as described.
- "Eventually" means within a few seconds of the triggering change. The suite allows 30 seconds unless a rule
  gives a tighter bound.

## Running the conformance suite

```sh
CONFORMANCE_IMPL="<command that starts your controller>" go test ./conformance/timedcommitstatus/
```

The suite starts a Kubernetes API server (envtest) with the CRDs installed and runs `bash -c "$CONFORMANCE_IMPL"`
with `KUBECONFIG` set. See `common.md` (process contract) for what the program receives.
