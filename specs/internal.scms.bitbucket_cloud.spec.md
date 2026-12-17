---
specmd: 1
id: internal.scms.bitbucket_cloud
title: Bitbucket Cloud SCM provider (pull requests, build statuses)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_cloud
dir: internal/scms/bitbucket_cloud
implements:
  - internal/scms/bitbucket_cloud/commit_status.go
  - internal/scms/bitbucket_cloud/git_operations.go
  - internal/scms/bitbucket_cloud/pullrequest.go
  - internal/scms/bitbucket_cloud/utils.go
generated: []
tests:
  - internal/scms/bitbucket_cloud/bitbucket_cloud_suite_test.go
  - internal/scms/bitbucket_cloud/domain_test.go
  - internal/scms/bitbucket_cloud/utils_test.go
test_cmd: go test ./internal/scms/bitbucket_cloud/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for Bitbucket Cloud with an OAuth bearer token (repository/workspace
access token), using `github.com/ktrysmt/go-bitbucket` v0.10. An optional domain override sends API
calls to `https://<domain>/2.0` and builds web/git links on that host (used by [[test.scmserver]]).
Bitbucket Cloud has no PR labels: label methods always fail. The SDK returns decoded JSON as
`map[string]any` and non-2xx responses as `*bitbucket.UnexpectedResponseStatusError`, which carries
the response `StatusCode` (and `Status` text).

## API

```go
package bitbucket_cloud

import (
	"context"
	"net/http"

	"github.com/ktrysmt/go-bitbucket"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// BitbucketBaseURL is the base URL for Bitbucket Cloud
const BitbucketBaseURL = "https://bitbucket.org"

// webBaseURL: "" → BitbucketBaseURL, else "https://" + domain. Called by tests.
func webBaseURL(domain string) string
// apiBaseURL: "https://" + domain + "/2.0".
func apiBaseURL(domain string) string
// domainFromScmProvider: spec.BitbucketCloud.Domain, or "" for a nil provider / nil BitbucketCloud.
func domainFromScmProvider(scmProvider v1alpha1.GenericScmProvider) string
// createCommitURL: "<webBaseURL(domain)>/<owner>/<name>/commits/<sha>". Called by tests.
func createCommitURL(domain string, repo *v1alpha1.GitRepository, sha string) string
// ApplyHTTPAuth sets "Authorization: Bearer <token>" (B3).
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error

// GetClient creates the SDK client (B1). Tests call client.Repositories.PullRequests.Get on it.
func GetClient(secret v1.Secret, domain string) (*bitbucket.Client, error)

// GitAuthenticationProvider implements scms.GitOperationsProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
	client      *bitbucket.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewBitbucketCloudGitAuthenticationProvider: GetClient(*secret, domainFromScmProvider(p)); error → "failed to create Bitbucket Cloud Client: %w".
func NewBitbucketCloudGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (*GitAuthenticationProvider, error)
func (bb GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string // B4
func (bb GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)          // secret.Data["token"]
func (GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)              // always "x-token-auth"

// PullRequest implements scms.PullRequestProvider.
type PullRequest struct {
	client    *bitbucket.Client
	k8sClient client.Client
	domain    string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewBitbucketCloudPullRequestProvider: GetClient(secret, domain) error returned unchanged.
func NewBitbucketCloudPullRequestProvider(k8sClient client.Client, secret v1.Secret, domain string) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, desc string, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error    // B19
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error // B19

// CommitStatus implements scms.CommitStatusProvider.
type CommitStatus struct {
	client    *bitbucket.Client
	k8sClient client.Client
	domain    string
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// maxKeyFieldLength is Bitbucket's limit for the build status key.
const maxKeyFieldLength = 40

// NewBitbucketCloudCommitStatusProvider: GetClient(secret, domain) error returned unchanged.
func NewBitbucketCloudCommitStatusProvider(k8sClient client.Client, secret v1.Secret, domain string) (*CommitStatus, error)
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error)

// Internal helpers (names free):
func parseErrorStatusCode(err error, defaultStatusCode int) int           // B5; called by tests (utils_test.go, package bitbucket_cloud)
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) string           // B6
func buildStateToPhase(buildState string) v1alpha1.CommitStatusPhase      // B6
func isFullGitCommitHash(s string) bool                                    // B17
func mergeCommitHash(payload any) string                                   // B14
func (pr *PullRequest) resolveCommitHash(ctx context.Context, repo *v1alpha1.GitRepository, hash string) (string, error) // B17
```

