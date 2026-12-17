---
specmd: 1
id: internal.scms.gitea
title: Gitea SCM provider (pull requests, commit statuses, labels)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/gitea
dir: internal/scms/gitea
implements:
  - internal/scms/gitea/commit_status.go
  - internal/scms/gitea/git_operations.go
  - internal/scms/gitea/pullrequest.go
  - internal/scms/gitea/utils.go
generated: []
tests:
  - internal/scms/gitea/commit_status_test.go
  - internal/scms/gitea/gitea_suite_test.go
test_cmd: go test ./internal/scms/gitea/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for Gitea using the `code.gitea.io/sdk/gitea` SDK (v0.25), authenticating
with a token or username/password from a Secret. Its own unit tests (package `gitea`, Ginkgo suite
`TestGitea`/"Gitea Suite") cover `CommitStatus.Set`; the rest is exercised by [[test.scmserver]]
(contract and quirk tests against a fake Gitea API at `https://<domain>/api/v1`) and the e2e suite. [[internal.scms.forgejo]] is a near-identical copy for Forgejo.

## API

```go
package gitea

import (
	"context"
	"net/http"

	"code.gitea.io/sdk/gitea"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GetClient creates a Gitea SDK client for https://<domain> (see B1).
func GetClient(domain string, secret k8sV1.Secret) (*gitea.Client, error)

// ApplyHTTPAuth sets Authorization for arbitrary Gitea API requests (see B3).
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error

// GitAuthenticationProvider implements scms.GitOperationsProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider promoterv1alpha1.GenericScmProvider
	secret      *k8sV1.Secret
	client      *gitea.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewGiteaGitAuthenticationProvider: GetClient(spec.Gitea.Domain, *secret); error → "failed to create Gitea client: %w".
func NewGiteaGitAuthenticationProvider(scmProvider promoterv1alpha1.GenericScmProvider, secret *k8sV1.Secret) (*GitAuthenticationProvider, error)
func (gap GitAuthenticationProvider) GetGitHttpsRepoUrl(repo promoterv1alpha1.GitRepository) string // B4
func (gap GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)                 // secret.Data["token"], never errors
func (gap GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)                  // always "oauth2"

// PullRequest implements scms.PullRequestProvider.
type PullRequest struct {
	giteaClient *gitea.Client
	k8sClient   k8sClient.Client
	domain      string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGiteaPullRequestProvider: GetClient(domain, secret); error returned unchanged.
func NewGiteaPullRequestProvider(k8sClient k8sClient.Client, secret k8sV1.Secret, domain string) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj promoterv1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj promoterv1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, prObj promoterv1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, prObj promoterv1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error

// CommitStatus implements scms.CommitStatusProvider (value receiver Set). Tests build
// CommitStatus{giteaClient: c, k8sClient: k} directly — field names/types normative.
type CommitStatus struct {
	giteaClient *gitea.Client
	k8sClient   k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewGiteaCommitStatusProvider: GetClient(spec.Gitea.Domain, secret); error returned unchanged.
func NewGiteaCommitStatusProvider(k8sClient k8sClient.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret k8sV1.Secret) (*CommitStatus, error)
func (cs CommitStatus) Set(ctx context.Context, csObj *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error)

// Internal helpers (names free):
const labelPageSize = 50
const (
	// pullRequestPageSize is the page size FindOpen requests (B12).
	pullRequestPageSize = 50
	// maxPullRequestPages bounds FindOpen's walk (B12).
	maxPullRequestPages = 200
)
// hasNextPullRequestPage — B19.
func hasNextPullRequestPage(resp *gitea.Response, count int) bool
func commitPhaseToGiteaStatusState(commitPhase promoterv1alpha1.CommitStatusPhase) (gitea.StatusState, error)
func mapGiteaPullRequestToGetResult(existingPR *gitea.PullRequest) scms.GetPullRequestResult
func checkOpenPR(ctx context.Context, pr PullRequest, repo *promoterv1alpha1.GitRepository, prID int64) (bool, error)
func (pr *PullRequest) labelIDsForNames(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo string, labelNames []string, createMissing bool) ([]int64, error)
func (pr *PullRequest) createRepoLabelID(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo, name string) (int64, error)
func (pr *PullRequest) repoLabelNameToID(owner, repo string) (map[string]int64, error)
func (pr *PullRequest) listAllRepoLabels(owner, repo string) ([]*gitea.Label, error)
```

## Behavior

### Client and auth

