# TimedCommitStatus controller

A `TimedCommitStatus` (TCS) is a promotion gate based on time. For each listed environment it reports `pending`
until the commit currently deployed in that environment has been there for a required duration, then `success`.
It reports through `CommitStatus` objects, which other parts of the system read.

All rules in `common.md` apply. Schemas: `config/crd/bases/promoter.argoproj.io_timedcommitstatuses.yaml`,
`..._promotionstrategies.yaml`, `..._commitstatuses.yaml`, `..._controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| TimedCommitStatus | read; write `status` | `spec.promotionStrategyRef.name`, `spec.environments[].branch`, `spec.environments[].duration`, `spec.key`, `spec.publishTo` |
| PromotionStrategy | read only | `spec.gitRepositoryRef.name`, `status.environments[].branch`, `status.environments[].active.hydrated.sha`, `status.environments[].active.hydrated.commitTime` |
| CommitStatus | create, update, delete (only its own); read `status.conditions` | see TCS-20 |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.timedCommitStatus.workQueue.requeueDuration` |

`spec.key` has a CRD default of `timer`, so the API server fills it in. `spec.publishTo` may be absent, a
non-empty list, or an explicit empty list `[]`; these are three different cases (TCS-22).

## Evaluation

To *evaluate* a TCS `T` in namespace `N`:

- **TCS-1** If `T` no longer exists, do nothing.
- **TCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **TCS-3** Read the PromotionStrategy (PS) named `T.spec.promotionStrategyRef.name` in namespace `N`. If it does
  not exist, or rules C-21/C-22 hide it, the evaluation fails, and the error description MUST contain the PS
  name. `status.environments` keeps whatever it held before.
- **TCS-4** Otherwise build a new `status.environments` list by walking `T.spec.environments` in order. For each
  entry `E` (branch `B`, duration `D`):
  1. Find the entry in `PS.status.environments` whose `branch` is `B`. If there is none, or its
     `active.hydrated.sha` is empty, or its `active.hydrated.commitTime` is absent, skip `E`: no status entry,
     no CommitStatus, and no error.
  2. Let `sha` = `active.hydrated.sha`, `commitTime` = `active.hydrated.commitTime`, `now` = the current time,
     `elapsed` = `now − commitTime`.
  3. `phase` = `success` if `elapsed ≥ D`, otherwise `pending`. `remaining` = `max(D − elapsed, 0)`.
  4. Append to the list: `{branch: B, sha, commitTime, requiredDuration: D, phase, atMostDurationRemaining:
     remaining}`. Durations are written in canonical form (rule C-61).
  5. Create or update this entry's CommitStatus (TCS-20).
  6. Emit a phase-change Event (TCS-30) if `phase` differs from the phase of the entry for `B` in `T`'s
     `status.environments` before this evaluation.
- **TCS-5** Delete orphaned CommitStatuses (TCS-25).
- **TCS-6** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34) with the
  new `status.environments`. *Child readiness* (rule C-33) applies, with the CommitStatuses written in step 5 as
  the children, `<Kind>` = `CommitStatus` and `<not-ready reason>` = `CommitStatusesNotReady`. Use the state of
  each CommitStatus as the API server returned it from the write in step 5.
- **TCS-7** If any step fails, the evaluation fails (rule C-31). Changes already made stay.

## The CommitStatus for an environment

These rules are the TimedCommitStatus case of the shared gate conventions in `commit-status.md` (GATE-1 to
GATE-11); they agree with them.

