---
specmd: 1
id: internal.scms.github
title: GitHub SCM provider (GitHub App auth, pull requests, check runs, labels)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/github
dir: internal/scms/github
implements:
  - internal/scms/github/commit_status.go
  - internal/scms/github/git_operations.go
  - internal/scms/github/pullrequest.go
  - internal/scms/github/utils.go
generated: []
tests:
  - internal/scms/github/git_operations_test.go
  - internal/scms/github/github_suite_test.go
  - internal/scms/github/pullrequest_findopen_test.go
  - internal/scms/github/pullrequest_labels_test.go
test_cmd: go test ./internal/scms/github/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for GitHub and GitHub Enterprise Server using a GitHub App. It resolves the
App's installation for a repository owner (with positive/negative caching and request coalescing),
builds `go-github` clients authenticated as that installation, and implements pull requests
(REST Pulls API), commit statuses (Checks API, not the legacy Statuses API) and PR labels (Issues
labels API). It also supplies git-over-HTTPS credentials and an authenticated `http.RoundTripper`
for arbitrary GitHub API calls. Constructed by the PullRequest/CommitStatus controllers,
[[internal.gitauth]] and [[internal.utils.httpauth]]; exercised end-to-end against
`test/scmserver` ([[test.scmserver]]).

## Concepts

- **App transport**: `ghinstallation.NewAppsTransport` — signs requests with an App JWT (RS256 from the
  private key). Used only for installation lookups.
- **Installation transport**: `*ghinstallation.Transport` from `ghinstallation.New` — exchanges the JWT
  for an installation access token (`POST {base}/app/installations/{id}/access_tokens`) and sends it.
  Used for all repository API calls and returned to callers for git and generic HTTP.
- **Enterprise**: `Spec.GitHub.Domain != ""`. Base URL `https://<domain>/api/v3`, upload URL
  `https://<domain>/api/uploads`. Without a domain, go-github defaults (`https://api.github.com/`).
- **owner / org**: the GitHub login that owns the repository (`GitRepository.Spec.GitHub.Owner`).
  GitHub logins are case-insensitive.

## API

