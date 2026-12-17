---
specmd: 1
id: hack.celcost
title: celcost — static CEL validation cost report for the CRDs
package: github.com/argoproj-labs/gitops-promoter/hack/celcost
dir: hack/celcost
implements:
  - hack/celcost/main.go
generated: []
tests: []
depends_on: []
---

## Purpose

A developer tool (`package main`) that estimates the static CEL validation cost of every CRD under
`config/crd/bases`, reproducing kube-apiserver's create-time budget check from
`k8s.io/apiextensions-apiserver` (`ValidateCustomResourceDefinition`), and prints a Markdown report. The report is
committed as `hack/celcost/report.md` and embedded into the docs page "Writing CEL Validation Rules". It is run with
`make cel-cost-report` (`cd hack/celcost && go run . -o report.md ../../config/crd/bases`).

`hack/celcost` is its **own Go module** (`hack/celcost/go.mod`, module path
`github.com/argoproj-labs/gitops-promoter/hack/celcost`, requiring `k8s.io/apiextensions-apiserver`,
`k8s.io/apiserver`, `sigs.k8s.io/yaml`) so its CEL/apiserver dependency tree stays out of the root module; `go.mod`,
`go.sum` and `report.md` are not part of the rewrite and stay in place. `go build ./...` from the repo root does not
build it. There are no Go tests; the acceptance check is EX1.

## API

```go
package main

import (
	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	val "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiserver/pkg/cel/environment"
)

const (
	perRuleLimit   = val.StaticEstimatedCostLimit    // 10,000,000  (per expression)
	perSchemaLimit = val.StaticEstimatedCRDCostLimit // 100,000,000 (per OpenAPIv3 schema / CRD version)
)

// envSet mirrors the env set ValidateCustomResourceDefinition builds by default.
var envSet = environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())

// ruleCost is the estimated cost of one CEL expression (rule or messageExpression) at a schema path.
type ruleCost struct {
	path string
	expr string
	cost uint64
}

// versionReport holds the cost breakdown for one CRD version/schema.
type versionReport struct {
	version string
	rules   []ruleCost
	total   uint64
	warns   []string
}

// resourceReport holds all version reports for one CRD file.
type resourceReport struct {
	kind     string
	file     string
	versions []versionReport
}

func mul(base, card uint64) uint64  // B3: overflow-guarded multiply
func add(a, b uint64) uint64        // B3: saturating add
func ruleExprCost(cr schemacel.CompilationResult, c *val.CELSchemaContext) uint64 // B3
func walk(s *apiext.JSONSchemaProps, c *val.CELSchemaContext, path string, out *[]ruleCost, warns *[]string) // B4
func analyze(s *apiext.JSONSchemaProps, version string) versionReport // B5
func render(reports []resourceReport) string // B6
func pct(v, limit uint64) string             // B7
func code(s string) string                   // B7
func commas(n uint64) string                 // B7
```

## Behavior

- **B1** CLI: flag `-o` (string, default `""`, help `write the Markdown report to this file instead of stdout`);
  positional args are CRD directories (default `config/crd/bases`). Files = `filepath.Glob(<dir>/*.yaml)` for every
  dir, concatenated, then sorted lexicographically. With no `-o` the report is printed to stdout; otherwise written with
  mode `0644`, then `wrote <path>` is printed to stderr (write failure → `write <path>: <err>` on stderr, exit 1).
- **B2** Per file: read (error → stderr `skip <f>: read error: <err>`, continue); `sigs.k8s.io/yaml` unmarshal into
  `apiextv1.CustomResourceDefinition` (error → `skip <f>: unmarshal error: <err>`); skip silently if `Kind !=
  "CustomResourceDefinition"`; convert with `apiextv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition`
  (error → `skip <f>: convert error: <err>`). Schemas: the top-level `Spec.Validation.OpenAPIV3Schema` if present (named
  `Spec.Version`, or `(global)` when empty) plus each `Spec.Versions[i].Schema.OpenAPIV3Schema` under its version name
  (same name overrides). Versions are analysed in sorted name order. `resourceReport{kind: Spec.Names.Kind, file:
  filepath.Base(f)}`.
