---
specmd: 1
id: internal.scms.fake
title: In-memory fake SCM provider used by controller tests
package: github.com/argoproj-labs/gitops-promoter/internal/scms/fake
dir: internal/scms/fake
implements:
  - internal/scms/fake/commit_status.go
  - internal/scms/fake/git_operations.go
  - internal/scms/fake/pullrequest.go
generated: []
tests: []
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.types.constants
  - internal.utils
---

## Purpose

A test double for [[internal.scms]] selected when an ScmProvider has `spec.fake` set. Pull requests
live in a process-global in-memory map keyed by repository and branch pair; merges are performed
for real with the `git` CLI against the test git HTTP server that the controller test suite
([[internal.controller--core]] `suite_test.go`) runs on `localhost:5000+GinkgoParallelProcess()`, and
a GitHub-style push webhook is then posted to the suite's webhook receiver. Controller tests
([[internal.controller--pullrequest]], [[internal.controller--changetransferpolicy]], ...) observe
this package's behavior and call its test helpers, so every rule below is normative.

## Concepts

- **git server URL**: `http://localhost:<5000+ginkgo.GinkgoParallelProcess()>/<owner>/<name>` with
  `owner/name = GitRepository.Spec.Fake.Owner/Name`.
- **map key**: `"<owner>/<name>/<Spec.SourceBranch>/<Spec.TargetBranch>"` of a `v1alpha1.PullRequest`.
  The key does NOT include `Status.ID`, namespace or object name.
- **entry**: `{id, state, createdAt, mergedTargetSha, labels, hideFromFindOpen}`.
- **call counts**: per `PullRequest.UID` counters `findOpen`, `update`, `label`, `mergeShaMismatch`.

## API

```go
package fake

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// ---- git_operations.go ----

// GitAuthenticationProvider implements scms.GitOperationsProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewFakeGitAuthenticationProvider returns a VALUE (not a pointer).
func NewFakeGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) GitAuthenticationProvider
// GetGitHttpsRepoUrl returns the git server URL (Concepts) regardless of spec.fake.domain.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepo v1alpha1.GitRepository) string
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) // always ("", nil)
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)  // always ("git", nil)

// ---- commit_status.go ----

// CommitStatus implements scms.CommitStatusProvider; it has no state.
type CommitStatus struct{}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewFakeCommitStatusProvider never fails.
func NewFakeCommitStatusProvider(secret v1.Secret) (*CommitStatus, error)
func (cs CommitStatus) Set(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) // B1

// ---- pullrequest.go ----

// PullRequest implements scms.PullRequestProvider. All instances share the package state.
type PullRequest struct {
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

func NewFakePullRequestProvider(k8sClient client.Client) *PullRequest
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (id string, err error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error

// Test helpers (used by controller tests).
func (pr *PullRequest) GetRecordedState(ctx context.Context, pullRequest v1alpha1.PullRequest) (exists bool, state v1alpha1.PullRequestState, id string, err error)
func (pr *PullRequest) SetHideFromFindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest, hide bool) error
func (pr *PullRequest) MarkMergedExternally(ctx context.Context, pullRequest v1alpha1.PullRequest, mergedTargetSha string) error
func (pr *PullRequest) DeletePullRequest(ctx context.Context, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) GetAppliedLabels(ctx context.Context, pullRequest v1alpha1.PullRequest) ([]string, error)
func SetScmLabels(ctx context.Context, k8sClient client.Client, pullRequest v1alpha1.PullRequest, labelNames []string) error
func ResetPullRequestCallCounts(uid types.UID)
func FindOpenCallCount(uid types.UID) uint64
func UpdateCallCount(uid types.UID) uint64
func PullRequestSCMCallCount(uid types.UID) uint64 // findOpen + update
func LabelCallCount(uid types.UID) uint64
func MergeShaMismatchCount(uid types.UID) uint64

// Package state and internal helpers (names free; see State and Concurrency):
var (
	pullRequests   map[string]pullRequestProviderState // nil until the first Create
	mutexPR        sync.RWMutex
	prCallCounts   = map[types.UID]pullRequestCallCounts{}
	prCallCountsMu sync.Mutex
)
type pullRequestCallCounts struct {
	findOpen         uint64
	update           uint64
	label            uint64
	mergeShaMismatch uint64
}
type pullRequestProviderState struct {
	createdAt        time.Time
	id               string
	state            v1alpha1.PullRequestState
	mergedTargetSha  string
	labels           []string
	hideFromFindOpen bool
}
func recordPullRequestCall(pullRequest v1alpha1.PullRequest, record func(*pullRequestCallCounts))
func readPullRequestCallCount(uid types.UID, read func(pullRequestCallCounts) uint64) uint64
func (pr *PullRequest) hasCommitsBetween(ctx context.Context, owner, name, base, head string) (bool, error)
func (pr *PullRequest) findOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (bool, string, time.Time, []string)
func (pr *PullRequest) getMapKey(pullRequest v1alpha1.PullRequest, owner, name string) string
func (pr *PullRequest) sendWebhook(ctx context.Context, pullRequest v1alpha1.PullRequest, beforeSha string)
func (pr *PullRequest) buildGitHubWebhookPayload(beforeSha, ref string) string
func (pr *PullRequest) runGitCmd(ctx context.Context, gitPath string, args ...string) (string, error)
```

