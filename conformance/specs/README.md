# Conformance specs

These specs describe what a GitOps Promoter controller does **as seen from outside the process**. They do not
say how to build it. Any language works, as long as the program passes the conformance suite (see "Running the conformance suite").

## What a spec covers

A spec describes only what the conformance suite can observe:

- Kubernetes objects the controller creates, updates, deletes or leaves alone (spec, status, labels, owner
  references).
- Kubernetes Events it emits.
- What it does on the wire to git servers and SCM APIs, and how its webhook receiver answers.
- Its process behaviour: how it is started, which configuration it reads, how it stops.

Anything else is up to the implementer: library choice, caching, work queues, retries, log format, code layout.
"Re-evaluate" means "bring the objects into the required state again", however that is done.

## Files

| File | Contents |
| --- | --- |
| `common.md` | Rules shared by every controller: process contract (C-1 to C-9), ControllerConfiguration settings, instance-ID partitioning, the Ready condition, Events, names and labels, durations, quoted strings, remote clusters, SCM provider resolution. |
| `git.md` | What the program does on the git wire: URLs and credentials, refs and files it reads, notes it reads and writes, commits it pushes (merges, conflict resolution, restores). |
| `scm.md` | The SCM REST operations (pull requests, labels, commit statuses) and the rules shared by all providers, including the credentials Secret keys and their errors. |
| `scm-github.md` | HTTP contract of GitHub (App authentication, pull requests, labels, commit statuses). |
| `scm-gitlab.md` | HTTP contract of GitLab. |
| `scm-azuredevops.md` | HTTP contract of Azure DevOps. |
| `scm-bitbucket-cloud.md` | HTTP contract of Bitbucket Cloud. |
| `scm-bitbucket-datacenter.md` | HTTP contract of Bitbucket Data Center. |
| `scm-gitea.md` | HTTP contract of Gitea and Forgejo. |
| `scm-provider.md` | The ScmProvider and ClusterScmProvider controllers: deletion protection of providers and their Secrets, `Ready`. |
| `git-repository.md` | The GitRepository controller: deletion protection while PullRequests use it, `Ready`. |
| `controller-configuration.md` | The ControllerConfiguration controller, and which CC setting each spec uses (live or start-up). |
| `promotion-strategy.md` | The PromotionStrategy controller: one ChangeTransferPolicy per environment, gating of promotion, aggregated status. |
| `change-transfer-policy.md` | The ChangeTransferPolicy controller: reading branches and notes, conflict resolution, creating and merging PullRequests, its templates and the `when` expression. |
| `change-transfer-policy-history.md` | The ChangeTransferPolicyHistory controller: recording promotions in git notes and on the object. |
| `pull-request.md` | The PullRequest controller: creating, updating, labelling, merging and closing pull requests on the SCM. |
| `restore-active-commit.md` | The RestoreActiveCommit controller: putting an older commit back on an active branch and holding promotion. |
| `webhook-receiver.md` | The HTTP webhook receiver that triggers a ChangeTransferPolicy evaluation on a push. |
| `commit-status.md` | Part 1 the CommitStatus controller (CS-*); Part 2 conventions shared by all gates (GATE-*); Part 3 the template language (TPL-*); Part 4 the expression language (EXPR-*). |
| `timed-commit-status.md` | Gate: TimedCommitStatus (an environment must have been active for a minimum time). |
| `argocd-commit-status.md` | Gate: ArgoCDCommitStatus (Argo CD Applications, local or in remote clusters, are healthy and synced). |
| `dependents-successful-commit-status.md` | Gate: DependentsSuccessfulCommitStatus (the environments an environment depends on succeeded). |
| `git-commit-status.md` | Gate: GitCommitStatus (an expression over commit metadata). |
| `scheduled-commit-status.md` | Gate: ScheduledCommitStatus (cron-based deployment windows). |
| `web-request-commit-status.md` | Gate: WebRequestCommitStatus (an HTTP request, by polling or on trigger, judged by an expression). |

The CRD schemas in `config/crd/bases/*.yaml` give the field names, types, defaults and validation. The specs
refer to fields by their JSON path (for example `spec.promotionStrategyRef.name`). Each rule is defined in one
file; other files cite it by ID.

## Reading order

