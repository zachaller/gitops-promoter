---
specmd: 1
id: internal.scms
title: SCM provider interfaces and result types
package: github.com/argoproj-labs/gitops-promoter/internal/scms
dir: internal/scms
implements:
  - internal/scms/commitstatus.go
  - internal/scms/findopen.go
  - internal/scms/getpullrequest.go
  - internal/scms/git_operations.go
  - internal/scms/labels.go
  - internal/scms/pullrequest.go
generated: []
tests: []
depends_on:
  - api.v1alpha1
---

## Purpose

The provider-neutral contract between the controllers and every SCM integration (GitHub, GitLab,
Gitea, Forgejo, Azure DevOps, Bitbucket Cloud, Bitbucket Data Center and the in-memory fake). It
holds only interfaces, small result structs and two label-color constants; there is no logic. Each
provider package ([[internal.scms.github]], [[internal.scms.gitlab]], ...) implements these
interfaces; [[internal.scms.mock]] holds mockery mocks generated from them.

## API

```go
package scms

import (
	"context"
	"time"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// CommitStatusProvider defines the interface for managing commit statuses in a source control management system.
type CommitStatusProvider interface {
	// Set sets the commit status for a given commit SHA in the specified repository.
	Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error)
}

// FindOpenResult holds the outcome of locating an open pull request on the SCM.
type FindOpenResult struct {
	ID             string
	CreationTime   time.Time
	SCMLabels      []string
	Found          bool
	LabelsReported bool
}

// GetPullRequestResult holds the outcome of fetching a pull request by status.id on the SCM.
// Authoritative merge metadata (state, merged-at time, merged target SHA) comes from the provider Get response.
type GetPullRequestResult struct {
	MergedAt time.Time
	State    v1alpha1.PullRequestState
	// MergedTargetSHA is the SHA the target branch points at after the merge. It is a merge commit
	// only when the SCM created one; squash and fast-forward merges report the resulting commit.
	MergedTargetSHA string
	Found           bool
}

// GitOperationsProvider defines the interface for performing Git operations.
type GitOperationsProvider interface {
	// GetGitHttpsRepoUrl constructs the HTTPS URL for a Git repository based on the provided GitRepository object.
	GetGitHttpsRepoUrl(gitRepo v1alpha1.GitRepository) string
	// GetToken retrieves the authentication token.
	GetToken(ctx context.Context) (string, error)
	// GetUser returns the user name for authentication.
	GetUser(ctx context.Context) (string, error)
}

// GitHTTPHeaderProvider is optionally implemented by a GitOperationsProvider whose SCM authenticates git over HTTPS
// with a request header instead of basic auth.
type GitHTTPHeaderProvider interface {
	// GetGitHTTPHeader returns the URL prefix the header is scoped to and the header itself. An empty header means none.
	GetGitHTTPHeader(ctx context.Context) (urlPrefix, header string, err error)
}

// AutoCreatedLabelColor is the hex color (without '#') used when creating SCM labels on add.
// It matches the GitOps Promoter logo primary navy (#00254a).
const AutoCreatedLabelColor = "00254a"

// AutoCreatedLabelColorHex is AutoCreatedLabelColor with a leading '#'.
const AutoCreatedLabelColorHex = "#" + AutoCreatedLabelColor

// MergeResult holds the outcome of merging a pull request on the SCM.
type MergeResult struct {
	// CommitSHA is the full merge commit SHA on the target branch, when the provider's merge
	// response carries it. It is empty for providers whose merge API does not report the SHA
	// (Gitea, Forgejo) or completes asynchronously (Azure DevOps); the PullRequest controller then
	// recovers the SHA with a Get-by-ID lookup on a later reconcile.
	CommitSHA string
}

// PullRequestProvider defines the interface for managing pull requests in a source control management system.
type PullRequestProvider interface {
	// Create creates a new pull request with the specified title, head, base, and description.
	Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error)
	// Close closes an existing pull request.
	// pullRequest.Status.ID is guaranteed to be set when this is called.
	Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error
	// Update updates an existing pull request with the specified title, description, and pull request details.
	// pullRequest.Status.ID is guaranteed to be set when this is called.
	Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error
	// Merge merges an existing pull request with the specified commit message.
	// pullRequest.Status.ID is guaranteed to be set when this is called.
	Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (MergeResult, error)
	// FindOpen checks if a pull request is open and returns its status.
	// When LabelsReported is true, SCMLabels holds PR label names from the list response.
	FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (FindOpenResult, error)
	// Get fetches a pull request by status.id. Called only when FindOpen returned !Found,
	// status.id is set, and status.mergedTargetSha is empty.
	// A provider reports an open pull request as closed when the SCM can neither merge nor close it, for example
	// because its repository is archived. If the SCM still allows closing it, the provider reports it as open.
	Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (GetPullRequestResult, error)
	// GetUrl retrieves the URL of the pull request.
	GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error)
	// AddLabels adds SCM labels to an open pull request, creating missing repository or project labels when needed.
	// pullRequest.Status.ID is guaranteed to be set when this is called.
	AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error
	// RemoveLabels removes SCM labels from a pull request.
	// pullRequest.Status.ID is guaranteed to be set when this is called.
	RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error
}
```