- **TCS-20** For TCS `T` and branch `B` the CommitStatus is in `T`'s namespace and has:
  - `metadata.name`: `SafeName(T.metadata.name + "-" + B + "-timed")` (rule C-50).
  - `metadata.labels`:
    - `promoter.argoproj.io/timed-commit-status`: `SafeLabel(T.metadata.name)` (rule C-51)
    - `promoter.argoproj.io/environment`: `SafeLabel(B)`
    - `promoter.argoproj.io/commit-status`: `T.spec.key`
    - `promoter.argoproj.io/instance-id`: only as rule C-24 says.
  - `metadata.ownerReferences`: exactly one entry: `apiVersion: promoter.argoproj.io/v1alpha1`,
    `kind: TimedCommitStatus`, `name` and `uid` of `T`, `controller: true`, `blockOwnerDeletion: true`.
  - `spec.gitRepositoryRef.name`: the PS's `spec.gitRepositoryRef.name`.
  - `spec.name`: `T.spec.key + "/" + B`.
  - `spec.sha`: `sha` from TCS-4.
  - `spec.phase`: `phase` from TCS-4.
  - `spec.description`:
    - `success`: `Time-based gate requirement met for <B> environment`
    - `pending`: `Waiting for <D> duration gate to complete on <B> environment`, with `<D>` in canonical form
      (rule C-61), for example `Waiting for 1h0m0s duration gate to complete on environment/development environment`.
  - `spec.publishTo`: see TCS-22.
- **TCS-21** If the CommitStatus exists, update it to match TCS-20. Fields that TCS-20 does not mention, including
  its `status`, MUST be left alone. Server-side apply with field manager
  `promoter.argoproj.io/timedcommitstatus-controller` and forced ownership is the recommended way.
- **TCS-22** `spec.publishTo`: if `T.spec.publishTo` is present, copy it exactly. An explicit empty list MUST stay
  an explicit empty list `[]` on the CommitStatus, also when the CommitStatus held a non-empty list before (for
  example after `T.spec.publishTo` changed from `["scm"]` to `[]`). Server-side apply alone does not do this:
  the API server drops the empty list and the CommitStatus CRD default comes back, so follow it with a merge
  patch or use an update. If `T.spec.publishTo` is absent, do not set the field, so the CommitStatus CRD default
  (`["scm"]`) applies. (The TimedCommitStatus CRD also defaults `spec.publishTo` to `["scm"]`, so through the
  API server it is normally present.)
- **TCS-25** *Orphans.* A CommitStatus in `T`'s namespace is an orphan of `T` if (a) its controller owner
  reference points to `T`'s `uid`, (b) its label `promoter.argoproj.io/timed-commit-status` is
  `SafeLabel(T.metadata.name)`, and (c) it is not one of the CommitStatuses written in TCS-4. Delete each orphan;
  a CommitStatus that is already gone is not an error. For each deletion emit a `Normal` Event, reason
  `OrphanedCommitStatusDeleted`, message `Deleted orphaned CommitStatus <name>`. CommitStatuses that do not
  match (a) and (b) MUST NOT be deleted.

## Events

- **TCS-30** *Phase change.* `type`: `Normal`. `reason`: `CommitStatusPhaseChanged`. `message`:
  `Commit status "<key>" for environment branch <B> changed from <old> to <new>`, where `<key>` is `T.spec.key`,
  `<old>` is the previous phase or `<none>` if there was no previous entry for `B`, and `<new>` is the new phase.
- **TCS-31** The Ready transition Event of rule C-42.

## When to evaluate

- **TCS-40** Evaluate a TCS soon after it is created, and after each change to its `metadata.generation`.
- **TCS-41** Evaluate every TCS that references a PS (same namespace, `spec.promotionStrategyRef.name` equal to
  the PS name) soon after that PS is created or deleted, after a change to its `metadata.generation`, and after a
  change to any environment's `status.environments[].active.hydrated` (including environments being added or
  removed). This MUST happen within 10 seconds, whatever the requeue setting.
- **TCS-42** After a successful evaluation, evaluate the TCS again:
  - within 1 minute if some environment is `pending` with `atMostDurationRemaining > 0`;
  - otherwise after the ControllerConfiguration's current `spec.timedCommitStatus.workQueue.requeueDuration`
    (rule C-11), or after 1 hour if that cannot be read.

  It MAY evaluate more often.
- **TCS-43** After a failed evaluation, retry as rule C-35 says.
- **TCS-44** Changes to CommitStatuses do not need to trigger an evaluation.
