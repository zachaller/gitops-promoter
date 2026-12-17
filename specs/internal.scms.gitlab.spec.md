---
specmd: 1
id: internal.scms.gitlab
title: GitLab SCM provider (merge requests, commit statuses, labels)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/gitlab
dir: internal/scms/gitlab
implements:
  - internal/scms/gitlab/commit_status.go
  - internal/scms/gitlab/git_operations.go
  - internal/scms/gitlab/pullrequest.go
  - internal/scms/gitlab/utils.go
generated: []
tests:
  - internal/scms/gitlab/gitlab_suite_test.go
  - internal/scms/gitlab/pullrequest_test.go
test_cmd: go test ./internal/scms/gitlab/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for GitLab (gitlab.com or self-managed) with a personal/project access
token, using the `gitlab.com/gitlab-org/api/client-go` SDK. Pull requests are GitLab merge requests
(addressed by project ID + MR IID), commit statuses use the commit status API, and labels use the MR
`add_labels`/`remove_labels` update parameters plus the project labels API. Constructed by the
controllers, [[internal.gitauth]] and [[internal.utils.httpauth]]; exercised against
[[test.scmserver]].

## API

```go
package gitlab

import (
	"context"
	"net/http"
	"regexp"

	"github.com/go-logr/logr"
	gitlab "gitlab.com/gitlab-org/api/client-go"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GetClient creates a GitLab client from secret.Data["token"] (see B1).
func GetClient(secret v1.Secret, domain string) (*gitlab.Client, error)

// FormatMergeRequestUrl builds the web URL of a merge request from the client's base URL (see B20).
func FormatMergeRequestUrl(client *gitlab.Client, gitlabRepo *v1alpha1.GitLabRepo, prID string) string

// ApplyHTTPAuth sets the `Private-Token` header (see B3).
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error

// GitAuthenticationProvider implements scms.GitOperationsProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
	client      *gitlab.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewGitlabGitAuthenticationProvider: GetClient(*secret, spec.GitLab.Domain); error → "failed to create GitLab Client: %w".
func NewGitlabGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (*GitAuthenticationProvider, error)
func (gl GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string // B4
func (gl GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)          // secret.Data["token"], never errors
func (gl GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)           // always "oauth2"

// PullRequest implements scms.PullRequestProvider.
type PullRequest struct {
	client    *gitlab.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGitlabPullRequestProvider: GetClient(secret, domain); its error is returned unchanged.
func NewGitlabPullRequestProvider(k8sClient client.Client, secret v1.Secret, domain string) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, desc string, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error
func (pr *PullRequest) RemoveLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error

// CommitStatus implements scms.CommitStatusProvider.
type CommitStatus struct {
	client    *gitlab.Client
	k8sClient client.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewGitlabCommitStatusProvider: GetClient(secret, domain); its error is returned unchanged.
func NewGitlabCommitStatusProvider(k8sClient client.Client, secret v1.Secret, domain string) (*CommitStatus, error)
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error)

// Internal helpers (names free; listed for orientation):
var gitlabTransitionErrRe = regexp.MustCompile(`Cannot transition status via :\w+ from :(\w+)`)
func isAlreadyInDesiredState(resp *gitlab.Response, err error, phase v1alpha1.CommitStatusPhase) bool // B11
func logGitLabRateLimitsIfAvailable(logger logr.Logger, scmProvider string, resp *gitlab.Response)
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) gitlab.BuildStateValue   // B9
func buildStateToPhase(buildState gitlab.BuildStateValue) v1alpha1.CommitStatusPhase // B9
func mergedTargetSHA(mr *gitlab.MergeRequest) string                                // B16
func (pr *PullRequest) updateMergeRequestLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string, add bool) error
func (pr *PullRequest) ensureProjectLabels(ctx context.Context, repo *v1alpha1.GitRepository, labelNames []string) error
// projectArchived reports whether the repository's project (or a group above it) is archived — B24.
func (pr *PullRequest) projectArchived(ctx context.Context, repo *v1alpha1.GitRepository) (bool, error)
```

## Behavior

### Client and auth

- **B1** `GetClient(secret, domain)`: `token = secret.Data["token"]`; empty →
  error `secret "<secret.Name>" is missing required data key 'token'`. Build
  `gitlab.NewClient(token, gitlab.WithHTTPClient(&http.Client{Transport: http.DefaultTransport}), [gitlab.WithBaseURL("https://<domain>/api/v4")])`
  — the base URL option only when `domain != ""` (otherwise the SDK default `https://gitlab.com/api/v4/`).
  The client MUST use `http.DefaultTransport` (read at call time) so the process-wide CA pool applies.
  SDK error → `failed to create GitLab client: %w`. The SDK's built-in retry of 5xx/429 responses is kept
  (the scmserver tests rely on a transparently retried 502).