- **B3** Cost arithmetic mirrors apiextensions: `mul(base, card)` = 0 if base is 0, `math.MaxUint64` on overflow, else
  product; `add` saturates at `math.MaxUint64`. `ruleExprCost(cr, c)` = `mul(cr.MaxCost, *c.MaxCardinality)` when the
  context's `MaxCardinality` is non-nil, else `mul(cr.MaxCost, cr.MaxCardinality)`.
- **B4** `walk(s, c, path, out, warns)`: no-op for nil schema or context. If `s.XValidations` is non-empty: get
  `c.TypeInfo()` (error → warning `<path>: type info error: <err>`; nil → `<path>: nil type info`), else
  `schemacel.Compile(ti.Schema, ti.DeclType, celconfig.PerCallLimit, envSet, schemacel.NewExpressionsEnvLoader())`
  (error → `<path>: compile error: <err>`). For each compilation result `i`: if `cr.Error != nil` add warning
  `<path>[<i>]: <cr.Error.Detail>` (the rule is still recorded); append `ruleCost{path, XValidations[i].Rule,
  ruleExprCost(cr, c)}`; if `cr.MessageExpression != nil` also append `ruleCost{path, XValidations[i].MessageExpression,
  cr.MessageExpressionMaxCost}` (not multiplied by cardinality). Then recurse into properties in sorted name order with
  `c.ChildPropertyContext(&p, name)` and path `path + "." + name`; into `Items.Schema` with `c.ChildItemsContext` and path
  `path + "[]"`; into `AdditionalProperties.Schema` with `c.ChildAdditionalPropertiesContext` and path `path + "{}"`.
  The root path is `""`. A type-info or compile warning records no rule for that node but does not stop the
  walk: the children are still visited.
- **B5** `analyze(s, version)`: nil schema → empty report; else `walk(s, val.RootCELContext(s), "", ...)`, total = saturating
  sum of all rule costs, then rules stable-sorted by cost descending, ties by path ascending.
- **B6** `render` output, byte-exact:
  ```
  <!-- Generated by `make cel-cost-report` (hack/celcost). DO NOT EDIT. -->

  Estimated static CEL costs versus kube-apiserver limits, computed from `k8s.io/apiextensions-apiserver` (`ValidateCustomResourceDefinition`).

  - Per-rule limit: `10,000,000`
  - Per-schema (per CRD version) limit: `100,000,000`

  ### Summary

  | Resource | Version | Total cost | % of schema limit |
  |---|---|---:|---:|
  | <kind> | <version> | <commas(total)> | <pct(total, perSchemaLimit)> |      (one row per resource+version)

  ### Per-resource detail

  ```
  then for each resource: `#### <kind>\n\n`, ``Source: `<file>`\n\n``, and for each version
  ``##### Version `<version>`\n\n`` followed by either `_No CEL validation rules._\n\n` or the table
  `| Path | Cost | % of rule limit | Expression |\n|---|---:|---:|---|\n`, one row per rule
  ``| `<path or (root)>` | <commas(cost)> | <pct(cost, perRuleLimit)> | <code(expr)> |\n`` and a total row
  `| **Total** | **<commas(total)>** | **<pct(total, perSchemaLimit)>** | |\n\n`. If the version has warnings:
  `Warnings:\n\n`, one `- <warning>\n` each, then `\n`. (There is a blank line after the summary table: the summary loop
  is followed by a single `\n`.)
- **B7** Formatting helpers: `pct(v, limit)` = `-` if limit is 0, else `fmt.Sprintf("%.2f%%", v/limit*100)` in float64.
  `code(s)`: replace `\n` with a space and `|` with `\|`, trim spaces; empty → the empty string (no backticks); longer than 120 bytes → first 117 bytes +
  `...`; wrap in backticks. `commas(n)`: decimal with `,` thousands separators (e.g. `7903503` → `7,903,503`, `600` → `600`).

## Examples

- **EX1** (normative acceptance) Running `cd hack/celcost && go run . -o report.md ../../config/crd/bases` against the
  committed CRDs MUST reproduce the committed `hack/celcost/report.md` byte-for-byte (`git diff --exit-code` / `diff`
  against a saved copy).
- **EX2** Summary row for PromotionStrategy: `| PromotionStrategy | v1alpha1 | 7,903,503 | 7.90% |`.

## Freedom

- Internal decomposition; whether `render` uses `strings.Builder`.
- Stderr message wording for skipped files.
