---
specmd: 1
id: internal.scms.azuredevops
title: Azure DevOps SCM provider (PAT or workload identity, pull requests, statuses, labels)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops
dir: internal/scms/azuredevops
implements:
  - internal/scms/azuredevops/commit_status.go
  - internal/scms/azuredevops/git_operations.go
  - internal/scms/azuredevops/pullrequest.go
  - internal/scms/azuredevops/utils.go
  - internal/scms/azuredevops/workload_identity.go
generated: []
tests:
  - internal/scms/azuredevops/azuredevops_suite_test.go
  - internal/scms/azuredevops/commit_status_test.go
  - internal/scms/azuredevops/export_test.go
  - internal/scms/azuredevops/git_operations_test.go
  - internal/scms/azuredevops/pullrequest_merge_test.go
  - internal/scms/azuredevops/pullrequest_test.go
  - internal/scms/azuredevops/utils_test.go
  - internal/scms/azuredevops/workload_identity_test.go
test_cmd: go test ./internal/scms/azuredevops/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.settings
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for Azure DevOps Services / Server using
`github.com/microsoft/azure-devops-go-api/azuredevops/v7` (and its `git` and `core` subpackages).
Authenticates with a Personal Access Token from a Secret, or — for a `ClusterScmProvider` whose
`spec.azureDevOps.workloadIdentity` is set — with a Microsoft Entra ID token obtained through Azure
workload identity (`azidentity`). Commit statuses are also mirrored, best effort, onto the pull
request iteration whose source commit is the status SHA, because Azure DevOps status policies only
read pull request statuses. Exercised by its unit tests and by [[test.scmserver]].

## Concepts

- **WI config**: `scmProvider.GetSpec().AzureDevOps.WorkloadIdentity` (`*v1alpha1.AzureWorkloadIdentity`
  with `ClientID`, `TenantID`); always nil for a namespaced `ScmProvider`.
- **Organization URL**: `https://<spec.AzureDevOps.Domain>/<spec.AzureDevOps.Organization>` when a
  domain is set, else `https://dev.azure.com/<Organization>`.

## API