## Behavior

### Commit statuses and git auth

- **B1** `CommitStatus.Set`: `Spec.Sha == ""` → error `sha is required`; `Spec.Phase == ""` → error
  `phase is required`; else set `Status.Phase = Spec.Phase`, `Status.Sha = Spec.Sha` (Status.Id
  untouched) and return the same pointer. No I/O.
- **B2** Git auth: URL per Concepts (no `.git` suffix, plain http), user `git`, empty token, no error.

### Common

- **B3** Every method that needs the repository resolves the GitRepository
  `{pullRequest.Namespace, pullRequest.Spec.RepositoryReference.Name}` with
  `utils.GetGitRepositoryFromObjectKey`; failure → `failed to get GitRepository: %w` (except in
  `findOpen`, B9). Keys use `gitRepo.Spec.Fake.Owner/Name`.
- **B4** Call counting: `recordPullRequestCall` does nothing when `pullRequest.UID == ""`; otherwise
  increments the selected counter of that UID under `prCallCountsMu`. Readers return 0 for unknown UIDs.
  `ResetPullRequestCallCounts(uid)` deletes the UID's counters.

### Pull requests

- **B5** `Create`:
  1. resolve the GitRepository (B3);
  2. `hasCommitsBetween(owner, name, base, head)` (B6); error → `failed to compare <base> and <head>: %w`;
     false → error `no commits between <base> and <head>`;
  3. under the write lock: initialize the map if nil; if an entry exists for the key AND is
     `PullRequestOpen` → return `("", "pull request already exists and is open")`;
  4. `id = strconv.Itoa(len(pullRequests) + 1)` computed BEFORE inserting (so re-creating over an
     existing non-open entry yields `len+1` while the map size is unchanged; ids may repeat across
     keys); store a fresh entry `{id, state: PullRequestOpen, createdAt: time.Now()}` (labels, merged
     SHA and hide flag reset); return `(id, nil)`.
  No call is counted.
- **B6** `hasCommitsBetween`: `git ls-remote <gitServerURL> refs/heads/<base> refs/heads/<head>`; parse
  `"<sha>\t<ref>"` lines. Either ref missing → true. Equal SHAs → false. Otherwise in a new temp dir:
  `git init --bare .`, `git fetch --filter=blob:none <url> +refs/heads/<base>:refs/base +refs/heads/<head>:refs/head`,
  `git rev-list --count refs/base..refs/head`; true iff the trimmed count is not `"0"`. Temp dir removed.
  The ls-remote runs with `dir = ""` (the process working directory). Every `runGitCmd` error is
  returned unwrapped; a temp-dir failure → `failed to create temp dir: %w` (no panic, unlike B11).
- **B7** `Update`: increments `update` (B4) and returns nil. It changes nothing and does no I/O.
- **B8** `Close`: `Status.ID == ""` → error `cannot close pull request: status.id is empty` (before any
  lookup). Resolve GitRepository; under the write lock, missing key (or nil map) → error
  `pull request not found`; else replace the entry with `{id, state: PullRequestClosed, createdAt, labels}`
  (merged SHA and hide flag cleared). Closing an already closed/merged entry succeeds.
- **B9** `FindOpen`: FIRST increment `findOpen` (B4), even if the lookup then fails. Under the read
  lock: nil map → not found (no GitRepository lookup); GitRepository lookup error → logged, not found
  (nil error); entry missing, not `PullRequestOpen`, or `hideFromFindOpen` → not found. Found →
  `FindOpenResult{Found: true, ID: entry.id, CreationTime: entry.createdAt, SCMLabels: copy(entry.labels), LabelsReported: true}`.
  Not found → zero `FindOpenResult`, nil error. It never returns an error.
- **B10** `Get`: resolve GitRepository (B3 error). Under the read lock: nil map, missing key, or
  `entry.id != Status.ID` → zero result (`Found=false`), nil error. Else `Found=true`,
  `State = entry.state`, and `MergedTargetSHA = entry.mergedTargetSha` only when merged. `MergedAt`
  is never set. `hideFromFindOpen` does not affect `Get`.