```go
package github

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"golang.org/x/sync/singleflight"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// ---- auth / client construction (git_operations.go) ----

const (
	// githubAppPrivateKeySecretKey is the Secret data key holding the App's PEM private key.
	githubAppPrivateKeySecretKey = "githubAppPrivateKey"
	defaultInstallationHitCacheTTL  = 30 * time.Minute // see S2
	defaultInstallationMissCacheTTL = 1 * time.Minute  // see S2
	defaultFindInstallationTimeout  = time.Minute      // see B6
)

// Package-level vars (NOT consts) so tests can shorten them; tests assign them directly
// and restore them to the default* consts.
var (
	installationHitCacheTTL  = defaultInstallationHitCacheTTL
	installationMissCacheTTL = defaultInstallationMissCacheTTL
	findInstallationTimeout  = defaultFindInstallationTimeout
)

// GitAuthenticationProvider implements scms.GitOperationsProvider for GitHub (value receiver methods).
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	transport   *ghinstallation.Transport
}

// NewGithubGitAuthenticationProvider — see B12.
func NewGithubGitAuthenticationProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret, repoRef client.ObjectKey) (GitAuthenticationProvider, error)
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string // B13
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)                 // B14
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)                  // always "git"

// GetClient returns an installation-authenticated go-github client for org plus the installation
// transport used for git and generic HTTP (see B1–B9).
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*github.Client, *ghinstallation.Transport, error)

// resetInstallationCachesForTest clears installationCache and clientCache, resets
// findInstallationGroup to a zero singleflight.Group and restores the three TTL/timeout vars
// to their defaults. Called by tests in BeforeEach.
func resetInstallationCachesForTest()

// Internal helpers that the original declares (names free, listed for orientation; see Freedom):
type clientCacheKey struct {
	domain           string
	privKeyHash      [32]byte // sha256 of the private key bytes
	appID, installID int64
}
type clientCacheClients struct {
	itr *ghinstallation.Transport
	gh  *github.Client
}
var (
	clientCacheMu sync.Mutex
	clientCache   = make(map[clientCacheKey]clientCacheClients)
)
func newTransport(domain string, appID, installationID int64, privateKey []byte) (*github.Client, *ghinstallation.Transport, error)
func getInstallationClient(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, id int64) (*github.Client, *ghinstallation.Transport, error)
func getUrls(domain string) (enterprise bool, baseUrl, uploadUrl string)
type installationKey struct {
	domain string
	owner  string // lower-cased
	appID  int64
}
func newInstallationKey(scmProvider v1alpha1.GenericScmProvider, owner string) installationKey
func (k installationKey) flightKey() string // "<domain>/<appID>/<owner>"
type cachedInstallation struct {
	fetched time.Time
	id      int64 // 0 = app not installed on the account (a "miss")
}
var installationCache = make(map[installationKey]cachedInstallation)
var installationCacheMu sync.RWMutex
var findInstallationGroup singleflight.Group
func lookupCachedInstallationID(key installationKey, now time.Time) (int64, bool, error)
func storeInstallation(key installationKey, id int64)
func findInstallation(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, owner string) (int64, error)
func resolveInstallationID(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, org string) (int64, error)

// ---- utils.go ----

// ApplyHTTPAuth returns a RoundTripper authenticating as the App installation (see B11).
func ApplyHTTPAuth(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, gitRepo *v1alpha1.GitRepository) (http.RoundTripper, error)

// getRateLimitMetrics converts go-github's Rate to metrics.RateLimit
// {Limit: rate.Limit, Remaining: rate.Remaining, ResetRemaining: time.Until(rate.Reset.Time)}.
func getRateLimitMetrics(rate github.Rate) *metrics.RateLimit

// ---- pullrequest.go ----

// PullRequest implements scms.PullRequestProvider. Tests construct it directly as
// &PullRequest{client: c} (k8sClient nil), so these field names and types are normative.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGithubPullRequestProvider calls GetClient(ctx, scmProvider, secret, org) and returns its error unchanged.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error

// pullRequestStateOpen is the state GitHub reports for an open pull request.
const pullRequestStateOpen = "open"

// Internal FindOpen helpers (names free; see B19/B36):
// listOpenMatching pages through PullRequests.List for opts and returns the first PR match accepts.
func (pr *PullRequest) listOpenMatching(ctx context.Context, gitRepo *v1alpha1.GitRepository, opts *github.PullRequestListOptions, match func(*github.PullRequest) bool) (*github.PullRequest, bool, error)
// isSameRepositoryHead — B36.
func isSameRepositoryHead(candidate *github.PullRequest, source, fullName string) bool
// toFindOpenResult builds the FindOpenResult of a matched PR (zero result for nil).
func toFindOpenResult(candidate *github.PullRequest) scms.FindOpenResult

// ensureRepositoryLabels lists ALL repository labels (every page) and creates each name in
// labelNames that is missing (B26). Called directly by tests with a nil k8sClient.
func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error
// createRepositoryLabel — B27.
func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error
// repositoryHasLabel pages through repository labels and stops as soon as name is seen (B28).
// Called directly by tests.
func (pr *PullRequest) repositoryHasLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) (bool, error)
// eachRepositoryLabel — B25.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error

// ---- commit_status.go ----

// CommitStatus implements scms.CommitStatusProvider using the Checks API.
type CommitStatus struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

const (
	checkRunStatusQueued     = "queued"
	checkRunStatusInProgress = "in_progress"
	checkRunStatusCompleted  = "completed"
)

// NewGithubCommitStatusProvider: GetClient error is wrapped "failed to create GitHub client: %w".
func NewGithubCommitStatusProvider(ctx context.Context, k8sClient client.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret v1.Secret, org string) (*CommitStatus, error)
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error)

// Internal helpers (names free):
func (cs *CommitStatus) getGitRepository(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.GitRepository, error)
func buildCheckRunOutput(ctx context.Context, name, description string) *github.CheckRunOutput
func buildDetailsURL(url string) *string
func (cs *CommitStatus) createCheckRun(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error)
func (cs *CommitStatus) updateCheckRun(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error)
func (cs *CommitStatus) handleCheckRunResponse(ctx context.Context, operation metrics.SCMOperation, startTime time.Time, commitStatus *promoterv1alpha1.CommitStatus, gitRepo *promoterv1alpha1.GitRepository, checkRun *github.CheckRun, response *github.Response) (*promoterv1alpha1.CommitStatus, error)
func phaseToCheckRunStatus(phase promoterv1alpha1.CommitStatusPhase) string // B32
```

## Behavior

### Client construction and installation resolution (`GetClient`)