```go
package azuredevops

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/git"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// ---- utils.go ----

// azureDevOpsHTTPStatusCode returns (*wrapped.StatusCode, true) when err is (or wraps) an
// azuredevops.WrappedError — as a pointer *WrappedError OR as a value WrappedError — whose
// StatusCode is non-nil; (0, false) otherwise, including for nil.
func azureDevOpsHTTPStatusCode(err error) (int, bool)
// isAzureDevOpsNotFound reports azureDevOpsHTTPStatusCode(err) == (404, true).
func isAzureDevOpsNotFound(err error) bool
// ApplyHTTPAuth — see B6.
func ApplyHTTPAuth(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, req *http.Request) error

// ---- workload_identity.go ----

// azureDevOpsScope is the Entra ID scope of the Azure DevOps resource.
const azureDevOpsScope = "499b84ac-1321-427f-aa17-267ca6975798/.default"
var (
	workloadIdentityCredentials   = map[string]azcore.TokenCredential{} // key "<tenantID>/<clientID>"
	workloadIdentityCredentialsMu sync.Mutex
)
// workloadIdentityTokenFunc is THE indirection every workload-identity token request MUST go
// through (GetToken, GetGitHTTPHeader, GetClient, ApplyHTTPAuth). Tests replace it.
var workloadIdentityTokenFunc = getWorkloadIdentityToken
func getWorkloadIdentityToken(ctx context.Context, wi *v1alpha1.AzureWorkloadIdentity) (string, error) // B3
func workloadIdentityCredential(wi *v1alpha1.AzureWorkloadIdentity) (azcore.TokenCredential, error)  // B3

// ---- git_operations.go ----

// azureDevOpsTokenSecretKey is the Secret data key holding the PAT.
const azureDevOpsTokenSecretKey = "token"

var _ scms.GitHTTPHeaderProvider = GitAuthenticationProvider{}

// GitAuthenticationProvider implements scms.GitOperationsProvider and scms.GitHTTPHeaderProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider      v1alpha1.GenericScmProvider
	workloadIdentity *v1alpha1.AzureWorkloadIdentity
	token            string
	authType         AuthType
}

// AuthType represents the authentication method.
type AuthType int

const (
	// AuthTypePAT indicates Personal Access Token authentication
	AuthTypePAT AuthType = iota
	// AuthTypeWorkloadIdentity indicates Azure workload identity authentication
	AuthTypeWorkloadIdentity
)

// NewAzdoGitAuthenticationProvider never fails (B4).
func NewAzdoGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (GitAuthenticationProvider, error)
// workloadIdentityConfig returns spec.AzureDevOps.WorkloadIdentity, or nil when AzureDevOps is nil.
func workloadIdentityConfig(scmProvider v1alpha1.GenericScmProvider) *v1alpha1.AzureWorkloadIdentity
func (azdo GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string // B5
func (azdo GitAuthenticationProvider) GetToken(ctx context.Context) (string, error)                    // B4
func (azdo GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error)   // B4
func (azdo GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)                     // always "git"
// GetClient returns a connection to the organization URL (org argument is ignored) — B2.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*azuredevops.Connection, *GitAuthenticationProvider, error)
func createPATConnection(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, organizationUrl string) (*azuredevops.Connection, GitAuthenticationProvider, error)
func createWorkloadIdentityConnection(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, wi *v1alpha1.AzureWorkloadIdentity, organizationUrl string) (*azuredevops.Connection, GitAuthenticationProvider, error)

// ---- commit_status.go ----

const azureDevopsDomain = "dev.azure.com"
// pullRequestStatusTimeout bounds best-effort PR status mirroring (B12).
const pullRequestStatusTimeout = 30 * time.Second

// azdoGitClient is the subset of git.Client used for statuses. *git.Client (from git.NewClient)
// satisfies it; tests implement it with a fake.
type azdoGitClient interface {
	CreateCommitStatus(context.Context, git.CreateCommitStatusArgs) (*git.GitStatus, error)
	CreatePullRequestStatus(context.Context, git.CreatePullRequestStatusArgs) (*git.GitPullRequestStatus, error)
	GetPullRequests(context.Context, git.GetPullRequestsArgs) (*[]git.GitPullRequest, error)
	GetPullRequestIterations(context.Context, git.GetPullRequestIterationsArgs) (*[]git.GitPullRequestIteration, error)
}

// CommitStatus implements scms.CommitStatusProvider (value receivers). Tests call
// CommitStatus{}.setPullRequestStatusBestEffort with all fields zero.
type CommitStatus struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewAzureDevopsCommitStatusProvider: GetClient(ctx, ...) error returned unchanged.
func NewAzureDevopsCommitStatusProvider(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*CommitStatus, error)
func (cs CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error)
// setPullRequestStatusBestEffort never returns an error and never panics on SCM errors (B12).
func (cs CommitStatus) setPullRequestStatusBestEffort(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus)

// Internal helpers (names free):
func (cs CommitStatus) openPullRequestIDs(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository) ([]int, error)
func (cs CommitStatus) iterationIDForSHA(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, prID int, sha string) (int, error)
func (cs CommitStatus) createPullRequestStatus(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus, prID int, iterationID int) error
func iterationIDMatchingSHA(iterations []git.GitPullRequestIteration, sha string) int
func mapPhaseToAzureDevOpsState(phase v1alpha1.CommitStatusPhase) git.GitStatusState
func mapAzureDevOpsStateToPhase(state git.GitStatusState) v1alpha1.CommitStatusPhase
func createCommitURL(repo *v1alpha1.GitRepository, org string, sha string) string

// ---- pullrequest.go ----

const (
	// completionTimeout bounds how long Merge waits for Azure DevOps to complete a pull request.
	completionTimeout      = 30 * time.Second
	completionPollInterval = time.Second
)

// azdoPullRequestGetter is the Azure DevOps git API surface used to wait for a pull request to
// complete. git.Client (from git.NewClient) satisfies it; tests implement it with a fake.
type azdoPullRequestGetter interface {
	GetPullRequestById(context.Context, git.GetPullRequestByIdArgs) (*git.GitPullRequest, error)
}

// waitForCompletion — B27. Called by tests through export_test.go (WaitForCompletion).
func waitForCompletion(ctx context.Context, gitClient azdoPullRequestGetter, gitRepo *v1alpha1.GitRepository, prID int, timeout, interval time.Duration) (string, error)

// PullRequest implements scms.PullRequestProvider. pullrequest_test.go builds
// &PullRequest{k8sClient: c, settingsMgr: m} (client nil) — field names/types normative.
type PullRequest struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewAzdoPullRequestProvider: GetClient(context.Background(), scmProvider, secret, org); error unchanged.
func NewAzdoPullRequestProvider(k8sClient client.Client, settingsMgr *settings.Manager, secret v1.Secret, scmProvider v1alpha1.GenericScmProvider, org string) (*PullRequest, error)
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error)
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error)
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error)
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error)
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error)
// generatePullRequestUrl — B24. Called directly by tests.
func (pr *PullRequest) generatePullRequestUrl(ctx context.Context, prObj v1alpha1.PullRequest, prId int) (string, error)
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error
func mapAzureDevOpsPRStatusToState(status git.PullRequestStatus) v1alpha1.PullRequestState // B21
func ensureRefsFormat(branchName string) string                                            // B15
func getFormattedRefs(head, base string) (string, string, error)                           // B16
```

