---
specmd: 1
id: internal.scms.bitbucket_datacenter
title: Bitbucket Data Center / Server SCM provider (hand-written REST client)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_datacenter
dir: internal/scms/bitbucket_datacenter
implements:
  - internal/scms/bitbucket_datacenter/commit_status.go
  - internal/scms/bitbucket_datacenter/git_operations.go
  - internal/scms/bitbucket_datacenter/pullrequest.go
  - internal/scms/bitbucket_datacenter/utils.go
generated: []
tests:
  - internal/scms/bitbucket_datacenter/bitbucket_datacenter_suite_test.go
  - internal/scms/bitbucket_datacenter/git_operations_test.go
  - internal/scms/bitbucket_datacenter/pullrequest_internal_test.go
test_cmd: go test ./internal/scms/bitbucket_datacenter/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for Bitbucket Data Center/Server with a small JSON-over-HTTP client of
its own (no SDK) against REST API 1.0. Authenticates with a personal/HTTP access token (Bearer) or
username/password (Basic). Pull requests use optimistic-locking `version`s, merges use the `no-ff`
strategy and are guarded client-side against a moved source branch, build statuses use the repository
builds resource so the Required Builds merge check sees them. No PR labels. Exercised by its unit
tests (an `httptest` server) and by [[test.scmserver]].

## API

```go
package bitbucket_datacenter

import (
	"context"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// Client is an HTTP client for the Bitbucket DataCenter/Server REST API. Tests build it as
// &Client{httpClient: server.Client(), baseURL: server.URL, authHeader: "Bearer token"};
// field names and types are normative.
type Client struct {
	httpClient *http.Client
	baseURL    string // "https://" + domain, no trailing slash
	authHeader string // full Authorization header value
}

// GetClient — B1.
func GetClient(domain string, secret corev1.Secret) (*Client, error)
// do sends one request and returns (status code, full body, error) — B2.
func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error)
// ApplyHTTPAuth — B3.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error

// phaseToBuildState: success→"SUCCESSFUL", pending→"INPROGRESS", other→"FAILED".
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) string

// Request/response JSON shapes (names free; JSON field names normative).
type pullRequestRefProject struct {
	Key string `json:"key"`
}
type pullRequestRefRepository struct {
	Project pullRequestRefProject `json:"project"`
	Slug    string                `json:"slug"`
}
type pullRequestRef struct {
	Repository pullRequestRefRepository `json:"repository"`
	ID         string                   `json:"id"` // "refs/heads/<branch>"
}
type pullRequestPayload struct {
	Version     *int           `json:"version,omitempty"` // nil on create, current version on update
	FromRef     pullRequestRef `json:"fromRef"`
	ToRef       pullRequestRef `json:"toRef"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Reviewers   []any          `json:"reviewers"` // always [] (not null)
	ID          int            `json:"id,omitempty"`
}
const mergeStrategyNoFastForward = "no-ff"
type mergeRequest struct {
	StrategyID string `json:"strategyId"`
	Message    string `json:"message,omitempty"`
}
func newPullRequestRef(branch, projectKey, repoSlug string) pullRequestRef

// GitAuthenticationProvider implements scms.GitOperationsProvider and scms.GitHTTPHeaderProvider.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *corev1.Secret
}

var (
	_ scms.GitOperationsProvider = &GitAuthenticationProvider{}
	_ scms.GitHTTPHeaderProvider = &GitAuthenticationProvider{}
)

func NewBitbucketDataCenterGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *corev1.Secret) (*GitAuthenticationProvider, error) // B4
func (g GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string        // B4
func (g GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)                 // B5
func (g GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)                  // B5
func (g GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) // B6

// CommitStatus implements scms.CommitStatusProvider.
type CommitStatus struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewBitbucketDataCenterCommitStatusProvider: GetClient(spec.BitbucketDataCenter.Domain, secret);
// error → "failed to create Bitbucket DataCenter client: %w".
func NewBitbucketDataCenterCommitStatusProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*CommitStatus, error)
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error)
type buildStatusRequest struct {
	State       string `json:"state"`
	Key         string `json:"key"`
	Parent      string `json:"parent"` // the key the Required Builds merge check matches
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
}
// createCommitURL: "<baseURL>/projects/<esc(project)>/repos/<esc(name)>/commits/<sha>".
func createCommitURL(baseURL string, repo *v1alpha1.GitRepository, sha string) string