## Behavior

- **B1** The package MUST declare exactly the interfaces, structs (with the listed field names and
  types, no struct tags) and constants shown in the API section. Interface method sets, parameter
  order and result order are normative: mockery mocks ([[internal.scms.mock]]) and every provider
  package compile against them.
- **B2** `AutoCreatedLabelColor` MUST be `"00254a"` and `AutoCreatedLabelColorHex` MUST be `"#00254a"`.
  Providers whose label-create API takes a bare hex color (GitHub, Gitea, Forgejo) use the former;
  GitLab uses the latter.
- **B3** Contract every `PullRequestProvider` follows (implemented per provider):
  1. `Create` returns the SCM's pull request number/ID as a decimal string; that string becomes
     `PullRequest.Status.ID` and is what `Close`, `Update`, `Merge`, `Get`, `GetUrl`, `AddLabels` and
     `RemoveLabels` receive back in `pullRequest.Status.ID`.
  2. `FindOpen` looks for an open PR from `Spec.SourceBranch` into `Spec.TargetBranch` of the
     repository named by `Spec.RepositoryReference`; `Found=false` with a nil error means "none".
     `LabelsReported=true` only when the list response carries label names (then `SCMLabels` holds
     them; possibly empty, non-nil not required).
  3. `Get` returns `Found=false` and a nil error when the SCM answers 404 for the ID. Otherwise `State`
     is one of `v1alpha1.PullRequestOpen`, `PullRequestClosed`, `PullRequestMerged`; for merged PRs
     `MergedTargetSHA` is the commit the target branch points to after the merge. An open PR that
     the SCM can neither merge nor close (e.g. its repository/project is archived: GitHub, GitLab)
     MUST be reported as `PullRequestClosed`, so the PullRequest controller can finish deletion
     without calling `Close`; where the SCM still allows closing it (Gitea, Forgejo) it stays
     `PullRequestOpen`.
  4. `Merge` returns `MergeResult.CommitSHA` only when the provider learns the full SHA before
     returning (Azure DevOps now waits for the asynchronous completion and returns the merge commit,
     see [[internal.scms.azuredevops#B20]]; the `MergeResult` doc comment above still names it as an
     empty-SHA provider and is kept verbatim).
  5. `AddLabels` creates missing repository/project labels with the auto-created color (B2).
     `RemoveLabels` MUST succeed when a label is not on the PR.
- **B4** `GitOperationsProvider` implementations return a clone URL plus a user and token that git
  uses as HTTP basic-auth credentials; implementations that also implement `GitHTTPHeaderProvider`
  return an `http.<urlPrefix>.extraHeader` value (`urlPrefix` like `https://host/`, `header` like
  `Authorization: Bearer <token>`), or an empty header when none is needed.

## Freedom

- File split inside the package and doc-comment wording.

## Notes

- `FindOpenResult` and `GetPullRequestResult` are plain value structs; field order in the struct
  declarations is not observable but is kept as shown.
