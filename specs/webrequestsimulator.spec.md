---
specmd: 1
id: webrequestsimulator
title: Public WebRequestCommitStatus reconcile simulator
package: github.com/argoproj-labs/gitops-promoter/webrequestsimulator
dir: webrequestsimulator
implements:
  - webrequestsimulator/doc.go
  - webrequestsimulator/simulate.go
generated: []
tests:
  - webrequestsimulator/simulate_test.go
  - webrequestsimulator/suite_test.go
test_cmd: go test ./webrequestsimulator/
depends_on:
  - api.v1alpha1
  - internal.settings
  - internal.webrequest
  - webrequestsimulator.internal.simulate
  - webrequestsimulator.simulatortypes
---

## Purpose

Public entry point that simulates a single WebRequestCommitStatus (WRCS) reconcile without making a real HTTP call:
given a WRCS (spec and optional previous status), a PromotionStrategy, namespace metadata and stand-in HTTP responses,
it returns the rendered HTTP requests, the rendered CommitStatus resources and the Status the controller would have
written. The reconcile semantics themselves (triggers, polling, success expressions, output carry-forward, retries,
per-branch phases, template rendering) live in [[internal.webrequest]] and are only reached through
[[webrequestsimulator.internal.simulate]]; value types are in [[webrequestsimulator.simulatortypes]]. The held-out tests
(`simulate_test.go`, external package `webrequestsimulator_test`, plus the embedded fixture
`testdata/change_management_webrequests.yaml`, which is not deleted) exercise all three packages and `internal/webrequest`
end to end.

## API

```go
// Package webrequestsimulator simulates a single WebRequestCommitStatus
// reconcile without making a real HTTP call. Supply a WebRequestCommitStatus
// (spec and optionally status), a PromotionStrategy, and Input.HTTPResponses
// (each entry: Branch for routing in environments context, plus Response with
// StatusCode/Body/Headers; promotionstrategy uses only index 0); the simulator returns the rendered HTTP request,
// the rendered CommitStatus resources, and the Status the controller would have written.
//
// Value types (Input, Result, etc.) live in subpackage simulatortypes.
// Because Result.Status mirrors WebRequestCommitStatus.Status exactly, it can
// be fed back into a subsequent Simulate() call via Input.WebRequestCommitStatus.Status
// to simulate a follow-up reconcile with the accumulated trigger/response/success outputs.
//
// Implementation lives under internal/simulate and is not importable outside the
// webrequestsimulator directory tree.
package webrequestsimulator

import (
	"context"

	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// Simulate runs one WebRequestCommitStatus reconcile against the supplied Input, using
// Input.HTTPResponses in place of any real HTTP call (B1–B3). Safe for concurrent use.
func Simulate(ctx context.Context, in simulatortypes.Input) (*simulatortypes.Result, error)
```

`doc.go` holds only the package doc comment above; `simulate.go` holds `Simulate`.

## Behavior

- **B1** `Simulate` MUST first call `settings.SetControllerInstanceIDForTest(nil)` ([[internal.settings]]) so that the
  CommitStatus labels stamped through `settings.ControllerInstanceID` behave as if no controller instance-id is
  configured (the simulator has no ControllerConfiguration / rest.Config). The returned restore function is ignored.
- **B2** It then calls `simulate.Simulate(ctx, simulate.Args{WebRequestCommitStatus: in.WebRequestCommitStatus,
  PromotionStrategy: in.PromotionStrategy, NamespaceMetadata: webrequest.NamespaceMetadata{Labels:
  in.NamespaceMetadata.Labels, Annotations: in.NamespaceMetadata.Annotations}, HTTPResponses: in.HTTPResponses})`.
- **B3** Any error is returned as `fmt.Errorf("simulate: %w", err)` with a nil result; otherwise the result is returned
  unchanged. Error text from lower layers is preserved by wrapping, so callers/tests can match substrings such as
  `WebRequestCommitStatus is required`, `PromotionStrategy is required`, `HTTPResponse is required`, `branch "dev"`,
  `branch ""`, `invalid HTTP method`, `failed to render method template`, `must return a map/object`.

## Examples

Observable end-to-end results the tests check (they follow from B1–B3 plus [[webrequestsimulator.internal.simulate]] and
[[internal.webrequest]]):

- **EX1** Environments context, polling interval 0, success expression `Response.StatusCode == 200`, two environments
  `dev`/`prod` gated on the WRCS key, mocks for both branches with status 200 → `Status.Environments` has 2 entries, both
  phase `success` with `LastRequest.ResponseStatusCode` = 200 and a non-empty `LastSuccessfulSha`;
  `Status.PromotionStrategyContext` is nil; 2 RenderedRequests; 2 CommitStatuses.
- **EX2** Same but no HTTPResponses → error containing `HTTPResponse is required` and `branch "dev"`.
- **EX3** PromotionStrategy context with one mock (status 200) → 1 RenderedRequest with `Branch == ""`,
  `Status.PromotionStrategyContext` non-nil, 2 CommitStatuses. With no mock → error containing `branch ""`.
- **EX4** CommitStatus `Spec.Name` is `<key>/<branch>` and its `EnvironmentLabel` label is the branch.
- **EX5** Nil WRCS / nil PromotionStrategy → errors containing `WebRequestCommitStatus is required` /
  `PromotionStrategy is required`.
- **EX6** `status ... lastRequest.url` is the URL rendered once by the engine ([[internal.webrequest#B27]]) and passed to
  the executor:
  - environments context, URL template `https://example.com/{{ .Branch }}` → `dev`/`prod` entries have
    `LastRequest.URL` `https://example.com/dev` / `https://example.com/prod`;
  - httpRequestVariables `{"qs": urlValuesEncode({"branch": Branch, "limit": "10"})}` with URL template
    `https://api.example.com/alerts{{- $qs := index .HTTPRequestVariables "qs" -}}{{- if $qs }}?{{ $qs }}{{ end -}}` →
    `https://api.example.com/alerts?branch=dev&limit=10` (and `branch=prod`);
  - URL template containing `{{ randInt 0 1000000 }}` → each env's `LastRequest.URL` equals the URL of that branch's
    entry in `RenderedRequests` (rendered exactly once); same in promotionstrategy context with `RenderedRequests[0].URL`;
  - promotionstrategy context, PromotionStrategy named `ps`, URL template
    `https://example.com/{{ .PromotionStrategy.Name }}/check` → `PromotionStrategyContext.LastRequest.URL`
    `https://example.com/ps/check`; with httpRequestVariables `{"api": "v2"}` and
    `https://example.com/{{ index .HTTPRequestVariables "api" }}/checks` → `https://example.com/v2/checks`.
- **EX7** Trigger `when: false` (no request fires, no HTTPResponses needed) with a previous status whose
  `LastRequest.URL` is set → `RenderedRequests` is empty and `LastRequest.URL` is carried forward unchanged
  (per environment: `https://example.com/dev` / `https://example.com/prod`; promotionstrategy context:
  `https://example.com/prior`).

## Freedom

- Nothing else is observable; the file split between `doc.go` and `simulate.go` may change as long as the package doc
  is kept.