- **B1** `GetClient` MUST first build an App transport with
  `ghinstallation.NewAppsTransport(http.DefaultTransport, spec.GitHub.AppID, secret.Data["githubAppPrivateKey"])`.
  `http.DefaultTransport` MUST be read at call time (tests replace it in `BeforeSuite` with an
  `InsecureSkipVerify` transport to reach `httptest` TLS servers). Failure → error
  `failed to create GitHub installation transport: <err>` (wrapped).
- **B2** With a domain (enterprise), the App transport's `BaseURL` MUST be set to `https://<domain>/api/v3`
  and the lookup client created with `github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}), github.WithEnterpriseURLs(baseURL, uploadURL))`.
  Without a domain: `github.NewClient(github.WithHTTPClient(...))` with go-github's defaults.
- **B3** WHEN `spec.GitHub.InstallationID != 0` THEN GetClient MUST NOT perform any installation
  lookup and returns the installation client for that ID (B8).
- **B4** Otherwise it resolves the installation ID for `(domain, appID, lower(org))`:
  1. consult the cache (S2): a fresh hit returns the ID; a fresh miss returns the error
     `installation of app <appID> not found for org: <lower-cased org>` without any HTTP call;
  2. otherwise perform a lookup (B5) coalesced with concurrent callers for the same key (S3);
  3. after the lookup, consult the cache again with the same rules; if still nothing usable →
     `installation of app <appID> not found for org: <org>`.
- **B5** A lookup (`findInstallation`) runs under a context with timeout `findInstallationTimeout`
  (B6) and tries, in order, using the App-JWT client:
  1. `GET {base}/orgs/{owner}/installation` (`client.Apps.GetOrganizationInstallation`);
  2. only if step 1 answered **404**: `GET {base}/users/{owner}/installation` (`client.Apps.GetUserInstallation`).
  The first non-404 answer decides: an error (any non-2xx other than 404, transport error, timeout)
  → `failed to get installation of app <appID> for <owner>: <err>` (wrapped) and NOTHING is cached;
  success → the installation `id`. Both 404 → id 0 (app not installed). On success (including id 0)
  the result is stored in the cache with `fetched = time.Now()` (S2). It MUST NOT call
  `GET /app/installations` (listing all installations).
- **B6** `findInstallationTimeout` (default 1 minute) bounds one whole lookup including the user
  fallback. A timed-out lookup fails every caller waiting on it and caches nothing.
- **B7** Every installation lookup HTTP call MUST be recorded with
  `metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, op, statusCode, duration, nil)` where `op`
  is `metrics.GitHubSCMProviderOperationGetOrgInstallation` / `...GetUserInstallation` and `statusCode`
  is the response status or `500` when there is no response. The rate limit argument MUST be `nil`
  (the App JWT budget must not overwrite installation-token gauges).
- **B8** `getInstallationClient(scmProvider, secret, id)`: `id <= 0` → error
  `installation ID is required for scmProvider "<name>"`. Otherwise `newTransport(domain, appID, id, privateKey)`:
  returns the cached `(client, transport)` for key `(domain, sha256(privateKey), appID, id)` when present;
  else creates `ghinstallation.New(http.DefaultTransport, appID, id, privateKey)` (error →
  `create github app <appID> installation <id> transport: <err>`), and for enterprise sets
  `transport.BaseURL = https://<domain>/api/v3` and builds the client with `WithEnterpriseURLs`
  (as B2, but over the installation transport); caches and returns them. The installation token is
  therefore requested from `POST {base}/app/installations/{id}/access_tokens`.
- **B9** The returned transport is the installation transport whose `Token(ctx)` yields the
  installation token for the resolved ID (tests assert which installation ID the token was minted for).

### Git authentication, generic HTTP auth

- **B11** `ApplyHTTPAuth`: `org` is `gitRepo.Spec.GitHub.Owner` when `spec.GitHub.InstallationID == 0`,
  else `""`. Calls `GetClient`, returns its error unchanged; when a domain is set, sets the returned
  transport's `BaseURL` to `https://<domain>/api/v3`; returns the transport.
- **B12** `NewGithubGitAuthenticationProvider` fetches the GitRepository at `repoRef` via
  `utils.GetGitRepositoryFromObjectKey` (error → `failed to get GitRepository: %w`), calls
  `GetClient(ctx, scmProvider, *secret, gitRepo.Spec.GitHub.Owner)` (error →
  `failed to create GitHub client: %w`), sets the transport `BaseURL` for a domain, and returns a value
  holding the provider and transport.
