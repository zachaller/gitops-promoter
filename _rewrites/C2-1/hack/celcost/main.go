// Command celcost estimates the static CEL validation cost of every CustomResourceDefinition in one or more
// directories, the same way kube-apiserver does when a CRD is created (ValidateCustomResourceDefinition in
// k8s.io/apiextensions-apiserver), and prints a Markdown report comparing the costs with the apiserver limits.
//
// Usage:
//
//	cd hack/celcost && go run . -o report.md ../../config/crd/bases
package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	val "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"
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

func main() {
	out := flag.String("o", "", "write the Markdown report to this file instead of stdout")
	flag.Parse()

	dirs := flag.Args()
	if len(dirs) == 0 {
		dirs = []string{"config/crd/bases"}
	}

	var files []string
	for _, dir := range dirs {
		matches, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "glob %s: %v\n", dir, err)
			os.Exit(1)
		}
		files = append(files, matches...)
	}
	sort.Strings(files)

	var reports []resourceReport
	for _, f := range files {
		if r, ok := analyzeFile(f); ok {
			reports = append(reports, r)
		}
	}

	md := render(reports)
	if *out == "" {
		fmt.Print(md)
		return
	}
	if err := os.WriteFile(*out, []byte(md), 0o644); err != nil { //nolint:gosec // report is meant to be readable
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *out, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", *out)
}

// analyzeFile reads one CRD manifest and analyses every schema it holds. It returns false when the file is skipped.
func analyzeFile(f string) (resourceReport, bool) {
	data, err := os.ReadFile(f) //nolint:gosec // paths come from the command line
	if err != nil {
		fmt.Fprintf(os.Stderr, "skip %s: read error: %v\n", f, err)
		return resourceReport{}, false
	}
	var v1crd apiextv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &v1crd); err != nil {
		fmt.Fprintf(os.Stderr, "skip %s: unmarshal error: %v\n", f, err)
		return resourceReport{}, false
	}
	if v1crd.Kind != "CustomResourceDefinition" {
		return resourceReport{}, false
	}
	var crd apiext.CustomResourceDefinition
	if err := apiextv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1crd, &crd, nil); err != nil {
		fmt.Fprintf(os.Stderr, "skip %s: convert error: %v\n", f, err)
		return resourceReport{}, false
	}

	schemas := map[string]*apiext.JSONSchemaProps{}
	if crd.Spec.Validation != nil && crd.Spec.Validation.OpenAPIV3Schema != nil {
		name := crd.Spec.Version
		if name == "" {
			name = "(global)"
		}
		schemas[name] = crd.Spec.Validation.OpenAPIV3Schema
	}
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Schema != nil && v.Schema.OpenAPIV3Schema != nil {
			schemas[v.Name] = v.Schema.OpenAPIV3Schema
		}
	}
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)

	r := resourceReport{kind: crd.Spec.Names.Kind, file: filepath.Base(f)}
	for _, name := range names {
		r.versions = append(r.versions, analyze(schemas[name], name))
	}
	return r, true
}

// mul returns base*card, 0 when base is 0, and math.MaxUint64 when the product overflows.
func mul(base, card uint64) uint64 {
	if base == 0 {
		return 0
	}
	if math.MaxUint64/base < card {
		return math.MaxUint64
	}
	return base * card
}

// add returns a+b, saturating at math.MaxUint64.
func add(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}

// ruleExprCost is the cost of a compiled rule, multiplied by the cardinality of the schema it is attached to.
func ruleExprCost(cr schemacel.CompilationResult, c *val.CELSchemaContext) uint64 {
	if c.MaxCardinality != nil {
		return mul(cr.MaxCost, *c.MaxCardinality)
	}
	return mul(cr.MaxCost, cr.MaxCardinality)
}

// walk compiles the x-kubernetes-validations of s and of every nested schema, recording their costs in out.
func walk(s *apiext.JSONSchemaProps, c *val.CELSchemaContext, path string, out *[]ruleCost, warns *[]string) {
	if s == nil || c == nil {
		return
	}

	if len(s.XValidations) > 0 {
		compileRules(s, c, path, out, warns)
	}

	names := make([]string, 0, len(s.Properties))
	for name := range s.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := s.Properties[name]
		walk(&p, c.ChildPropertyContext(&p, name), path+"."+name, out, warns)
	}
	if s.Items != nil && s.Items.Schema != nil {
		walk(s.Items.Schema, c.ChildItemsContext(s.Items.Schema), path+"[]", out, warns)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		walk(s.AdditionalProperties.Schema, c.ChildAdditionalPropertiesContext(s.AdditionalProperties.Schema),
			path+"{}", out, warns)
	}
}

