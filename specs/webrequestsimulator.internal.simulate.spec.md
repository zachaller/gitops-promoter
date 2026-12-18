---
specmd: 1
id: webrequestsimulator.internal.simulate
title: WebRequestCommitStatus reconcile simulator (implementation)
package: github.com/argoproj-labs/gitops-promoter/webrequestsimulator/internal/simulate
dir: webrequestsimulator/internal/simulate
implements:
  - webrequestsimulator/internal/simulate/commitstatus.go
  - webrequestsimulator/internal/simulate/doc.go
  - webrequestsimulator/internal/simulate/http.go
  - webrequestsimulator/internal/simulate/reconcile.go
generated: []
tests: []
test_cmd: go test ./webrequestsimulator/...
depends_on:
  - api.v1alpha1
  - internal.utils
  - internal.webrequest
  - webrequestsimulator.simulatortypes
---

## Purpose

Implementation behind `webrequestsimulator.Simulate` ([[webrequestsimulator]]). It runs the **same** reconcile logic
as the WebRequestCommitStatus controller — the shared `webrequest.Reconciler` from [[internal.webrequest]] — but plugs
in a mock HTTP executor that returns caller-supplied responses and a CommitStatus "emitter" that renders the
CommitStatus objects locally instead of upserting them. Being under `internal/`, it is importable only from the
`webrequestsimulator` tree. It has no tests of its own; `go test ./webrequestsimulator/` exercises it end to end.

Package doc (doc.go): "Package simulate implements the WebRequestCommitStatus reconcile simulator. It is internal to
webrequestsimulator (see Go internal directory rules)." followed by the file layout: reconcile.go — Simulate;
http.go — mock HTTPEXecutor; commitstatus.go — renderCommitStatus.

## API

```go
package simulate

import (
	"context"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// Args carries everything Simulate needs; the parent maps simulatortypes.Input here.
type Args struct {
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	NamespaceMetadata      webrequest.NamespaceMetadata
	HTTPResponses          []simulatortypes.HTTPResponse
}

// Simulate runs one reconcile against args using args.HTTPResponses instead of real HTTP (B1–B4).
// Safe for concurrent use.
func Simulate(ctx context.Context, args Args) (*simulatortypes.Result, error)

// simulatedCommitEmitter implements webrequest.CommitStatusEmitter via renderCommitStatus (B6).
type simulatedCommitEmitter struct{}

func (simulatedCommitEmitter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error)

func simulatorHTTPResponseToWeb(m simulatortypes.HTTPResponse) webrequest.HTTPResponse // B3
func newResolveFromSliceByBranch(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error) // B3
func newResolveFromSliceFirst(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error)    // B3

// mockHTTPEXecutor implements webrequest.HTTPEXecutor, recording each Execute as a RenderedRequest (B5).
type mockHTTPEXecutor struct {
	resolve  func(branch string) (*webrequest.HTTPResponse, error)
	rendered []simulatortypes.RenderedRequest
}

func newMockHTTPEXecutor(resolve func(branch string) (*webrequest.HTTPResponse, error)) *mockHTTPEXecutor
func (e *mockHTTPEXecutor) Execute(_ context.Context, _ *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error)
func (e *mockHTTPEXecutor) Rendered() []simulatortypes.RenderedRequest

// renderCommitStatus builds the CommitStatus the controller would upsert (B6).
func renderCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error)
```

## Behavior

- **B1** `Simulate` MUST return `errors.New("WebRequestCommitStatus is required")` when `args.WebRequestCommitStatus` is
  nil, then `errors.New("PromotionStrategy is required")` when `args.PromotionStrategy` is nil.
- **B2** It MUST deep-copy the input WRCS (`DeepCopyInto` a new object) and never mutate the caller's object. The
  PromotionStrategy is used as given (read-only).