- **B13** `GetGitHttpsRepoUrl`: with a domain `https://<domain>/<owner>/<name>.git`, else
  `https://github.com/<owner>/<name>.git` (owner/name from `Spec.GitHub` of the repository).
- **B14** `GetToken` returns `transport.Token(ctx)`; error →
  `failed to get GitHub token for provider "<scmProvider name>": <err>`. `GetUser` returns `"git"`.

### Pull requests

Every PR method resolves the GitRepository
`{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name}` with
`utils.GetGitRepositoryFromObjectKey` (error or nil → `failed to get GitRepository: %w`) and uses
`owner = gitRepo.Spec.GitHub.Owner`, `repo = gitRepo.Spec.GitHub.Name`. Methods that need a number
parse `Status.ID` with `strconv.Atoi` (error → `failed to convert PR number to int: %w`) before any
HTTP call; the relative order of the parse and the GitRepository lookup is free except where stated. Every HTTP call that produced a response is recorded with
`metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, <op>, resp.StatusCode, duration, getRateLimitMetrics(resp.Rate))`
— including failed responses (non-2xx); calls with no response are not recorded.

- **B15** `Create`: `POST /repos/{owner}/{repo}/pulls` (`PullRequests.Create`) with `title`, `head`
  (the bare head branch), `base`, `body=description`; op `create`. Error returned unwrapped. A nil PR
  or nil number → error `GitHub returned empty pull request response`. Returns the PR `number` as a
  decimal string.
- **B16** `Update`: `PATCH /repos/{owner}/{repo}/pulls/{number}` (`PullRequests.Edit`) with only
  `title` and `body`; op `update`; error → `failed to edit pull request: %w`.
- **B17** `Close`: `PATCH /repos/{owner}/{repo}/pulls/{number}` with only `state: "closed"`; op
  `close`; error returned unwrapped.
- **B18** `Merge`: `PUT /repos/{owner}/{repo}/pulls/{number}/merge` (`PullRequests.Merge`) with
  `commit_message = Spec.Commit.Message`, `merge_method = "merge"`, `sha = Spec.MergeSha`
  (`PullRequestOptions{MergeMethod: "merge", DontDefaultIfBlank: false, SHA: ...}`); op `merge`. Error
  returned unwrapped (so GitHub's message, e.g. `Required status check "x" is expected.` or a SHA
  mismatch, reaches the caller). Success → `MergeResult{CommitSHA: <response sha>}`.
- **B19** `FindOpen` never trusts GitHub's `head` filter on its own (`owner:branch` names the head
  by owner, so on a fork owned by its parent's owner GitHub resolves it to another repository of the
  fork network; a head without owner is ignored and returns every PR on the base). It runs up to two
  list walks, each verifying every candidate with `isSameRepositoryHead` (B36):
  1. **Narrow**: `GET /repos/{owner}/{repo}/pulls?base=<TargetBranch>&head=<owner>:<SourceBranch>&state=open&per_page=100`
     (`PullRequestListOptions{Base, Head: owner+":"+source, State: "open", ListOptions{PerPage: 100}}`).
     If a candidate verifies, return it and make NO further call (exactly one list call in the
     common case).
  2. **Scan**: only when nothing verified: the same without `head`
     (`?base=<TargetBranch>&state=open&per_page=100`), following pagination.
  Each walk requests the first page without a `page` parameter, then `page=response.NextPage` until
  `NextPage == 0` (go-github parses the `Link: rel="next"` header), stopping at the first verified
  candidate. Every list call with a response is recorded with op `list`; a list error (in either walk)
  → `failed to list pull requests: %w` (go-github's rate-limit error, raised without sending once
  `X-RateLimit-Remaining` hit 0, therefore surfaces as an error containing "rate limit"). The result
  for the matched PR: `Found=true`, `ID=strconv.Itoa(number)`, `CreationTime=created_at`,
  `SCMLabels` = names of its labels skipping nil labels and empty names (non-nil slice),
  `LabelsReported=true`. No verified candidate in either walk → zero `FindOpenResult` and nil error.
  `FindOpen` MUST NOT fall back to `Get`.
