---
specmd: 1
id: hack.view2ts
title: view2ts — OpenAPI 3.0 schema bundle of the view API for UI TypeScript codegen
package: github.com/argoproj-labs/gitops-promoter/hack/view2ts
dir: hack/view2ts
implements:
  - hack/view2ts/main.go
generated: []
tests: []
depends_on:
  - api.view.v1alpha1
---

## Purpose

A developer tool (`package main`, part of the root module) run by `make generate-ui-types`
(`go run ./hack/view2ts -o hack/view2ts/dist/view.openapi.json`). It reads the openapi-gen definitions compiled into
[[api.view.v1alpha1]] (`GetOpenAPIDefinitions` in the committed `zz_generated.openapi.go`), takes the transitive closure
of the schemas reachable from `PromotionStrategyDetails` and `PromotionStrategyDetailsList`, and writes a minimal
OpenAPI 3.0 document (`components.schemas` only). `ui/codegen/generate.mjs` then feeds it to `openapi-typescript` to
produce `ui/shared/src/types/generated/view.gen.ts`; that script requires schemas named `PromotionStrategyDetails`,
`PromotionStrategyDetailsList` and `PromotionStrategy`. The output directory `dist/` is git-ignored. No Go tests.

## API

```go
package main

import (
	"k8s.io/kube-openapi/pkg/common"
)

// rootModels are the openapi-gen model names the closure starts from.
var rootModels = []string{
	"io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetails",
	"io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetailsList",
}

func buildShortNames(all map[string]common.OpenAPIDefinition) map[string]string // B3
func shortName(full string) string                                              // B3
func collectClosure(all map[string]common.OpenAPIDefinition, roots []string) (map[string]struct{}, error) // B2
func findRefs(v any) []string           // B2
func refToModelName(ref string) string  // B2
func rewriteRefs(v any, shortNames map[string]string) // B5
func sanitizeSchema(v any)              // B4
func postProcessRootSchema(schema map[string]any)     // B6
func writeJSON(path string, doc map[string]any) error // B7
```

## Behavior

- **B1** CLI: flag `-o` (string, default `hack/view2ts/dist/view.openapi.json`, help `output OpenAPI 3.0 JSON file`).
  Load `all := viewv1alpha1.GetOpenAPIDefinitions(spec.MustCreateRef)` (keys are openapi model names such as
  `io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetails`, `io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta`, ...).
  On any failure print a message to stderr and exit 1. On success print `wrote <path> (<n> schemas)` to stderr.
- **B2** `collectClosure(all, roots)`: depth-first from each root; a name already in the closure or not present in `all` is
  skipped (unknown refs are ignored); otherwise add it, JSON-marshal its `Schema` and unmarshal to generic `any`, and walk
  every ref found by `findRefs`. `findRefs` recursively visits maps and slices and collects every string value of a `$ref`
  key, converted by `refToModelName` (strip a leading `#/definitions/` or `#/components/schemas/`; empty results are
  dropped). Marshal/unmarshal errors → `marshal schema %q: %w` / `unmarshal schema %q: %w`.
- **B3** `shortName(full)` = substring after the last `.` (whole string when there is none). `buildShortNames` maps every
  model name in `all` to its short name when that short name is unique across **all** definitions; when several full names
  share a short name, each of them maps to its full name with every `.` replaced by `_` (e.g.
  `io_k8s_api_core_v1_Foo`).
- **B4** For each model in the closure: marshal its `Schema` to JSON and back into `map[string]any` (nil → empty map), then
  `sanitizeSchema`: recursively delete every map key starting with `x-kubernetes-` (in maps at any depth, including inside
  slices).
- **B5** `rewriteRefs`: recursively replace every `$ref` whose model name has a short name with
  `#/components/schemas/<short>` (refs to unknown models are left unchanged).
- **B6** For the schemas whose short name is `PromotionStrategyDetails` or `PromotionStrategy`, `postProcessRootSchema`
  sets `required` to the sorted, de-duplicated union of the existing `required` strings and
  `apiVersion`, `kind`, `metadata` (so generated TS types have non-optional apiVersion/kind/metadata).
- **B7** The document is
  `{"openapi": "3.0.0", "info": {"title": "view.promoter.argoproj.io", "version": "v1alpha1"}, "components": {"schemas": {<short>: <schema>}}}`.
  `writeJSON` creates the parent directory (`0755`; error → `create output directory: %w`), marshals with
  `json.MarshalIndent(doc, "", "  ")` (error → `marshal JSON: %w`), appends a trailing newline and writes with `0644`
  (error → `write file: %w`). Output is deterministic (map keys sorted by encoding/json).

## Examples

- **EX1** The output contains `components.schemas` keys `PromotionStrategyDetails`, `PromotionStrategyDetailsList` and
  `PromotionStrategy`, and no key anywhere starts with `x-kubernetes-`.
- **EX2** Running `make generate-ui-types` after a rewrite MUST leave `ui/shared/src/types/generated/view.gen.ts`
  unchanged (normative acceptance check for this unit, when Node is available).

## Freedom

- Internal decomposition and stderr wording.
- Whether the closure walk is recursive or iterative.