- **B3** HTTP response resolution:
  - If `wrcs.Spec.Mode.Context == promoterv1alpha1.ContextPromotionStrategy`: resolver = `newResolveFromSliceFirst` —
    always `entries[0]` converted, ignoring the branch; empty slice → `(nil, nil)`.
  - Otherwise (environments context, including empty Context): resolver = `newResolveFromSliceByBranch` — the **first**
    entry whose `Branch` equals the requested branch; none → `(nil, nil)`.
  - `simulatorHTTPResponseToWeb` copies `StatusCode`, `Body` and `Headers` from `m.Response` into a
    `webrequest.HTTPResponse`. `Body` is copied **unchanged**: a string body stays a string (no JSON decoding
    here, whatever the `simulatortypes.Response` doc comment suggests; that comment describes what the real
    controller does with a live response).
- **B4** With `exec = newMockHTTPEXecutor(resolver)` and `wr := webrequest.NewReconciler(exec, simulatedCommitEmitter{})`,
  call `wr.ReconcileWebRequestCommitStatusPromotionStrategy(ctx, wrcs, ps, args.NamespaceMetadata)` in promotionstrategy
  context (error → `simulate promotionstrategy reconcile: %w`) or `wr.ReconcileWebRequestCommitStatusEnvironments(...)`
  otherwise (error → `simulate environments reconcile: %w`). The reconciler mutates `wrcs.Status`. Return
  `&simulatortypes.Result{Status: wrcs.Status, RenderedRequests: exec.Rendered(), CommitStatuses: <returned commit statuses>}`.
  (The requeue duration is discarded.)
- **B5** `mockHTTPEXecutor.Execute(ctx, wrcs, rendered)` receives the request already rendered by the engine
  ([[internal.webrequest#B27]]; a template/method error is raised there as `failed to render HTTP request: ...` and
  `Execute` is not called). It MUST NOT render templates again (a `randInt` URL template must yield the same URL in
  `RenderedRequests` and in `status ... lastRequest.url`):
  1. append `RenderedRequest{Branch: rendered.Branch, Method: rendered.Method, URL: rendered.URL, Headers: rendered.Headers, Body: rendered.Body}`
     to `rendered` — **before** resolving the response, so a request is recorded even when its mock is missing;
  2. `resp, err := e.resolve(rendered.Branch)`; error → returned as-is; nil response →
     `fmt.Errorf("branch %q: %w", rendered.Branch, webrequest.ErrHTTPResponseRequiredWhenTriggerFires)` (so the final
     error contains `HTTPResponse is required` and `branch "dev"`, or `branch ""` in promotionstrategy context);
  3. otherwise return `*resp`.
  `Rendered()` returns the accumulated slice (nil when no request ran).
- **B6** `renderCommitStatus` (and `simulatedCommitEmitter.EmitCommitStatus`, which simply delegates) returns a
  `*CommitStatus` with: `APIVersion = promoterv1alpha1.GroupVersion.String()`, `Kind = "CommitStatus"`,
  `Name = utils.CommitStatusResourceName(ctx, wrcs, branch)`, `Namespace = wrcs.Namespace`,
  `Labels = utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key)` (includes
  `promoterv1alpha1.EnvironmentLabel` = branch), and `Spec{RepositoryReference: {Name: repositoryRefName},
  Name: wrcs.Spec.Key + "/" + branch, Sha: sha, Phase: phase}`. If `wrcs.Spec.DescriptionTemplate` is non-empty,
  `Spec.Description = utils.RenderStringTemplate(DescriptionTemplate, td)` (error →
  `failed to render description template: %w`); likewise `Spec.Url` from `wrcs.Spec.UrlTemplate` (error →
  `failed to render URL template: %w`). OwnerReferences and Status stay empty. This MUST match what the controller's
  CommitStatus upsert produces ([[internal.controller--webrequestcommitstatus]]).

## State and Concurrency

- **S1** No package-level mutable state; each call builds its own executor. Concurrency safety relies on
  `internal/webrequest`'s shared expression cache.

## Freedom

- Helper names other than those in the API block; whether resolvers are closures or small types.

## Notes

- Unlike the controller's real HTTP path, the mock executor does not validate URLs against SCM providers, apply
  authentication, set timeouts, record metrics, or make network calls.