- **B36** `isSameRepositoryHead(candidate, source, fullName)` with `fullName = "<owner>/<name>"` from
  `gitRepo.Spec.GitHub`: false unless `head.ref == source`; false when `head.repo` is null (deleted
  fork); when both `head.repo.id` and `base.repo.id` are non-zero → `head.repo.id == base.repo.id`
  (IDs survive renames/transfers; a same-named fork with a different ID does NOT match); otherwise
  case-insensitive equality of `head.repo.full_name` and `fullName`.
- **B20** `Get`: parse ID first (error → `failed to convert PR number to int: %w`), then GitRepository,
  then `GET /repos/{owner}/{repo}/pulls/{number}`; op `get`. A 404 response → zero result, nil error.
  Other error → `failed to get pull request: %w`. Nil PR → zero result. Otherwise `Found=true` and:
  `merged==true` → `State=PullRequestMerged`, `MergedTargetSHA=merge_commit_sha`, `MergedAt=merged_at`
  (if present); else `state=="closed"` → `PullRequestClosed`; else (open) `base.repo.archived == true`
  → `PullRequestClosed` (an archived repository is read-only: the PR can be neither merged nor closed,
  so the controller finishes deletion without `Close`); else `PullRequestOpen` (also when the
  `archived` field is absent). A merged PR in an archived repository is still `PullRequestMerged`.
- **B21** `GetUrl`: GitRepository first, then parse ID (error →
  `failed to convert PR number to int when generating pull request url: %w`). Parse `client.BaseURL()`
  (error → `failed to parse GitHub base URL: %w`). Host `api.github.com` →
  `https://github.com/<owner>/<repo>/pull/<n>`; any other host → `https://<host>/<owner>/<repo>/pull/<n>`
  (host includes the port, if any).
- **B22** `AddLabels`: parse ID, GitRepository, then `ensureRepositoryLabels(ctx, gitRepo, labels)`
  (its error returned as is), then one `POST /repos/{owner}/{repo}/issues/{number}/labels` with the
  whole list (`Issues.AddLabelsToIssue`); op `add-labels`; error → `failed to add labels to pull request: %w`.
- **B23** `RemoveLabels`: parse ID, GitRepository; for each label in order one
  `DELETE /repos/{owner}/{repo}/issues/{number}/labels/{name}` (`Issues.RemoveLabelForIssue`); op
  `remove-labels`. A 404 for a label is ignored (continue). Other error →
  `failed to remove label "<name>" from pull request: %w` (stop).

### Repository labels

- **B25** `eachRepositoryLabel` pages `GET /repos/{owner}/{repo}/labels` (`Issues.ListLabels`) with
  `per_page=100`, starting with no `page` parameter (page 0 in `ListOptions`), then
  `page=response.NextPage` (go-github parses the `Link: <...>; rel="next"` header) until `NextPage == 0`.
  EVERY page's response — success or failure — MUST be recorded with op `list-labels`
  (`metrics.SCMOperationListLabels`), api `PullRequest`, the response status code and
  `getRateLimitMetrics(resp.Rate)`, BEFORE the error check. Error → `failed to list repository labels: %w`.
  `visit` is called for each label of a page in order; if it returns true, iteration stops and no
  further page is requested.
- **B26** `ensureRepositoryLabels` visits all pages collecting existing names (visit always returns
  false), then for each requested name not present calls `createRepositoryLabel` (errors returned
  as is) and treats it as present afterwards (duplicates in the input create once).
- **B27** `createRepositoryLabel`: `POST /repos/{owner}/{repo}/labels` (`Issues.CreateLabel`) with
  `name` and `color = scms.AutoCreatedLabelColor` (`"00254a"`); op `create-label`, recorded when a
  response exists. On a 422 response it MUST call `repositoryHasLabel`; if that errors, return that
  error; if the label exists, success. Otherwise → `failed to create repository label "<name>": %w`.
- **B28** `repositoryHasLabel` uses `eachRepositoryLabel` with a visitor that returns true on the
  first exact name match; returns `(found, err)`.

### Commit statuses (Checks API)

- **B30** `Set` decides between update and create:
  `transitionFromCompleted := Status.Phase != Spec.Phase && Status.Phase ∈ {success, failure}`.
  WHEN `Status.Sha == Spec.Sha && Status.Id != "" && !transitionFromCompleted` THEN update the existing
  check run (B34); otherwise create a new one (B33). (Completed check runs cannot be re-opened, and a
  success↔failure flip is shown as a new run.)