## Behavior

### Authentication

- **B1** `azureDevOpsHTTPStatusCode`/`isAzureDevOpsNotFound` exactly as in the API comments; both
  pointer and value `azuredevops.WrappedError` (found with `errors.As`) MUST be recognized.
- **B2** `GetClient` ignores `org` and uses the organization URL (Concepts).
  - WI config present: token = `workloadIdentityTokenFunc(ctx, wi)` (error returned unchanged);
    connection = `azuredevops.NewAnonymousConnection(orgURL)` with
    `AuthorizationString = "Bearer " + token`; returned provider has `authType=AuthTypeWorkloadIdentity`.
  - Otherwise: `secret.Data["token"]` empty → error `azure DevOps token not found in secret`; connection =
    `azuredevops.NewPatConnection(orgURL, token)` (its `AuthorizationString` is
    `"Basic " + base64(":" + token)`); the token func MUST NOT be called.
  `connection.BaseUrl` MUST equal the organization URL, e.g. `https://dev.azure.com/myorg`, as the SDK
  constructors normalize it: lower-cased with trailing `/` trimmed (so `MyOrg` becomes `myorg`). Use the
  SDK constructors; do not build `Connection` by hand.
- **B3** `getWorkloadIdentityToken`: get (or create and cache under `"<TenantID>/<ClientID>"`) an
  `azidentity.NewWorkloadIdentityCredential(&WorkloadIdentityCredentialOptions{ClientID, TenantID})`
  (error → `failed to create Azure workload identity credential: %w`), then
  `cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{azureDevOpsScope}})` (error →
  `failed to get Azure DevOps access token using workload identity: %w`); return `token.Token`.
- **B4** `NewAzdoGitAuthenticationProvider` never returns an error and never calls the token func.
  With WI config: `authType=AuthTypeWorkloadIdentity`, `workloadIdentity=wi` (secret ignored, may be
  empty). Otherwise `authType=AuthTypePAT`, `token=secret.Data["token"]`.
  `GetToken`: WI → `workloadIdentityTokenFunc(ctx, wi)` returned unchanged (value and error); PAT →
  the token, or error `azure DevOps Personal Access Token is empty - please check your secret configuration`
  when empty. `GetGitHTTPHeader`: PAT → `("", "", nil)`; WI → token from the func (error returned) and
  `("https://<domain>/", "Authorization: Bearer <token>", nil)` where domain is
  `spec.AzureDevOps.Domain` or `dev.azure.com`. `GetUser` → `"git"`.
- **B5** `GetGitHttpsRepoUrl`: domain set → `https://<domain>/<org>/<project>/_git/<name>`; else
  `https://dev.azure.com/<org>/<project>/_git/<name>` (org from the SCM provider spec,
  project/name from `repo.Spec.AzureDevOps`; no `.git` suffix).