- **B1** `GetClient(domain, secret)`: collect auth options: `gitea.SetToken(token)` when
  `secret.Data["token"]` is non-empty; `gitea.SetBasicAuth(username, password)` when both
  `secret.Data["username"]` and `["password"]` are non-empty. None → error
  `missing token or user/password keys in the secret "<secret.Name>"`; both → error
  `too many authentication methods in the secret "<secret.Name>", choose one between token or user/password`.
  Then `gitea.NewClient("https://"+domain, option)` (the SDK uses `http.DefaultClient` and may query
  `GET /api/v1/version`); SDK error → `failed to create Gitea client: %w`.
- **B3** `ApplyHTTPAuth`: token → `Authorization: token <token>`; else username+password →
  `Authorization: Basic base64(username:password)`; else error
  `token or username/password required in secret for Gitea SCM auth`.
- **B4** `GetGitHttpsRepoUrl`: `https://<spec.Gitea.Domain>/<repo.Spec.Gitea.Owner>/<repo.Spec.Gitea.Name>.git`;
  `""` if `url.Parse` fails.

### Commit statuses

- **B5** Phase → state: `failure`→`failure`, `pending`→`pending`, `success`→`success`; any other phase
  → error `cannot map promoter commit phase '<phase>' to a gitea commit status` (no HTTP call).
- **B6** `Set`: GitRepository `{csObj.Namespace, Spec.RepositoryReference.Name}` (error →
  `failed to get repo: %w`); then the B5 phase mapping (its error returned unwrapped), so a lookup error
  wins over an unmappable phase; `POST /api/v1/repos/{owner}/{repo}/statuses/{sha}` (`CreateStatus`) with
  `state`, `target_url=Spec.Url`, `description=Spec.Description`, `context=Spec.Name`. Record
  `RecordSCMCall(ctx, repo, SCMAPICommitStatus, create, resp.StatusCode, d, nil)` when a response
  exists. Error → `failed to set commit status: %w`. Success → `Status.Id` = the returned status ID
  formatted in **decimal** (`strconv.FormatInt(id, 10)`, e.g. id 31 → `"31"`), `Status.Phase = Spec.Phase`,
  `Status.Sha = Spec.Sha`; returns the same pointer.

### Pull requests

All methods resolve the GitRepository `{obj.Namespace, Spec.RepositoryReference.Name}` (Create/Update/
Close/Merge/FindOpen: error → `failed to get git repository from object: %w`; Get/GetUrl/labels:
`failed to get GitRepository: %w`), using `owner/repo = repo.Spec.Gitea.Owner/Name`. IDs are parsed
with `strconv.ParseInt(Status.ID,10,64)` (Update/Close/Merge: `failed to convert PR ID "<id>" to int: %w`;
Get/labels: `failed to convert PR ID to int: %w`). Calls with a response are recorded via
`RecordSCMCall(ctx, repo, SCMAPIPullRequest, <op>, resp.StatusCode, d, nil)`.

- **B7** `Create`: `POST /api/v1/repos/{owner}/{repo}/pulls` with `head`, `base`, `title`, `body`;
  op `create`; error unwrapped; returns the PR `number` (`Index`) as decimal. A nil PR with a nil error
  is dereferenced (panic), as in B9 and `Get`; a rewrite MAY return an error instead but MUST NOT
  treat it as success.
- **B8** `Update`: `PATCH /api/v1/repos/{owner}/{repo}/pulls/{index}` with `title` and `body`
  (`EditPullRequestOption{Title: title, Body: &description}`); op `update`; error unwrapped.
- **B9** `checkOpenPR`: `GET /api/v1/repos/{owner}/{repo}/pulls/{index}`; op `get`; error →
  `(true, "failed to get pull request: %w")`; otherwise `(state != "open", nil)`.
- **B10** `Close`: `checkOpenPR` first; if it says stop, return its error (nil when the PR is merely
  not open — closing an already closed/merged PR is a successful no-op). Then `PATCH .../pulls/{index}`
  with `state=closed`; op `close`; error unwrapped.
- **B11** `Merge`: `checkOpenPR` first; if the PR is not open return `(MergeResult{}, nil)` without
  merging; if the check errored return that error. Then `POST /api/v1/repos/{owner}/{repo}/pulls/{index}/merge`
  with `Do: "merge"` (merge style), `MergeMessageField: Spec.Commit.Message`, `head_commit_id: Spec.MergeSha`
  (`MergePullRequestOption{Style: MergeStyleMerge, Message, HeadCommitId}`); op `merge`; error unwrapped.
  The SDK reports a refused merge (e.g. 409 head moved, 405) as `merged=false` with no error; then
  return error `gitea refused to merge pull request <index>: <resp.Status>`. Success →
  `MergeResult{}` (empty CommitSHA: the endpoint returns no body).
