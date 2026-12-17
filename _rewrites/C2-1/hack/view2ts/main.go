// Command view2ts writes a minimal OpenAPI 3.0 document holding the schemas of the view API
// (view.promoter.argoproj.io/v1alpha1) reachable from PromotionStrategyDetails and PromotionStrategyDetailsList.
// The document is fed to openapi-typescript by ui/codegen/generate.mjs to produce the UI's TypeScript types.
//
// Run it with `make generate-ui-types`.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/validation/spec"

	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

// rootModels are the openapi-gen model names the closure starts from.
var rootModels = []string{
	"io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetails",
	"io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetailsList",
}

// rootSchemaNames are the short names of the schemas that get apiVersion, kind and metadata marked required.
var rootSchemaNames = map[string]bool{
	"PromotionStrategyDetails": true,
	"PromotionStrategy":        true,
}

// requiredRootFields are added to the required list of the root schemas.
var requiredRootFields = []string{"apiVersion", "kind", "metadata"}

func main() {
	out := flag.String("o", "hack/view2ts/dist/view.openapi.json", "output OpenAPI 3.0 JSON file")
	flag.Parse()

	n, err := generate(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view2ts: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d schemas)\n", *out, n)
}

// generate builds the OpenAPI document and writes it to out. It returns the number of schemas written.
func generate(out string) (int, error) {
	all := viewv1alpha1.GetOpenAPIDefinitions(spec.MustCreateRef)

	closure, err := collectClosure(all, rootModels)
	if err != nil {
		return 0, err
	}
	shortNames := buildShortNames(all)

	schemas := make(map[string]any, len(closure))
	for name := range closure {
		raw, err := json.Marshal(all[name].Schema)
		if err != nil {
			return 0, fmt.Errorf("marshal schema %q: %w", name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			return 0, fmt.Errorf("unmarshal schema %q: %w", name, err)
		}
		if schema == nil {
			schema = map[string]any{}
		}
		sanitizeSchema(schema)
		rewriteRefs(schema, shortNames)

		short := shortNames[name]
		if rootSchemaNames[short] {
			postProcessRootSchema(schema)
		}
		schemas[short] = schema
	}

	doc := map[string]any{
		"openapi": "3.0.0",
		"info": map[string]any{
			"title":   "view.promoter.argoproj.io",
			"version": "v1alpha1",
		},
		"components": map[string]any{
			"schemas": schemas,
		},
	}
	if err := writeJSON(out, doc); err != nil {
		return 0, err
	}
	return len(schemas), nil
}

// buildShortNames maps every model name to the name its schema gets in the document: the last dot-separated segment
// when it is unique across all definitions, else the full name with dots replaced by underscores.
func buildShortNames(all map[string]common.OpenAPIDefinition) map[string]string {
	counts := make(map[string]int, len(all))
	for name := range all {
		counts[shortName(name)]++
	}
	names := make(map[string]string, len(all))
	for name := range all {
		short := shortName(name)
		if counts[short] > 1 {
			names[name] = strings.ReplaceAll(name, ".", "_")
			continue
		}
		names[name] = short
	}
	return names
}

// shortName returns the substring after the last dot of full, or full when it has no dot.
func shortName(full string) string {
	if i := strings.LastIndex(full, "."); i >= 0 {
		return full[i+1:]
	}
	return full
}

// collectClosure returns the names of the given roots and of every definition transitively referenced from them.
// Names that are not in all are ignored.
func collectClosure(all map[string]common.OpenAPIDefinition, roots []string) (map[string]struct{}, error) {
	closure := map[string]struct{}{}
	var visit func(name string) error
	visit = func(name string) error {
		if _, done := closure[name]; done {
			return nil
		}
		def, ok := all[name]
		if !ok {
			return nil
		}
		closure[name] = struct{}{}

		raw, err := json.Marshal(def.Schema)
		if err != nil {
			return fmt.Errorf("marshal schema %q: %w", name, err)
		}
		var generic any
		if err := json.Unmarshal(raw, &generic); err != nil {
			return fmt.Errorf("unmarshal schema %q: %w", name, err)
		}
		for _, ref := range findRefs(generic) {
			if err := visit(ref); err != nil {
				return err
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := visit(root); err != nil {
			return nil, err
		}
	}
	return closure, nil
}

// findRefs returns the model names of every $ref found anywhere in v.
func findRefs(v any) []string {
	var refs []string
	switch t := v.(type) {
	case map[string]any:
		for key, val := range t {
			if key == "$ref" {
				if s, ok := val.(string); ok {
					if name := refToModelName(s); name != "" {
						refs = append(refs, name)
					}
				}
				continue
			}
			refs = append(refs, findRefs(val)...)
		}
	case []any:
		for _, item := range t {
			refs = append(refs, findRefs(item)...)
		}
	}
	return refs
}

// refToModelName strips a leading "#/definitions/" or "#/components/schemas/" from ref.
func refToModelName(ref string) string {
	for _, prefix := range []string{"#/definitions/", "#/components/schemas/"} {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

// rewriteRefs points every $ref to a known model at #/components/schemas/<short name>.
func rewriteRefs(v any, shortNames map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		for key, val := range t {
			if key == "$ref" {
				if s, ok := val.(string); ok {
					if short, known := shortNames[refToModelName(s)]; known {
						t[key] = "#/components/schemas/" + short
					}
				}
				continue
			}
			rewriteRefs(val, shortNames)
		}
	case []any:
		for _, item := range t {
			rewriteRefs(item, shortNames)
		}
	}
}

// sanitizeSchema removes every x-kubernetes-* extension key at any depth.
func sanitizeSchema(v any) {
	switch t := v.(type) {
	case map[string]any:
		for key, val := range t {
			if strings.HasPrefix(key, "x-kubernetes-") {
				delete(t, key)
				continue
			}
			sanitizeSchema(val)
		}
	case []any:
		for _, item := range t {
			sanitizeSchema(item)
		}
	}
}

// postProcessRootSchema marks apiVersion, kind and metadata as required, keeping any existing required fields.
func postProcessRootSchema(schema map[string]any) {
	set := map[string]struct{}{}
	if existing, ok := schema["required"].([]any); ok {
		for _, r := range existing {
			if s, ok := r.(string); ok {
				set[s] = struct{}{}
			}
		}
	}
	for _, r := range requiredRootFields {
		set[r] = struct{}{}
	}
	required := make([]string, 0, len(set))
	for r := range set {
		required = append(required, r)
	}
	sort.Strings(required)
	schema["required"] = required
}

// writeJSON writes doc as indented JSON with a trailing newline, creating the parent directory.
func writeJSON(path string, doc map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}
	b = append(b, '\n')
	if err := os.WriteFile(path, b, 0o644); err != nil { //nolint:gosec // generated file meant to be readable
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}