// PullRequest implements scms.PullRequestProvider. Tests build &PullRequest{client: ..., k8sClient: ...}.
type PullRequest struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewBitbucketDataCenterPullRequestProvider: GetClient(spec.BitbucketDataCenter.Domain, secret);
// error → "failed to create Bitbucket DataCenter client: %w".
func NewBitbucketDataCenterPullRequestProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error    // B20
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error // B20

// maxPages bounds the pages read from paginated list endpoints. Tests use it (value 10).
const maxPages = 10

// Response shapes (names free; JSON field names normative).
type prResponseRef struct {
	Repository   pullRequestRefRepository `json:"repository"`
	DisplayID    string                   `json:"displayId"`
	LatestCommit string                   `json:"latestCommit"`
}
type prResponseLinks struct {
	Self []prResponseSelfLink `json:"self"`
}
type prResponseSelfLink struct {
	Href string `json:"href"`
}
type prResponse struct {
	Properties  prResponseProps `json:"properties"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	State       string          `json:"state"`
	FromRef     prResponseRef   `json:"fromRef"`
	ToRef       prResponseRef   `json:"toRef"`
	Links       prResponseLinks `json:"links"`
	CreatedDate int64           `json:"createdDate"` // ms since epoch
	ClosedDate  int64           `json:"closedDate"`  // ms since epoch
	ID          int             `json:"id"`
	Version     int             `json:"version"`
}
type prResponseProps struct {
	MergeCommit *prResponseMergeCommit `json:"mergeCommit,omitempty"`
}
type prResponseMergeCommit struct {
	ID string `json:"id"`
}
type prListResponse struct {
	Values        []prResponse `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}