## Behavior

- **B1** `GetClient(secret, domain)`: `secret.Data["token"]` empty → error
  `secret "<secret.Name>" is missing required data key 'token'`. `domain == ""` →
  `bitbucket.NewOAuthbearerToken(token)` (API `https://api.bitbucket.org/2.0`); else
  `bitbucket.NewOAuthbearerTokenWithBaseUrlStr(token, "https://<domain>/2.0")`. SDK error →
  `failed to create Bitbucket client: %w`. Requests carry `Authorization: Bearer <token>` and go
  through `http.DefaultTransport` as it is at request time.
- **B3** `ApplyHTTPAuth`: empty token → error `non-empty token required in secret for Bitbucket Cloud SCM auth`;
  else `Authorization: Bearer <token>`.
- **B4** `GetGitHttpsRepoUrl` → `<webBaseURL(domainFromScmProvider(p))>/<owner>/<name>.git`
  (owner/name from `repo.Spec.BitbucketCloud`); `""` if `url.Parse` fails. A domain may include a port.
- **B5** `parseErrorStatusCode(err, def)`: nil → `def`; err is or wraps (found with `errors.As`) a
  `*bitbucket.UnexpectedResponseStatusError` with non-zero `StatusCode` → that `StatusCode`, whatever
  its value (e.g. 400, 403, 404, 422, 429, 502, 503); any other error, or a `StatusCode` of 0 → 500.
  It MUST NOT parse the message text. Used for metrics and to detect 404.
- **B6** Phase → state: success→`SUCCESSFUL`, pending→`INPROGRESS`, other→`FAILED`. State → phase:
  `SUCCESSFUL`→success, `INPROGRESS`→pending, other→failure.
- **B7** Error formatting for SDK errors in every method below: if the error is a
  `*bitbucket.UnexpectedResponseStatusError`, wrap `unexpectedErr.ErrorWithBody()` (so the response body
  is included), else wrap the error itself, both with the method's prefix.
- **B8** `CommitStatus.Set`: GitRepository `{Namespace, Spec.RepositoryReference.Name}` (error →
  `failed to get repo: %w`); URL = `Spec.Url` or, if empty, `createCommitURL(cs.domain, repo, sha)`;
  `Repositories.Commits.CreateCommitStatus` (`POST /repositories/{owner}/{slug}/commit/{sha}/statuses/build`)
  with `state`, `key = utils.TruncateString(Spec.Name, 40)`, `url`, `description`. Record
  `RecordSCMCall(ctx, repo, SCMAPICommitStatus, create, parseErrorStatusCode(err, 201), d, nil)` always.
  Error → `failed to create status: %w` (B7). Response must be a map (else
  `unexpected response type from Bitbucket API: <%T>`) with string `state` (else
  `state field missing or invalid type in Bitbucket API response`). Sets `Status.Phase` from the
  response state and `Status.Sha = Spec.Sha` (Status.Id untouched); returns the same pointer.

### Pull requests

All methods resolve the GitRepository `{obj.Namespace, Spec.RepositoryReference.Name}` (Create: error →
`failed to get GitRepository: %w`; others: `failed to get repo: %w`); `Owner/RepoSlug` =
`repo.Spec.BitbucketCloud.Owner/Name`; `ID` = `Status.ID` string as is. Every SDK call is recorded with
`RecordSCMCall(ctx, repo, SCMAPIPullRequest, <op>, parseErrorStatusCode(err, <success code>), d, nil)`.

- **B9** `Create`: `PullRequests.Create` (`POST /repositories/{o}/{r}/pullrequests`) with title,
  description, source branch `head`, destination branch `base`, `close_source_branch=false`; op
  `create` (201). Error → `failed to create pull request: %w`. Response map's `id` (a JSON number,
  `float64`) → decimal string; non-map → `unexpected response type from Bitbucket API: <%T>`;
  missing → `pull request ID not found in Bitbucket API response`; non-float →
  `pull request ID has unexpected type: <%T> (expected float64)`.
- **B10** `Update`: `PullRequests.Update` (`PUT .../pullrequests/{id}`) with title and description; op
  `update` (200); error → `failed to update pull request: %w`.
