---
specmd: 1
id: internal.scms.forgejo
title: Forgejo SCM provider (pull requests, commit statuses, labels)
package: github.com/argoproj-labs/gitops-promoter/internal/scms/forgejo
dir: internal/scms/forgejo
implements:
  - internal/scms/forgejo/commit_status.go
  - internal/scms/forgejo/git_operations.go
  - internal/scms/forgejo/pullrequest.go
  - internal/scms/forgejo/utils.go
generated: []
tests:
  - internal/scms/forgejo/commit_status_test.go
  - internal/scms/forgejo/forgejo_suite_test.go
test_cmd: go test ./internal/scms/forgejo/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.metrics
  - internal.utils
---

## Purpose

Implements [[internal.scms]] for Forgejo using the `codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2`
SDK (v2.2), imported as `forgejo`. Behavior is identical to [[internal.scms.gitea]] rule for rule;
this spec restates the API and lists the substitutions. Its own unit tests (package `forgejo`,
Ginkgo suite `TestForgejo`/"Forgejo Suite") cover `CommitStatus.Set`; the rest is exercised by
[[test.scmserver]] (fake Forgejo API at `https://<domain>/api/v1`) and the e2e suite.

## API

```go
package forgejo

import (
	"context"
	"net/http"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GetClient creates a Forgejo SDK client for https://<domain> (see B1).
func GetClient(domain string, secret k8sV1.Secret) (*forgejo.Client, error)

// ApplyHTTPAuth sets Authorization for arbitrary Forgejo API requests (see B3).
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error

// GitAuthenticationProvider implements scms.GitOperationsProvider (value receivers).
type GitAuthenticationProvider struct {
	scmProvider promoterv1alpha1.GenericScmProvider
	secret      *k8sV1.Secret
	client      *forgejo.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewForgejoGitAuthenticationProvider: GetClient(spec.Forgejo.Domain, *secret); error → "failed to create Forgejo client: %w".
func NewForgejoGitAuthenticationProvider(scmProvider promoterv1alpha1.GenericScmProvider, secret *k8sV1.Secret) (*GitAuthenticationProvider, error)
func (gap GitAuthenticationProvider) GetGitHttpsRepoUrl(repo promoterv1alpha1.GitRepository) string
func (gap GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) // secret.Data["token"]
func (gap GitAuthenticationProvider) GetUser(ctx context.Context) (string, error)  // always "oauth2"

// PullRequest implements scms.PullRequestProvider. (The field name keeps the original's typo.)
type PullRequest struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
	domain         string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewForgejoPullRequestProvider: GetClient(domain, secret); error returned unchanged.
func NewForgejoPullRequestProvider(k8sClient k8sClient.Client, secret k8sV1.Secret, domain string) (*PullRequest, error)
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
// CommitStatus{foregejoClient: c, k8sClient: k} directly — field names (typo included) normative.
type CommitStatus struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewForgejoCommitStatusProvider: GetClient(spec.Forgejo.Domain, secret); error returned unchanged.
func NewForgejoCommitStatusProvider(k8sClient k8sClient.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret k8sV1.Secret) (*CommitStatus, error)
func (cs CommitStatus) Set(ctx context.Context, csObj *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error)

// Internal helpers (names free):
const labelPageSize = 50
const (
	pullRequestPageSize = 50  // FindOpen page size ([[internal.scms.gitea#B12]])
	maxPullRequestPages = 200 // FindOpen page bound ([[internal.scms.gitea#B12]])
)
func hasNextPullRequestPage(resp *forgejo.Response, count int) bool // [[internal.scms.gitea#B19]]
func commitPhaseToForgejoStatusState(commitPhase promoterv1alpha1.CommitStatusPhase) (forgejo.StatusState, error)
func mapForgejoPullRequestToGetResult(existingPR *forgejo.PullRequest) scms.GetPullRequestResult
func checkOpenPR(ctx context.Context, pr PullRequest, repo *promoterv1alpha1.GitRepository, prID int64) (bool, error)
func (pr *PullRequest) labelIDsForNames(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo string, labelNames []string, createMissing bool) ([]int64, error)
func (pr *PullRequest) createRepoLabelID(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo, name string) (int64, error)
func (pr *PullRequest) repoLabelNameToID(owner, repo string) (map[string]int64, error)
func (pr *PullRequest) listAllRepoLabels(owner, repo string) ([]*forgejo.Label, error)
```

## Behavior

- **B1** Every rule of [[internal.scms.gitea]] (B1–B19, including the paged `FindOpen` of B12 and
  the decimal commit status ID of B6) applies unchanged with these substitutions:
  SDK `code.gitea.io/sdk/gitea` → `codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2` (same function and
  option names: `NewClient`, `SetToken`, `SetBasicAuth`, `CreateStatus`, `CreatePullRequest`,
  `EditPullRequest`, `MergePullRequest`, `ListRepoPullRequests`, `GetPullRequest`, `AddIssueLabels`,
  `DeleteIssueLabel`, `CreateLabel`, `ListRepoLabels`, `StateOpen`, `StateClosed`, `MergeStyleMerge`);
  `spec.Gitea` / `repo.Spec.Gitea` → `spec.Forgejo` / `repo.Spec.Forgejo`; the word "Gitea"/"gitea" in
  messages → "Forgejo"/"forgejo".
- **B2** Exact messages that change: `failed to create Forgejo client: %w`;
  `cannot map promoter commit phase '<phase>' to a forgejo commit status`;
  `token or username/password required in secret for Forgejo SCM auth`;
  `forgejo refused to merge pull request <index>: <resp.Status>`. Unchanged:
  `missing token or user/password keys in the secret "<name>"`, `too many authentication methods in the secret "<name>", choose one between token or user/password`,
  and all PR/label/status error prefixes, including `failed to list pull requests (page <N>): %w` and
  `no open pull request from "<source>" to "<target>" in the first 200 pages of open pull requests`.
- **B3** `ApplyHTTPAuth`: token → `Authorization: token <token>`; else username+password →
  `Authorization: Basic base64(username:password)`; else the B2 error.
- **B4** `Update` sends `EditPullRequestOption{Title: title, Body: description}` (the Forgejo SDK's
  `Body` is a plain string).
- **B5** `GetGitHttpsRepoUrl` → `https://<spec.Forgejo.Domain>/<owner>/<name>.git`; `GetUrl` →
  `https://<pr.domain>/<owner>/<repo>/pulls/<Status.ID>`; commit status ID stored in decimal
  (`strconv.FormatInt(id, 10)`).
- **B6** Label listing pages by size 50 and stops on a short page (Forgejo, like Gitea, sends no `Link`
  header on label lists); a merge the SDK reports as not merged is an error (`refused to merge pull request`).

## Examples

- **EX1** `CommitStatus{foregejoClient: forgejo.NewClient(srv.URL, forgejo.SetForgejoVersion("")), k8sClient: fake}`
  `.Set` for a `success` CommitStatus on repo `owner/repo`, sha `abc123`, name `ci`, against a server
  answering `POST /api/v1/repos/owner/repo/statuses/abc123` with 201
  `{"id":31,"status":"success","context":"ci"}` → returned `Status.Id == "31"`.

## Freedom

- Same as [[internal.scms.gitea]]: log messages, helper names.