- **B6** `ApplyHTTPAuth`: WI → `Authorization: Bearer <token>` (token func error returned); PAT →
  empty token → error `non-empty token required in secret for Azure DevOps SCM auth`, else
  `Authorization: Basic base64(":" + token)`.

### Commit statuses

- **B8** Phase → state: pending→`pending`, success→`succeeded`, failure→`failed`, other→`pending`.
  State → phase: `pending`→pending, `succeeded`→success, `failed`/`error`→failure, other→pending.
  Genre is always `"promoter"`.
- **B9** `Set`: resolve the GitRepository `{commitStatus.Namespace, Spec.RepositoryReference.Name}` (error
  → `failed to get GitRepository: %w`); resolve the SCM provider with
  `utils.GetScmProviderFromGitRepository(ctx, cs.k8sClient, cs.settingsMgr, gitRepo, commitStatus)`
  (error → `failed to get SCM provider: %w`); `git.NewClient(ctx, cs.client)` (error →
  `failed to create Git client: %w`).
- **B10** WHEN `Spec.Url == ""` THEN `Set` MUST write
  `https://dev.azure.com/<org>/<project>/_git/<repoName>/commit/<sha>` into `commitStatus.Spec.Url`
  (always `dev.azure.com`, even with a custom domain) before sending.
- **B11** `CreateCommitStatus` (`POST {org}/{project}/_apis/git/repositories/{repoName}/commits/{sha}/statuses`)
  with `context{name: Spec.Name, genre: "promoter"}`, `state`, `description`, `targetUrl`.
  Metrics: `RecordSCMCall(ctx, gitRepo, SCMAPICommitStatus, create, 201 | 500-on-error, d, nil)`.
  Error → `failed to create commit status: %w`. Success (`id`, `state` and `context` of the response are
  dereferenced without nil checks) → `Status.Id = Itoa(created.id)`,
  `Status.Phase = map(created.state)`, `Status.Sha = Spec.Sha`; then call
  `setPullRequestStatusBestEffort` with a context bounded by `pullRequestStatusTimeout` (30s); return the
  same pointer regardless of the mirroring outcome.
- **B12** `setPullRequestStatusBestEffort(ctx, gitClient, gitRepo, cs)` (all failures only logged):
  1. `GetPullRequests` with `RepositoryId=repo.Spec.AzureDevOps.Name`, `Project=...Project`,
     `SearchCriteria{Status: active}` (no branch filter). Error → return immediately (no iteration calls).
     PRs with nil `PullRequestId` are skipped.
  2. For each PR, in list order: `GetPullRequestIterations{RepositoryId, PullRequestId, Project}`;
     error → skip this PR. Pick the HIGHEST iteration `Id` among iterations whose
     `SourceRefCommit.CommitId` equals `Spec.Sha` case-insensitively (iterations with nil id/commit are
     ignored). It MUST match iterations, NOT `LastMergeSourceCommit` (which lags after a push). None → skip.
  3. `CreatePullRequestStatus{Status: {Context{Name: Spec.Name, Genre: "promoter"}, State: map(Spec.Phase),
     Description, TargetUrl: Spec.Url, IterationId: <id>}, RepositoryId, PullRequestId, Project}`; an
     error or a response without `Id` is logged and ignored.
  Metrics per call: PR list and iterations → api `PullRequest` op `list`; PR status → api
  `CommitStatus` op `create`; status code from `azureDevOpsHTTPStatusCode(err)` when available, else
  500 on error, else 200 (list) / 201 (create). `cs` fields may be zero (tests).

### Pull requests

All methods resolve the GitRepository `{obj.Namespace, Spec.RepositoryReference.Name}` (error →
`failed to get GitRepository: %w`) and create `git.NewClient(ctx, pr.client)` (error →
`failed to create Git client: %w`). `RepositoryId = repo.Spec.AzureDevOps.Name`,
`Project = repo.Spec.AzureDevOps.Project`. `Status.ID` is parsed with `strconv.Atoi` (error →
`failed to convert PR ID to int: %w`). Metrics use api `PullRequest`, the success code noted, and 500
for any error unless stated.
Step order: `Update`, `Close`, `Merge`, `Get` do GitRepository lookup → ID parse → `git.NewClient`;
`AddLabels`/`RemoveLabels` parse the ID first (B25/B26); `Create` does title check → lookup →
`git.NewClient` → refs check (B16) → create. `FindOpen` uses the first list entry as is: a nil
`pullRequestId`, `status` or `creationDate` on it is dereferenced (panic), it is not skipped and no
error is returned; likewise `Create` dereferences the returned `pullRequestId`. A rewrite MAY return an
error instead of panicking, but MUST NOT skip to a later entry.