- **B11** `Close`: `PullRequests.Decline` (`POST .../pullrequests/{id}/decline`); op `close` (200);
  error → `failed to close pull request: %w`.
- **B12** `Merge`: `PullRequests.Merge` (`POST .../pullrequests/{id}/merge`) with
  `close_source_branch=false` and `message = Spec.Commit.Message`; NO expected head SHA is sent (Bitbucket
  Cloud has no SHA guard; a moved source branch is merged as is). Op `merge` (200). Error →
  `failed to merge request: %w` — including the case where Bitbucket answers `202 Accepted` with an
  empty body (async merge), which the SDK surfaces as a JSON decode error; the controller retries.
- **B13** On merge success: hash = `mergeCommitHash(result)`; empty → `MergeResult{}`; else resolve it
  (B17); a resolution error is only logged and yields `MergeResult{}`; success →
  `MergeResult{CommitSHA: fullHash}`.
- **B14** `mergeCommitHash(payload)`: `payload["merge_commit"]["hash"]` as string, or `""` when any level
  is missing or of the wrong type.
- **B15** `FindOpen`: `PullRequests.Gets` (`GET .../pullrequests?q=...`) with query
  `source.branch.name=<strconv.Quote(source)> AND destination.branch.name=<strconv.Quote(target)> AND state="OPEN"`;
  op `list` (200); error → `failed to list pull requests: %w`. Non-map → unexpected-type error; no
  `values` key or empty/non-array → zero result. First element: must be a map (else
  `unexpected PR format in response`); `id` float64 (missing → `PR ID not found in response`; wrong type
  → `PR ID has unexpected type: <%T>`); `created_on` string (missing → `created_on not found in response`;
  wrong type → `created_on has unexpected type: <%T>`) parsed with `time.RFC3339` (error →
  `failed to parse created_on timestamp: %w`). Result `Found=true`, `ID`, `CreationTime`;
  `LabelsReported=false`.
- **B16** `Get`: `PullRequests.Get` (`GET .../pullrequests/{id}`); op `get` (200). Error with parsed
  status 404 → zero result, nil error; other error → `failed to get pull request: %w`. `state`
  `MERGED` → Merged, and if `mergeCommitHash` is non-empty resolve it (B17; error →
  `failed to resolve merge commit hash "<hash>": %w`) into `MergedTargetSHA`; `DECLINED`/`SUPERSEDED` →
  Closed; anything else → Open. `Found=true`. `MergedAt` is not set.
- **B17** `resolveCommitHash`: a full hash (40 or 64 chars of `[0-9a-f]`, lowercase only) is returned
  as is without a call. Otherwise `Repositories.Commits.GetCommit` (`GET /repositories/{o}/{r}/commit/{hash}`);
  op `get` api PullRequest (200); 404 → `commit "<hash>" not found`; other error →
  `failed to get commit: %w`; non-map → `unexpected response type from Bitbucket commit API: <%T>`;
  the response `hash` must be a full hash, else `commit lookup returned non-full hash "<hash>"`.
  (Bitbucket returns abbreviated 12-char merge hashes.)
- **B18** `GetUrl` → `<webBaseURL(pr.domain)>/<owner>/<name>/pull-requests/<Status.ID>`.
- **B19** `AddLabels` and `RemoveLabels` MUST return the error
  `bitbucket cloud does not support pull request labels` without any call.

## Examples

- **EX1** domain `""` → web `https://bitbucket.org`, clone `https://bitbucket.org/acme/widgets.git`,
  commit `https://bitbucket.org/acme/widgets/commits/abc123`.
- **EX2** domain `bitbucket.example.com:8443` → `https://bitbucket.example.com:8443`,
  `https://bitbucket.example.com:8443/acme/widgets.git`,
  `https://bitbucket.example.com:8443/acme/widgets/commits/abc123`.
- **EX3** `NewBitbucketCloudPullRequestProvider(c, secret, "bitbucket.example.com").GetUrl(pr with ID "7")`
  → `https://bitbucket.example.com/acme/widgets/pull-requests/7`.
- **EX4** `GetClient(secret{token:"bb-token"}, "<host:port>")` then `PullRequests.Get(acme/widgets/7)` →
  request path `/2.0/repositories/acme/widgets/pullrequests/7`, header `Authorization: Bearer bb-token`.

## Freedom

- Log messages; helper names; how JSON maps are traversed.