- **B31** Both paths resolve the GitRepository `{commitStatus.Namespace, Spec.RepositoryReference.Name}`
  (error → `failed to get GitRepository: %w`).
- **B32** Phase → check-run `status`: `success`/`failure` → `completed`; `pending` → `in_progress`;
  anything else → `queued`.
- **B33** Create: `POST /repos/{owner}/{repo}/check-runs` (`Checks.CreateCheckRun`) with
  `name = Spec.Name`, `head_sha = Spec.Sha`, `status` (B32), `details_url = Spec.Url` (omitted when
  empty), `output = {title: Spec.Name, summary: Spec.Description}` only when both are non-empty
  (else omitted). For `completed`: `conclusion = string(Spec.Phase)` (`success`/`failure`),
  `started_at = completed_at = now`. For `in_progress`: `started_at = now`. Error →
  `failed to create check run: %w`.
- **B34** Update: parse `Status.Id` as int64 (error → `failed to parse check run ID "<id>": %w`),
  `PATCH /repos/{owner}/{repo}/check-runs/{id}` (`Checks.UpdateCheckRun`) with `name`, `status`,
  `details_url` and `output` as in B33; for `completed` also `conclusion` and `completed_at = now`
  (no `started_at`). WHEN the error is a `*github.ErrorResponse` whose response status is 404 THEN fall
  back to Create (B33) (IDs written by the legacy Statuses API are not check-run IDs). Other error →
  `failed to update check run: %w`.
- **B35** On success (create or update): record `metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, <create|update>, resp.StatusCode, duration, getRateLimitMetrics(resp.Rate))`
  when a response exists; if the returned check run has an ID set
  `Status.Id = decimal(id)`, `Status.Phase = Spec.Phase`, `Status.Sha = Spec.Sha`. Return the same
  `*CommitStatus` pointer that was passed in.

## Errors

- **E1** Strings tests match by substring: `not found for org: <owner>` (B4, owner lower-cased when
  served from the cache), `failed to get installation` (B5). GitHub API errors from Create/Close/Merge
  are returned unwrapped so callers see go-github's message (including the HTTP status, e.g. `401`).

## State and Concurrency

- **S1** All caches are package-level and shared by every provider instance in the process.
- **S2** Installation cache: key `(domain, appID, lower(owner))` → `{fetched, id}`.
  A hit (`id != 0`) is served while `now - fetched < installationHitCacheTTL` (default 30 min).
  A miss (`id == 0`) is served (as the not-found error) while `now - fetched < installationMissCacheTTL`
  (default 1 min). Expired entries MUST NOT be deleted on read: they are only overwritten by a later
  successful lookup. Consequence (tested): after a hit expires, a failing refresh lookup returns an
  error but keeps the old entry, and if the TTL is then raised again the old ID is served without a
  new lookup. TTLs are read at lookup time from the package vars.
- **S3** Concurrent lookups for the same key MUST be coalesced with a `singleflight.Group` keyed by
  `"<domain>/<appID>/<lower(owner)>"`: N concurrent `GetClient` calls cause exactly one org lookup.
  The singleflight function stores the result in the cache; waiters then read the cache.
- **S4** Client cache: `(domain, sha256(privateKey), appID, installationID)` → `(client, transport)`,
  guarded by a mutex, never expires (the installation transport refreshes its own token).
- **S5** Different domains never share installation entries (key includes domain).

## Side Effects

- **X1** HTTP endpoints used (relative to `https://api.github.com` or `https://<domain>/api/v3`):
  `GET /orgs/{o}/installation`, `GET /users/{u}/installation` (App JWT);
  `POST /app/installations/{id}/access_tokens` (by ghinstallation);
  `POST|GET /repos/{o}/{r}/pulls`, `GET|PATCH /repos/{o}/{r}/pulls/{n}`, `PUT /repos/{o}/{r}/pulls/{n}/merge`,
  `GET|POST /repos/{o}/{r}/labels`, `POST /repos/{o}/{r}/issues/{n}/labels`,
  `DELETE /repos/{o}/{r}/issues/{n}/labels/{name}`, `POST /repos/{o}/{r}/check-runs`,
  `PATCH /repos/{o}/{r}/check-runs/{id}`.