- **B15** `ensureRefsFormat`: `""` → `""`; already starts with `refs/` → unchanged; else
  `refs/heads/<name>`.
- **B16** `getFormattedRefs(head, base)`: format both; either empty → error
  `source and target branches are required for pull request creation`.
- **B17** `Create`: empty `title` → error `title is required for pull request creation` (before any
  lookup). Refs error → `failed to validate branch reference: %w`. `CreatePullRequest` with `title`,
  `description`, `sourceRefName`, `targetRefName`; metrics op `create` 201; error →
  `failed to create pull request: %w`; returns `Itoa(pullRequestId)`.
- **B18** `Update`: `UpdatePullRequest` (`PATCH .../pullRequests/{id}`) with `title`, `description`;
  op `update` 200; error → `failed to update pull request: %w`.
- **B19** `Close`: `UpdatePullRequest` with `status: abandoned`; op `close`; error →
  `failed to close pull request: %w`.
- **B20** `Merge`: `UpdatePullRequest` with `status: completed`,
  `completionOptions{mergeCommitMessage: Spec.Commit.Message, deleteSourceBranch: false}`,
  `lastMergeSourceCommit{commitId: Spec.MergeSha}` (Azure DevOps rejects with 409 "source branch has
  been updated" when the head moved); op `merge` (200 / 500); error → `failed to complete pull request: %w`
  (the server message, e.g. `merge conflicts`, `required policies are not met`, stays in the chain).
  On success it then waits for the completion to land:
  `waitForCompletion(ctx, gitClient, gitRepo, prId, completionTimeout, completionPollInterval)`
  (30s, 1s). Its error is returned unchanged (with `MergeResult{}`), so the controller retries and
  requests completion again (Azure DevOps completes asynchronously and silently drops a completion
  request that arrives before the merge preview is ready). Success → `MergeResult{CommitSHA: <sha>}`.
- **B27** `waitForCompletion(ctx, getter, gitRepo, prID, timeout, interval)` polls
  `getter.GetPullRequestById{PullRequestId: prID, Project: repo.Spec.AzureDevOps.Project}` every
  `interval` until `timeout`, with the FIRST poll immediate (`wait.PollUntilContextTimeout(ctx,
  interval, timeout, true, ...)`). Per poll, in this order:
  1. metrics: op `get` api `PullRequest`, 200 / 500 on error, recorded only while `ctx.Err() == nil`
     (a request cut off by the end of the wait is not an SCM failure);
  2. error → stop with `failed to get pull request <prID> after requesting completion: %w`;
  3. nil response or nil `status` → keep polling (the response is not remembered);
  4. remember the response as the last one; status `completed` → done; `abandoned` → stop with
     `pull request <prID> was abandoned while waiting for it to complete`;
  5. otherwise, a non-empty `mergeFailureMessage` → stop at once with
     `pull request <prID> could not be completed: <message>`; else keep polling.
  Timeout (wait interrupted while the caller's `ctx` is still live) → error
  `pull request <prID> was not completed within <timeout> of the completion request (mergeStatus %q)`
  where `<timeout>` is `time.Duration.String()` (e.g. `200ms`) and the quoted value is the last
  remembered response's `mergeStatus` (empty when none). Any other wait error (e.g. caller context
  cancelled) is returned as is. On completion returns `lastMergeCommit.commitId` of the last response,
  or `""` when absent.
- **B21** PR status → state: `active`→Open, `completed`→Merged, `abandoned`→Closed, other→Open.
- **B22** `FindOpen`: `GetPullRequests` with `SearchCriteria{Status: active, SourceRefName: refs(source),
  TargetRefName: refs(target)}`; op `list` 200; error → `failed to search pull requests: %w`. If at least
  one: take the first, call `generatePullRequestUrl` for its ID (error →
  `failed to generate pull request URL: %w`; this needs the SCM provider object to resolve), return
  `Found=true`, `ID=Itoa(id)`, `CreationTime=creationDate`, `LabelsReported=false` (list responses carry
  no labels). None → zero result. An active PR whose completion is queued is still reported as found.
- **B23** `Get`: `GetPullRequestById{PullRequestId, Project}` (no repository id); 404 (per
  `isAzureDevOpsNotFound`) → record 404 and return zero result, nil error; other error → record 500,
  `failed to get pull request: %w`; nil → zero result. Otherwise `Found=true`, `State` per B21;
  `MergedTargetSHA = lastMergeCommit.commitId` only when merged; `MergedAt = closedDate` whenever present.
- **B24** `GetUrl`: parse ID (error → `failed to convert PR ID to int when generating pull request url: %w`),
  then `generatePullRequestUrl`. `generatePullRequestUrl(ctx, prObj, id)`: resolve the GitRepository,
  then ONLY the SCM provider spec via
  `utils.GetScmProviderFromGitRepository(ctx, pr.k8sClient, pr.settingsMgr, gitRepo, &prObj)` (error →
  `failed to get SCM provider: %w`; it MUST NOT require the provider's Secret, which for a
  ClusterScmProvider lives in the controller namespace). Domain set →
  `https://<domain>/<org>/<project>/_git/<name>/pullrequest/<id>`, else
  `https://dev.azure.com/<org>/<project>/_git/<name>/pullrequest/<id>`.
- **B25** `AddLabels`: parse ID first; then for each name `CreatePullRequestLabel{Label: {name},
  PullRequestId, Project, RepositoryId}` (Azure DevOps creates the tag if needed); op `add-labels`
  with status from the error or 200 / 500; error → `failed to add label "<name>" to pull request: %w`.
- **B26** `RemoveLabels`: parse ID first; per name `DeletePullRequestLabels{LabelIdOrName: name, ...}`;
  op `remove-labels`; 404 ignored; other error → `failed to remove label "<name>" from pull request: %w`.

## State and Concurrency

- **S1** Workload identity credentials are cached process-wide per `"<tenant>/<client>"` under a mutex
  so their internal token caches survive across reconciles.

## Examples

- **EX1** `generatePullRequestUrl` with org `myorg`, project `myproject`, repo `myrepo`, id 123, no domain
  → `https://dev.azure.com/myorg/myproject/_git/myrepo/pullrequest/123`; with domain
  `devops.example.com`, id 456 → `https://devops.example.com/myorg/myproject/_git/myrepo/pullrequest/456`.
  Same result when the GitRepository references a `ClusterScmProvider` (ControllerConfiguration with
  ClusterScmProvider mode Enabled, Secret in `promoter-system`).
- **EX2** PRs 41 and 42 active; PR 42 iterations `{1: sha}`, `{7: sha}`; PR 41 `{3: other}` → 2
  iteration calls, 1 status create on PR 42 with `IterationId=7`, `State=succeeded` for a success phase.
- **EX3** GitHTTPHeader with WI and no domain → `("https://dev.azure.com/", "Authorization: Bearer entra-token")`.

- **EX4** `waitForCompletion` with timeout 200ms, interval 10ms, PR 7:
  | Responses (last repeats) | Result |
  |---|---|
  | active/queued, active/queued, completed with lastMergeCommit `S` | `S`, nil; exactly 3 calls |
  | active/succeeded forever | error containing `pull request 7 was not completed within 200ms of the completion request (mergeStatus "succeeded")` |
  | active/rejectedByPolicy with mergeFailureMessage `M` | error containing `pull request 7 could not be completed: M`; exactly 1 call |
  | abandoned | error containing `pull request 7 was abandoned` |
  | getter error `boom` | error containing `failed to get pull request 7 after requesting completion: boom` |

## Freedom

- Log messages; helper names; whether `git.NewClient` is created per call or cached.
- Metrics status-code approximations (the SDK does not expose responses).