1. `common.md`. Its first section, "Process contract" (C-1 to C-9), says how the program is started, what
   environment it gets (`KUBECONFIG`, `PROMOTER_WEBHOOK_RECEIVER_ADDR`, `SSL_CERT_FILE`) and how it stops.
2. Git and SCM: `git.md`, `scm.md`, then the `scm-*.md` file of each provider, `scm-provider.md`,
   `git-repository.md`.
3. Resource controllers: `controller-configuration.md`, `promotion-strategy.md`, `change-transfer-policy.md`,
   `change-transfer-policy-history.md`, `pull-request.md`, `restore-active-commit.md`, `webhook-receiver.md`,
   and Part 1 of `commit-status.md`.
4. Gates: Parts 2 to 4 of `commit-status.md` (gate conventions, templates, expressions), then
   `timed-commit-status.md`, `argocd-commit-status.md`, `dependents-successful-commit-status.md`,
   `git-commit-status.md`, `scheduled-commit-status.md`, `web-request-commit-status.md`.

## Conventions

- **MUST**, **MUST NOT**, **SHOULD** and **MAY** are used as in RFC 2119. The suite checks the MUST rules it can observe.
  SHOULD rules are good practice that the suite does not check.
- Each rule has an ID (for example `TCS-7`) so test failures and reviews can cite it.
- Strings in `code` font are exact, byte for byte. `<placeholders>` are filled in as described.
- Where a message contains a *quoted* string, the quoting follows `common.md` C-62.
- Where a spec names a Go library (text/template, slim-sprig, expr-lang, Go durations, cron), it also lists the
  subset an implementation MUST support and what the suite exercises (`commit-status.md` TPL-9, TPL-10, EXPR-23;
  `common.md` C-60, C-61; `scheduled-commit-status.md` SCS-20 to SCS-22).
- Some MUST rules cannot be observed by the black-box suite (for example the SCM request counts of
  `pull-request.md` PR-95). They are still part of the contract.
- "Eventually" means within a few seconds of the triggering change. The suite allows 30 seconds unless a rule
  gives a tighter bound.

## Running the conformance suite

The full suite is in `conformance/controllers`. Run it from the repository root:

```sh
conformance/controllers/run.sh '<command that starts your controller>' [ginkgo flags...]
# for example, only the TimedCommitStatus specs:
conformance/controllers/run.sh '<command>' --focus=TimedCommitStatus
```

It builds the test SCM server (`bin/scm-server`, from `./test/scmserver/cmd`) if needed, starts Kubernetes API
servers (envtest) with the CRDs installed, and runs `bash -c '<command>'` from the repository root, once per
Ginkgo process plus extra copies for the instance-ID scenarios, with the environment of `common.md` C-1 to C-9.
The run happens in its own network namespace. Environment variables:

| Variable | Default | Meaning |
| --- | --- | --- |
| `CONFORMANCE_PROCS` | `1` | Ginkgo processes |
| `CONFORMANCE_LOG_DIR` | a new temporary directory | logs of the program and `report.json` |
| `KUBEBUILDER_ASSETS` | `bin/k8s/1.37.0-linux-amd64` | etcd and kube-apiserver binaries |
| `PROMOTER_TEST_SCM_PROVIDER` | `github` | which provider of the SCM server the tests use |

Specs labelled `fake-scm-only` need an in-process fake SCM and are skipped in this mode.

To develop against the same environment by hand, run `go run ./conformance/cmd/devcluster -full [-dir DIR]
[-scm-server PATH] [-scm-token TOKEN] [-scm-port-base 9000] [-webhook-addr 127.0.0.1:3333]`. It starts a main API
server (controller namespace `default`, shipped ControllerConfiguration), two remote API servers reached through
the kubeconfig Secrets `default/dev` and `default/staging`, and the SCM server, and prints the environment
variables to start your program with. The SCM server's admin API is described in
`conformance/cmd/devcluster/SCM_SERVER.md`. Without `-full`, `devcluster` starts a single API server with a
stand-in CommitStatus controller, which is enough for a gate such as TimedCommitStatus.

### The pilot

The first, smaller suite covers only TimedCommitStatus (`timed-commit-status.md`):

```sh
CONFORMANCE_IMPL='<command that starts your controller>' go test ./conformance/timedcommitstatus/
```

It is kept as the pilot; the full suite above is the one an implementation must pass.