- **B2** The client sends the token as the `PRIVATE-TOKEN` header (SDK default for `NewClient`).
- **B3** `ApplyHTTPAuth`: empty token → error `non-empty token required in secret for GitLab SCM auth`;
  otherwise set header `Private-Token: <token>`.
- **B4** `GetGitHttpsRepoUrl`: with `spec.GitLab.Domain` set →
  `https://<domain>/<repo.Spec.GitLab.Namespace>/<repo.Spec.GitLab.Name>.git`, else
  `https://gitlab.com/<namespace>/<name>.git`; if `url.Parse` fails → `""`.

### Commit statuses

- **B9** Phase → GitLab state: `success`→`success`, `pending`→`pending`, anything else→`failed`.
  GitLab state → phase: `success`→success, `pending`→pending, anything else→failure.
- **B10** `Set`: resolve the GitRepository `{commitStatus.Namespace, Spec.RepositoryReference.Name}`
  (error → `failed to get repo: %w`); `POST /projects/{projectID}/statuses/{Spec.Sha}`
  (`Commits.SetCommitStatus(repo.Spec.GitLab.ProjectID, sha, opts, gitlab.WithContext(ctx))`) with
  `state` (B9), `target_url = Spec.Url`, `name = Spec.Name`, `description = Spec.Description` (all
  three always sent, even when empty). Record `RecordSCMCall(ctx, repo, SCMAPICommitStatus, create, resp.StatusCode, d, nil)` when a response exists.
  Success → `Status.Id = decimal(response id)`, `Status.Phase = buildStateToPhase(response status)`,
  `Status.Sha = Spec.Sha`; return the same pointer.
- **B11** WHEN the call fails with HTTP 400 AND the error text matches
  `Cannot transition status via :<action> from :<state>` AND `<state>` equals the requested GitLab
  state (B9) THEN `Set` MUST succeed: set `Status.Phase = Spec.Phase`, `Status.Sha = Spec.Sha`, leave
  `Status.Id` unchanged, return the object. (GitLab refuses re-posting the current state; e.g. a
  repeated `pending`.) Any other error → `failed to create status: %w`.

### Merge requests

All MR methods resolve the GitRepository `{Namespace: obj.Namespace, Name: obj.Spec.RepositoryReference.Name}`
(error → `failed to get GitRepository: %w` in Create, `failed to get repo: %w` elsewhere) and address the
project by `repo.Spec.GitLab.ProjectID` (int). The MR IID is parsed from `Status.ID` with
`strconv.ParseInt(..,10,64)`: Update/Close/label methods → `failed to convert MR ID "<id>" to int64: %w`;
Merge/Get → `failed to convert MR number to int64: %w`. Every call with a response is recorded via
`RecordSCMCall(ctx, repo, SCMAPIPullRequest, <op>, resp.StatusCode, d, nil)` (no rate-limit gauges).

- **B12** `Create`: `POST /projects/{id}/merge_requests` with `title`, `source_branch=head`,
  `target_branch=base`, `description=desc`; op `create`; error returned unwrapped. Returns the MR
  `iid` (not `id`) as decimal. A nil MR (or nil response) with a nil error is dereferenced (panic);
  a rewrite MAY return an error instead but MUST NOT return an empty ID with a nil error.
- **B13** `Update`: `PUT /projects/{id}/merge_requests/{iid}` with `title` and `description`; op
  `update`; error → `failed to update merge request: %w`.
- **B14** `Close`: `PUT /projects/{id}/merge_requests/{iid}` with `state_event=close`; op `close`;
  error → `failed to close merge request: %w`.