type prActivitiesResponse struct {
	Values        []prActivity `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}
type prActivity struct {
	Commit *prResponseMergeCommit `json:"commit,omitempty"`
	Action string                 `json:"action"`
}
// prPath: "/rest/api/1.0/projects/<PathEscape(projectKey)>/repos/<PathEscape(repoSlug)>/pull-requests".
func prPath(projectKey, repoSlug string) string
func (pr *PullRequest) getPR(ctx context.Context, projectKey, repoSlug string, prID int) (int, *prResponse, error) // B10
func (pr *PullRequest) mergeCommitFromActivities(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (string, error) // B18
```

## Behavior

### Client and auth

- **B1** `GetClient(domain, secret)`: `token` non-empty → `authHeader = "Bearer <token>"`; else
  `username` and `password` both non-empty → `"Basic " + base64(username:password)`; else error
  `secret "<secret.Name>" must contain either 'token' or both 'username' and 'password'`. Returns
  `&Client{baseURL: "https://"+domain, httpClient: &http.Client{Timeout: 30 * time.Second}, authHeader}`
  (default transport, so the process CA pool applies).
- **B2** `do(ctx, method, path, body)`: URL = `baseURL + path` (path already includes any query string).
  A non-nil body is JSON-marshalled (error → `failed to marshal request body: %w`); a nil body sends no
  body. Headers: `Authorization: <authHeader>`, `Content-Type: application/json`,
  `Accept: application/json`. Transport error → `(0, nil, "request failed: %w")`. Reads and closes the
  whole body (read error → `(status, nil, "failed to read response body: %w")`). Non-2xx statuses are
  NOT errors here: returns `(status, body, nil)`.
- **B3** `ApplyHTTPAuth`: token → `Authorization: Bearer <token>`; username+password → Basic; else error
  `token or username/password required in secret for Bitbucket DataCenter SCM auth`.
- **B4** `NewBitbucketDataCenterGitAuthenticationProvider`: spec without `BitbucketDataCenter` → error
  `scmProvider "<name>" does not have BitbucketDataCenter configuration`. `GetGitHttpsRepoUrl` →
  `https://<domain>/scm/<repo.Spec.BitbucketDataCenter.Project>/<Name>.git` (`""` if unparsable).
- **B5** `GetToken`: token if present, else password, else error (same message as B1 with the secret
  name). `GetUser`: `"x-token-auth"` when a token is present (placeholder; git uses the header from B6),
  else the username, else the same error.
- **B6** `GetGitHTTPHeader`: no token → `("", "", nil)`; token →
  `("https://<domain>/", "Authorization: Bearer <token>", nil)`. (Bitbucket DC rejects a token in basic
  auth unless paired with its owner's user name.)

### Build status

- **B7** `CommitStatus.Set`: GitRepository `{Namespace, Spec.RepositoryReference.Name}` (error →
  `failed to get GitRepository: %w`); nil `Spec.BitbucketDataCenter` → error
  `GitRepository "<name>" does not have BitbucketDataCenter configuration`. URL = `Spec.Url` or
  `createCommitURL(client.baseURL, repo, sha)`. `POST /rest/api/1.0/projects/{esc project}/repos/{esc name}/commits/{esc sha}/builds`
  with `{"state": phaseToBuildState, "key": Spec.Name, "parent": Spec.Name, "name": Spec.Name, "url", "description"}`
  — the repository builds resource, NOT `/rest/build-status/1.0`, and `parent` MUST be set (the Required
  Builds merge check matches by parent key). Metrics `RecordSCMCall(ctx, repo, SCMAPICommitStatus, create, status|500, d, nil)`.
  Transport error → `failed to set build status: %w`; status not in {204, 201, 200} →
  `unexpected status code <n> when setting build status`. Success → `Status.Phase = Spec.Phase`,
  `Status.Sha = Spec.Sha` (no Id); returns the same pointer.

### Pull requests

All methods resolve the GitRepository `{obj.Namespace, Spec.RepositoryReference.Name}` (error →
`failed to get GitRepository: %w`); `projectKey = repo.Spec.BitbucketDataCenter.Project`,
`repoSlug = ...Name`. `Status.ID` is parsed with `strconv.Atoi` (error →
`failed to convert PR ID "<id>" to int: %w`); the lookup always comes first, then the ID parse, then
any HTTP call, so a lookup error wins over a bad ID. `GetUrl` does not parse the ID (it path-escapes
`Status.ID` as is), and `AddLabels`/`RemoveLabels` do no lookup. Metrics: `RecordSCMCall(ctx, repo, SCMAPIPullRequest, <op>, status (500 on transport error), d, nil)`.

- **B8** `Create`: `POST <prPath>` with `pullRequestPayload{Title, Description, FromRef: ref(head), ToRef: ref(base), Reviewers: []}`
  — the JSON MUST NOT contain a `version` key (and no `id`); refs are
  `{"id":"refs/heads/<branch>","repository":{"slug":repoSlug,"project":{"key":projectKey}}}`. Op `create`.
  Transport error → `failed to create pull request: %w`; status ≠ 201 →
  `unexpected status code <n> when creating pull request: <body>` (e.g. 409 with
  `DuplicatePullRequestException`). Returns the response `id` as decimal (parse error →
  `failed to parse create pull request response: %w`).
- **B9** `Update`: `getPR` first (error → `failed to get pull request <id> for update: %w`), then
  `PUT <prPath>/<id>` with `{id, version: current.version (sent even when 0), title, description, fromRef: ref(current.fromRef.displayId), toRef: ref(current.toRef.displayId), reviewers: []}`;
  op `update`; status ≠ 200 → `unexpected status code <n> when updating pull request: <body>`;
  transport error → `failed to update pull request: %w`.
- **B10** `getPR`: `GET <prPath>/<id>` (not recorded in metrics by itself); transport error →
  `(status, nil, "failed to get pull request: %w")`; status ≠ 200 →
  `(status, nil, "unexpected status code <n> when getting pull request: <body>")`; JSON error →
  `failed to parse pull request response: %w`; returns the status code in all cases.
- **B11** `Close`: `getPR` (error → `failed to get pull request <id> before declining: %w`); then
  `POST <prPath>/<id>/decline?version=<current.version>` with no body; op `close`; status ≠ 200 →
  `unexpected status code <n> when declining pull request: <body>`; transport error →
  `failed to decline pull request: %w`.
- **B12** `Merge`: `getPR` (error → `failed to get pull request <id> before merging: %w`). WHEN
  `current.fromRef.latestCommit` differs from `Spec.MergeSha` (case-insensitive) THEN return error
  `source branch head "<latest>" of pull request <id> does not match the expected merge SHA "<mergeSha>"`
  WITHOUT sending a merge request. Otherwise `POST <prPath>/<id>/merge?version=<current.version>` with
  body `{"strategyId":"no-ff","message":Spec.Commit.Message}` (`message` omitted when empty); op
  `merge`; transport error → `failed to send the merge request: %w`; status ≠ 200 →
  `unexpected status code <n> when merging pull request: <body>` (e.g. 409 bodies with
  `"conflicted":true` or `Not all required builds are successful yet`). Success: unmarshal the body as
  `prResponse`; a JSON error or missing `properties.mergeCommit.id` → `MergeResult{}`; else
  `MergeResult{CommitSHA: properties.mergeCommit.id}`.
- **B13** `FindOpen`: list `GET <prPath>?<query>` where the query is built with `url.Values` and
  `Encode()` (so values are escaped, e.g. `at=refs%2Fheads%2Fenv-next%26state%3DMERGED`):
  `state=OPEN`, `direction=OUTGOING`, `at=refs/heads/<SourceBranch>`, `limit=50`. The FIRST request MUST
  NOT carry a `start` parameter; each later request sets `start=<previous nextPageStart>`. At most
  `maxPages` (10) requests. Each page: op `list`; transport error → `failed to list pull requests: %w`;
  status ≠ 200 → `unexpected status code <n> when listing pull requests: <body>`; JSON error →
  `failed to parse pull request list response: %w`. A value matches when `fromRef.displayId == SourceBranch`,
  `toRef.displayId == TargetBranch`, and `toRef.repository.project.key` and `toRef.repository.slug`
  equal `projectKey`/`repoSlug` case-insensitively (PRs into forks are ignored). First match →
  `Found=true`, `ID=Itoa(id)`, `CreationTime=time.UnixMilli(createdDate)`, `LabelsReported=false`.
  `isLastPage` without a match → zero result. After `maxPages` pages without a last page → error
  `no matching open pull request in the first 10 pages of <prPath>`.
- **B14** `Get`: `getPR`, recorded with op `get` and its status (500 if 0 on error). Status 404 → zero
  result, nil error; other error returned as is. `state`: `MERGED` → Merged, `MergedAt =
  UnixMilli(closedDate)` when > 0, `MergedTargetSHA = properties.mergeCommit.id` when present, else
  from `mergeCommitFromActivities` (error returned); `DECLINED`/`SUPERSEDED` → Closed; else Open.
  `Found=true`.
- **B18** `mergeCommitFromActivities`: pages `GET <prPath>/<id>/activities?start=<s>&limit=50`
  starting with `start=0` (explicit), up to `maxPages`; each recorded with op `get`; transport error →
  `failed to list pull request activities: %w`; status ≠ 200 →
  `unexpected status code <n> when listing pull request activities: <body>`; JSON error →
  `failed to parse pull request activities response: %w`. Returns the `commit.id` of the first activity
  with `action == "MERGED"` and a non-nil commit; `isLastPage` or page limit without one → `""`, nil.
  (Bitbucket DC omits `properties.mergeCommit` for squash merges.)
- **B19** `GetUrl` → `<baseURL>/projects/<PathEscape(project)>/repos/<PathEscape(name)>/pull-requests/<PathEscape(Status.ID)>`.
- **B20** `AddLabels`/`RemoveLabels` MUST return error `bitbucket datacenter does not support pull request labels`.

## Examples

- **EX1** `GetUrl` with repo name `../other`, project `PROJ`, id `1` → `<baseURL>/projects/PROJ/repos/..%2Fother/pull-requests/1`.
- **EX2** Merge with `fromRef.latestCommit = 2222…` and `MergeSha = 1111…` → error containing
  `does not match the expected merge SHA`; only the GET was sent.
- **EX3** Get of `{"state":"MERGED","closedDate":1791237666432,"properties":null}` with activities page
  `start=0` → `[APPROVED]`, `nextPageStart=1`; page `start=1` → `[MERGED commit faff7dec…, OPENED]` →
  `MergedTargetSHA = faff7dec56951c180943ac6861860e51a98eb313`.

## Freedom

- Log messages; type and helper names other than those in the API marked as used by tests
  (`Client` and its three fields, `PullRequest` fields, `maxPages`).
