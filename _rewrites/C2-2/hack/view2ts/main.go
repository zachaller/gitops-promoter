// Command view2ts writes a minimal OpenAPI 3.0 document containing the schemas
// reachable from the view API's PromotionStrategyDetails and
// PromotionStrategyDetailsList types. The document is consumed by
// ui/codegen/generate.mjs (openapi-typescript) to generate the UI's TypeScript
// types.
//
// Usage:
//
//	go run ./hack/view2ts -o hack/view2ts/dist/view.openapi.json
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

func main() {
	out := flag.String("o", "hack/view2ts/dist/view.openapi.json", "output OpenAPI 3.0 JSON file")
	flag.Parse()

	n, err := run(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view2ts: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d schemas)\n", *out, n)
}

// run builds the OpenAPI document and writes it to out. It returns the number of schemas written.
func run(out string) (int, error) {
	all := viewv1alpha1.GetOpenAPIDefinitions(spec.MustCreateRef)

	closure, err := collectClosure(all, rootModels)
	if err != nil {
		return 0, err
	}
	shortNames := buildShortNames(all)

	schemas := make(map[string]any, len(closure))
	for name := range closure {
		def := all[name]
		raw, err := json.Marshal(def.Schema)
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
		if short == "PromotionStrategyDetails" || short == "PromotionStrategy" {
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

// buildShortNames maps every model name to the name its schema is published under: the
// last dot-separated segment when that is unique across all definitions, else the full
// name with dots replaced by underscores.
func buildShortNames(all map[string]common.OpenAPIDefinition) map[string]string {
	counts := map[string]int{}
	for full := range all {
		counts[shortName(full)]++
	}
	names := make(map[string]string, len(all))
	for full := range all {
		short := shortName(full)
		if counts[short] == 1 {
			names[full] = short
		} else {
			names[full] = strings.ReplaceAll(full, ".", "_")
		}
	}
	return names
}

// shortName returns the substring after the last ".".
func shortName(full string) string {
	if i := strings.LastIndex(full, "."); i >= 0 {
		return full[i+1:]
	}
	return full
}

// collectClosure returns the set of model names reachable from roots through $ref links.
// Names not present in all are ignored.
func collectClosure(all map[string]common.OpenAPIDefinition, roots []string) (map[string]struct{}, error) {
	closure := map[string]struct{}{}
	var visit func(name string) error
	visit = func(name string) error {
		if _, seen := closure[name]; seen {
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
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("unmarshal schema %q: %w", name, err)
		}
		for _, ref := range findRefs(v) {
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

// findRefs returns the model names of every "$ref" string found anywhere in v.
func findRefs(v any) []string {
	var refs []string
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				val := t[k]
				if k == "$ref" {
					if s, ok := val.(string); ok {
						if name := refToModelName(s); name != "" {
							refs = append(refs, name)
						}
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(v)
	return refs
}

// refToModelName strips a "#/definitions/" or "#/components/schemas/" prefix from ref.
func refToModelName(ref string) string {
	for _, prefix := range []string{"#/definitions/", "#/components/schemas/"} {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

// rewriteRefs points every "$ref" to a known model at #/components/schemas/<short name>.
func rewriteRefs(v any, shortNames map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if k == "$ref" {
				if s, ok := val.(string); ok {
					if short, ok := shortNames[refToModelName(s)]; ok {
						t[k] = "#/components/schemas/" + short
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

// sanitizeSchema removes every "x-kubernetes-*" key at any depth.
func sanitizeSchema(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if strings.HasPrefix(k, "x-kubernetes-") {
				delete(t, k)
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

// postProcessRootSchema marks apiVersion, kind and metadata as required so the generated
// TypeScript types have them as non-optional fields.
func postProcessRootSchema(schema map[string]any) {
	set := map[string]struct{}{"apiVersion": {}, "kind": {}, "metadata": {}}
	if existing, ok := schema["required"].([]any); ok {
		for _, r := range existing {
			if s, ok := r.(string); ok {
				set[s] = struct{}{}
			}
		}
	}
	required := make([]string, 0, len(set))
	for s := range set {
		required = append(required, s)
	}
	sort.Strings(required)
	schema["required"] = required
}

// writeJSON writes doc as indented JSON, followed by a newline, to path.
func writeJSON(path string, doc map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}