- **B15** `Merge`: `PUT /projects/{id}/merge_requests/{iid}/merge` (`AcceptMergeRequest`) with
  `auto_merge=false`, `should_remove_source_branch=false`, `squash=false`, `sha=Spec.MergeSha` (always
  sent, even when empty — GitLab then answers 409 "SHA does not match HEAD of source branch"), and
  `merge_commit_message=Spec.Commit.Message` ONLY when non-empty (GitLab answers 422 to an empty
  message); op `merge`; error returned unwrapped (so `405`, `409` and GitLab's message reach the caller).
  Success → `MergeResult{CommitSHA: mergedTargetSHA(mr)}`.
- **B16** `mergedTargetSHA(mr)`: nil → `""`; `merge_commit_sha` when non-empty, else
  `squash_commit_sha`. (A squashed MR under the default merge method reports both; the merge commit
  is the target tip.)
- **B17** `FindOpen`: `GET /projects/{id}/merge_requests?source_branch=<src>&target_branch=<tgt>&state=opened`
  (first page). If the SDK returns no response: record status `-1`, return error
  `received nil response from GitLab API: %w`. Otherwise record the status; error →
  `failed to list pull requests: %w`. First element → `Found=true`, `ID=iid`, `CreationTime=created_at`,
  `SCMLabels` = `slices.Clone(labels)` (nil stays nil, empty stays non-nil empty), `LabelsReported=true`. None → zero result.
- **B18** `Get`: `GET /projects/{id}/merge_requests/{iid}`; op `get`; 404 → zero result, nil error;
  other error → `failed to get merge request: %w`; nil MR → zero result. `state` `merged` →
  `PullRequestMerged` with `MergedTargetSHA = mergedTargetSHA(mr)` and `MergedAt = merged_at` (if
  set); `closed` → `PullRequestClosed`; anything else (open) → read the project (B24): error returned
  as is (no result); archived → `PullRequestClosed` (GitLab refuses to close an MR in an archived
  project with 403, so the controller finishes deletion without `Close`); else `PullRequestOpen`.
  `Found=true`. The project is read only for an open MR.
- **B19** `GetUrl`: GitRepository lookup, then `FormatMergeRequestUrl(pr.client, repo.Spec.GitLab, prObj.Status.ID)`.
- **B20** `FormatMergeRequestUrl`: with `u = client.BaseURL()` (a `*url.URL`, e.g. `https://gitlab.example.com/api/v4/`)
  → `<u.Scheme>://<u.Host>/<Namespace>/<Name>/-/merge_requests/<prID>`. Namespace may contain slashes
  (subgroups) and is used verbatim.
- **B21** `AddLabels`: GitRepository lookup; `ensureProjectLabels` (B23; its error returned as is);
  then `PUT /projects/{id}/merge_requests/{iid}` with `add_labels=<comma list>`; op `add-labels`;
  error → `failed to add labels to merge request: %w`.
- **B22** `RemoveLabels`: `PUT /projects/{id}/merge_requests/{iid}` with `remove_labels=<list>`; op
  `remove-labels`; error → `failed to remove labels from merge request: %w`. Removing a label the MR
  does not have succeeds (GitLab ignores it). No project label lookup.
- **B23** `ensureProjectLabels`: page `GET /projects/{id}/labels?page=N&per_page=100` starting at 1,
  continuing with `page = resp.NextPage` while `resp.CurrentPage < resp.TotalPages` (stop on nil
  response). There is no guard against `NextPage == 0` while `CurrentPage < TotalPages`; a rewrite MAY
  add one (stop the loop). Error → `failed to list project labels: %w`. List calls are not recorded in metrics.
  For each requested name not present: `POST /projects/{id}/labels` with `name` and
  `color = scms.AutoCreatedLabelColorHex` (`"#00254a"`); op `create-label`; a 409 response is
  treated as success (already exists); other error → `failed to create project label "<name>": %w`.

- **B24** `projectArchived`: `GET /projects/{id}` (`Projects.GetProject(ProjectID, nil)`); the call,
  when it has a response, is recorded with api `metrics.SCMAPIProvider` (not `PullRequest`), op
  `get`, the response status and nil rate limit; error → `failed to get project: %w`; returns
  `project != nil && project.archived` (GitLab sets `archived` also when a parent group is archived;
  the MR payload does not carry it).

## Literals

- **L1** Secret key `token`; git user `oauth2`; header `Private-Token`; API path suffix `/api/v4`.

## Examples

- **EX1** `FormatMergeRequestUrl(GetClient(secret,""), {Namespace:"mygroup",Name:"myproject"}, "123")`
  → `https://gitlab.com/mygroup/myproject/-/merge_requests/123`.
- **EX2** domain `gitlab.example.com`, namespace `oam/k8s/addons`, name `addon-template`, id `23` →
  `https://gitlab.example.com/oam/k8s/addons/addon-template/-/merge_requests/23`.
- **EX3** domain `code.mycompany.com`, `team/subteam`, `awesome-app`, `456` →
  `https://code.mycompany.com/team/subteam/awesome-app/-/merge_requests/456`.

## Freedom

- Logging (the original logs `Ratelimit-Limit/Remaining/Reset` headers when present).
- Whether every SDK call passes `gitlab.WithContext(ctx)`.
- Helper names and file split.