// compileRules compiles the validation rules attached to s and records their costs.
func compileRules(s *apiext.JSONSchemaProps, c *val.CELSchemaContext, path string, out *[]ruleCost, warns *[]string) {
	ti, err := c.TypeInfo()
	if err != nil {
		*warns = append(*warns, fmt.Sprintf("%s: type info error: %v", path, err))
		return
	}
	if ti == nil {
		*warns = append(*warns, path+": nil type info")
		return
	}
	results, err := schemacel.Compile(ti.Schema, ti.DeclType, celconfig.PerCallLimit, envSet,
		schemacel.NewExpressionsEnvLoader())
	if err != nil {
		*warns = append(*warns, fmt.Sprintf("%s: compile error: %v", path, err))
		return
	}
	for i, cr := range results {
		if cr.Error != nil {
			*warns = append(*warns, fmt.Sprintf("%s[%d]: %s", path, i, cr.Error.Detail))
		}
		*out = append(*out, ruleCost{path: path, expr: s.XValidations[i].Rule, cost: ruleExprCost(cr, c)})
		if cr.MessageExpression != nil {
			*out = append(*out, ruleCost{
				path: path,
				expr: s.XValidations[i].MessageExpression,
				cost: cr.MessageExpressionMaxCost,
			})
		}
	}
}

// analyze computes the cost report of one schema.
func analyze(s *apiext.JSONSchemaProps, version string) versionReport {
	r := versionReport{version: version}
	if s == nil {
		return r
	}
	walk(s, val.RootCELContext(s), "", &r.rules, &r.warns)
	for _, rc := range r.rules {
		r.total = add(r.total, rc.cost)
	}
	sort.SliceStable(r.rules, func(i, j int) bool {
		if r.rules[i].cost != r.rules[j].cost {
			return r.rules[i].cost > r.rules[j].cost
		}
		return r.rules[i].path < r.rules[j].path
	})
	return r
}

// render formats the reports as Markdown.
func render(reports []resourceReport) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make cel-cost-report` (hack/celcost). DO NOT EDIT. -->\n\n")
	b.WriteString("Estimated static CEL costs versus kube-apiserver limits, computed from " +
		"`k8s.io/apiextensions-apiserver` (`ValidateCustomResourceDefinition`).\n\n")
	fmt.Fprintf(&b, "- Per-rule limit: `%s`\n", commas(perRuleLimit))
	fmt.Fprintf(&b, "- Per-schema (per CRD version) limit: `%s`\n\n", commas(perSchemaLimit))

	b.WriteString("### Summary\n\n")
	b.WriteString("| Resource | Version | Total cost | % of schema limit |\n")
	b.WriteString("|---|---|---:|---:|\n")
	for _, r := range reports {
		for _, v := range r.versions {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", r.kind, v.version, commas(v.total), pct(v.total, perSchemaLimit))
		}
	}
	b.WriteString("\n")

	b.WriteString("### Per-resource detail\n\n")
	for _, r := range reports {
		fmt.Fprintf(&b, "#### %s\n\n", r.kind)
		fmt.Fprintf(&b, "Source: `%s`\n\n", r.file)
		for _, v := range r.versions {
			fmt.Fprintf(&b, "##### Version `%s`\n\n", v.version)
			if len(v.rules) == 0 {
				b.WriteString("_No CEL validation rules._\n\n")
			} else {
				b.WriteString("| Path | Cost | % of rule limit | Expression |\n")
				b.WriteString("|---|---:|---:|---|\n")
				for _, rc := range v.rules {
					p := rc.path
					if p == "" {
						p = "(root)"
					}
					fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", p, commas(rc.cost), pct(rc.cost, perRuleLimit), code(rc.expr))
				}
				fmt.Fprintf(&b, "| **Total** | **%s** | **%s** | |\n\n", commas(v.total), pct(v.total, perSchemaLimit))
			}
			if len(v.warns) > 0 {
				b.WriteString("Warnings:\n\n")
				for _, w := range v.warns {
					fmt.Fprintf(&b, "- %s\n", w)
				}
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// pct formats v as a percentage of limit with two decimals, or "-" when limit is 0.
func pct(v, limit uint64) string {
	if limit == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", float64(v)/float64(limit)*100)
}

// code formats a CEL expression as a single-line Markdown table cell code span.
func code(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.TrimSpace(s)
	if s == "" {
		return `""`
	}
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return "`" + s + "`"
}

// commas formats n in decimal with comma thousands separators.
func commas(n uint64) string {
	digits := strconv.FormatUint(n, 10)
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	lead := len(digits) % 3
	if lead > 0 {
		b.WriteString(digits[:lead])
	}
	for i := lead; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}