- **B12** `FindOpen` pages through the open PRs, starting at page 1:
  `GET /api/v1/repos/{owner}/{repo}/pulls?state=open&page=N&limit=50` (SDK `ListRepoPullRequests` with
  `ListOptions{Page: N, PageSize: pullRequestPageSize}`, `State: open`); each call recorded with op
  `list`; error → `failed to list pull requests (page <N>): %w`. On each page, return the first item
  whose `head.label` (SDK `Head.Name`) equals `Spec.SourceBranch` AND `base.label` (`Base.Name`) equals
  `Spec.TargetBranch`: `Found=true`, `ID=decimal(number)`, `CreationTime=*created_at`, `SCMLabels` =
  names of non-nil labels, `LabelsReported=true`. No match on the page: if
  `hasNextPullRequestPage(resp, len(page))` is false → zero result, nil error; else if
  `N >= maxPullRequestPages` (200) → error
  `no open pull request from "<source>" to "<target>" in the first 200 pages of open pull requests`
  (`%q` quoting; hitting the bound is an error, not a miss, because a miss is read as closed outside
  the controller); else request page N+1. A matching PR beyond the first page MUST be found.
- **B13** `Get`: `GET .../pulls/{index}`; op `get`; 404 → zero result; other error →
  `failed to get pull request: %w`. Mapping: `merged==true` (`HasMerged`) → `PullRequestMerged`,
  `MergedTargetSHA = merge_commit_sha` (`MergedCommitID`, if set), `MergedAt = merged_at` (if set);
  else `state=="closed"` → `PullRequestClosed`; else `PullRequestOpen`. `Found=true`.
  An open PR in an archived repository stays `PullRequestOpen` (Gitea still lets it be closed; see
  [[internal.scms#B3]]); `Get` does not read the repository's archived flag.
- **B14** `GetUrl`: `https://<pr.domain>/<owner>/<repo>/pulls/<Status.ID>`.
- **B15** `AddLabels`: map names to label IDs creating missing ones (B17), then
  `POST /api/v1/repos/{owner}/{repo}/issues/{index}/labels` with `{"labels":[ids...]}`; op `add-labels`;
  error → `failed to add labels to pull request: %w`.
- **B16** `RemoveLabels`: map names to IDs WITHOUT creating (names unknown to the repository are
  skipped); for each ID `DELETE /api/v1/repos/{owner}/{repo}/issues/{index}/labels/{id}`; op
  `remove-labels`; 404 ignored; other error → `failed to remove label from pull request: %w`.
- **B17** Label resolution: list ALL repository labels (B18) into name→ID; for each requested name in
  order: known → its ID; unknown and creating → `POST /api/v1/repos/{owner}/{repo}/labels` with
  `name` and `color = scms.AutoCreatedLabelColor` (`"00254a"`), op `create-label`; on a 422 response
  re-list and use the existing ID if the name is now present; otherwise error
  `failed to create repository label "<name>": %w`. Created IDs are added to the map (no duplicate
  creates within one call).
- **B18** Repository label listing pages `GET /api/v1/repos/{owner}/{repo}/labels?page=N&limit=50`
  starting at page 1. Gitea's labels endpoint sends `X-Total-Count` but NO `Link` header, so the loop
  MUST stop when a page returns fewer than 50 labels (or when the SDK knows the last page,
  `resp.LastPage > 0 && page >= resp.LastPage`); otherwise request the next page. List errors →
  `failed to list repository labels: %w`. List calls are not recorded in metrics.

- **B19** `hasNextPullRequestPage(resp, count)`: `count == 0` → false; else when `resp` is non-nil and
  the SDK parsed any pagination from a `Link` header (`FirstPage`, `PrevPage`, `NextPage` or
  `LastPage` > 0) → `resp.NextPage > 0` (stays right on a server serving smaller pages than 50);
  otherwise (no `Link` header) → `count >= pullRequestPageSize`.

## Examples

- **EX1** 55 labels requested on a repository with none → 55 creates; a later `AddLabels` of
  `label-54` (on page 2 of the list) reuses the existing ID (repository still has 55 labels).
- **EX2** Merge after the source branch moved past `Spec.MergeSha` → server 409 → error containing
  `refused to merge pull request`; PR stays open.

- **EX3** `Set` for a `success` CommitStatus on repo `owner/repo`, sha `abc123`, name `ci`, against a
  server answering `POST /api/v1/repos/owner/repo/statuses/abc123` with 201
  `{"id":31,"status":"success","context":"ci"}` → returned `Status.Id == "31"`.

## Freedom

- Log messages; helper names; whether `checkOpenPR` is a function or method.
- SDK option struct construction details, as long as the JSON fields in B7–B18 are sent.