- **B11** `Merge` (performs a real merge):
  1. `Status.ID == ""` → error `pull request ID is empty, cannot merge`;
  2. create a temp dir (`os.MkdirTemp("", "*")`; failure panics with the string
     `could not make temp dir for repo server`), removed at the end;
  3. resolve the GitRepository (B3);
  4. in the temp dir run, failing on the first error (errors returned as produced by `runGitCmd`
     unless a prefix is given):
     `git clone --verbose --progress --filter=blob:none -b <TargetBranch> <gitServerURL> .`;
     `git config user.name "GitOps Promoter"`; `git config user.email GitOpsPromoter@argoproj.io`;
     `git config pull.rebase false`; `git fetch --all` (prefix `failed to fetch all: `);
     `git rev-parse origin/<SourceBranch>` (prefix `failed to get SHA of source branch: `);
  5. WHEN the trimmed source SHA != `Spec.MergeSha` THEN increment `mergeShaMismatch` (B4) and return
     error `source branch HEAD SHA "<actual>" does not match expected merge SHA "<MergeSha>"` (nothing
     pushed);
  6. `git rev-parse origin/<TargetBranch>` → `beforeSha` (prefix
     `failed to get SHA of target branch before merge: `);
     `git merge --no-ff origin/<SourceBranch> -m <Spec.Commit.Message>`;
     `git rev-parse HEAD` → `mergedTargetSha` (prefix `failed to get merged target SHA: `); `git push`;
  7. send the webhook (B13) with `beforeSha`;
  8. under the write lock: missing key → error `pull request not found` (the push already happened);
     else replace the entry with `{id, state: PullRequestMerged, createdAt, labels, mergedTargetSha}`
     (hide flag cleared);
  9. return `MergeResult{CommitSHA: mergedTargetSha}`.
  The merge commit's author is therefore `GitOps Promoter <GitOpsPromoter@argoproj.io>`, its message is
  exactly `Spec.Commit.Message`, and its second parent is the source head. Merge does not check the
  entry's state before merging.
- **B12** `runGitCmd(ctx, dir, args...)`: `exec.CommandContext(ctx, "git", args...)` in `dir` with the
  environment set to ONLY `GIT_TERMINAL_PROMPT=0`; stdout and stderr captured separately. On failure:
  if stderr contains `already exists and is not an empty directory` or stdout contains
  `nothing to commit, working tree clean` → return stdout and nil; else error
  `failed to run git command: <stderr>` (stderr inserted with `%s`, nothing wrapped). A `cmd.Start`
  failure → `failed to start git command: %w`. Success → the full untrimmed stdout (callers trim).
- **B13** `sendWebhook`: POST to `http://localhost:<constants.WebhookReceiverPort + GinkgoParallelProcess()>/`
  (port 3333+N) with body `{"before":"<beforeSha>","pusher":{"name":"fake-scm"},"ref":"refs/heads/<TargetBranch>"}`
  (JSON of a map), headers `Content-Type: application/json`, `X-Github-Event: push`,
  `X-Github-Delivery: pr-merge-delivery-<unix seconds>`, client timeout 5s. Any failure or a status
  other than 204 is only printed to stdout; it never fails the merge.
- **B14** `GetUrl`: resolve GitRepository; if the key exists →
  `http://localhost:5000/<owner>/<name>/pull/<entry.id>` (fixed port 5000, not per-process); else error
  `pull request not found`.
- **B15** `AddLabels`: increment `label` (B4) first; resolve GitRepository; under the write lock,
  missing key → error `pull request not found`; else append each name not already present (order
  preserved, no duplicates). `RemoveLabels`: increment `label` first; resolve GitRepository; missing key
  → nil (success); else drop every listed name from the entry's labels.

### Test helpers

- **B16** `GetRecordedState`: resolve GitRepository; nil map or missing key → `(false, "", "", nil)`;
  else `(true, entry.state, entry.id, nil)`.
- **B17** `SetHideFromFindOpen(hide)`: resolve GitRepository; nil map or missing key → error
  `pull request not found`; else set the entry's flag.
- **B18** `MarkMergedExternally(sha)`: same lookup/errors as B17; replace the entry with
  `{id, state: PullRequestMerged, createdAt, labels, mergedTargetSha: sha}`. No git operation.
- **B19** `DeletePullRequest`: resolve GitRepository; nil map → nil; delete the key (missing key is fine).
- **B20** `SetScmLabels(ctx, k8sClient, pr, labels)`: resolve GitRepository with the given client (error →
  `failed to get GitRepository: %w`), key per the map key (Concepts) computed before taking the write
  lock, then under the write lock: nil
  map or missing key → error `pull request not found`; else set the entry's labels to `slices.Clone(labels)`
  (no call counted).
- **B21** `GetAppliedLabels`: resolve GitRepository; nil map or missing key → `(nil, nil)`; else a copy
  of the entry's labels.

## State and Concurrency

- **S1** `pullRequests` is process-global and shared by every `PullRequest` instance (controllers and
  tests create their own instances). It is nil until the first `Create`. All reads take `mutexPR.RLock`,
  all writes `mutexPR.Lock`; git commands and the webhook run outside the lock. The GitRepository
  lookup in `findOpen` happens while holding the read lock.
- **S2** Call counters are process-global per UID under their own mutex and survive across specs until
  reset.

## Freedom

- Log messages; whether `GetUrl` takes the read lock (the original does not).
- Internal helper names and how entries are copied, as long as the field resets in B5/B8/B11/B18 hold.