- **X2** Metrics labels (via [[internal.metrics]]): api `PullRequest` / `CommitStatus` / `Provider`;
  operations `create`, `update`, `close`, `merge`, `list`, `get`, `add-labels`, `create-label`,
  `list-labels`, `remove-labels`, `get-org-installation`, `get-user-installation`. Rate-limit gauges
  (`scm_calls_rate_limit_limit`, `..._remaining`, `..._reset_remaining_seconds`) are fed from
  `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset` through `getRateLimitMetrics`
  for every repository call that returned a response.

## Examples

- **EX1** Labels pages: page 1 `["bug"]` with `Link rel="next"`, page 2 `["ship"]`, remaining 4999 then 4998.
  `ensureRepositoryLabels(ctx, repo, ["ship"])` → 2 list calls, no create; `scm_calls_total{operation="list-labels",response_code="200"}` +2;
  remaining gauge 4998; limit gauge 5000.
- **EX2** Same pages, page 1 `["ship"]`: `repositoryHasLabel(..., "ship")` → `true` after 1 list call.
- **EX3** Labels endpoint answers 503 with rate headers (remaining 10): `ensureRepositoryLabels` fails;
  `scm_calls_total{response_code="503"}` +1; remaining gauge 10.
- **EX4** Owner `some-user` (no org installation, user installation 3300): first `GetClient` → org 404,
  user 200 → token minted for installation 3300; second call → no lookups.
- **EX5** `Known-Org` then `known-org` → one org lookup total.

- **EX6** `FindOpen` for source `environment/development-next` → target `environment/development` on
  `acme/widgets` (no repository IDs in payloads):
  | Narrow (head-filtered) answer | Scan pages | Result | Calls |
  |---|---|---|---|
  | #5 head `acme/widgets`, ref = source | – | `"5"`, found | 1 (`head=acme:<source>`, `base`, `state=open`) |
  | #3 head `acme/widgets-parent` | p1: #7 `someone/widgets`; #8 `acme/widgets` ref `environment/staging-next`; #6 head repo null. p2: #9 `ACME/Widgets` | `"9"`, found | 1 narrow + 2 scan (each `base=<target>`, `state=open`) |
  | empty | #7 `someone/widgets`, #8 `acme/widgets-fork` | not found | |
  Base repo `acme/widgets-renamed` id 42: #7 `someone/widgets` id 99, #8 `acme/widgets-renamed` id 42 →
  `"8"`. Base `acme/widgets` id 42 with only #7 `acme/widgets` id 99 → not found.
- **EX7** `Get` of #7 (`GET /api/v3/repos/acme/widgets/pulls/7`): open + `base.repo.archived=true` →
  Closed; open + archived false or absent → Open; merged (`merge_commit_sha` `abc123`) + archived →
  Merged with `MergedTargetSHA="abc123"`. `Found=true` in all cases.

## Freedom

- Log messages and verbosity (the original logs rate-limit info at Info).
- Helper names and file split, as long as the identifiers tests use exist with the given shapes:
  `GetClient`, `resetInstallationCachesForTest`, `githubAppPrivateKeySecretKey`, the three TTL/timeout
  vars and their `default*` consts, `PullRequest{client,k8sClient}`, `ensureRepositoryLabels`,
  `repositoryHasLabel` (signatures as in API).
- Accepted limitation: page-number pagination is not a snapshot, so a scan over more than 100 open PRs
  on the target branch may miss a PR that shifts pages mid-scan.
- Whether `GetClient` builds the App transport/client before checking `InstallationID`.
- Whether metrics are recorded for failed check-run calls (the original records only on success).

## Notes

- `pullrequest_findopen_test.go` (package `github`) uses helpers defined in the held-out
  `pullrequest_labels_test.go`: `newLabelListPullRequest(serverURL string) *PullRequest` (builds
  `&PullRequest{client: github.NewClient(github.WithEnterpriseURLs(serverURL, serverURL))}`, so paths
  are under `/api/v3/`) and `labelListGitRepo(name, providerName string) *v1alpha1.GitRepository`
  (owner `acme`, name `widgets`, namespace `default`); it then sets `pr.k8sClient` to a fake client.

- The App-JWT lookup client is never cached; only installation clients are.
- `go-github` v93 is required (types `github.CreatePullRequest`, `CreateCheckRunOptions`,
  `UpdateCheckRunOptions`, `CreateIssueLabelRequest`, `ListOptions`, `ErrorResponse`, `Rate`).
