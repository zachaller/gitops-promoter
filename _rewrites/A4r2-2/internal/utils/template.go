package utils

import (
	"bytes"
	"fmt"
	"net/url"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
)

// sanitizedFuncMap is the slim-sprig generic function map without functions that read the environment or
// perform network lookups, plus urlQueryEscape.
var sanitizedFuncMap = buildSanitizedFuncMap()

func buildSanitizedFuncMap() template.FuncMap {
	funcs := sprig.GenericFuncMap()
	delete(funcs, "env")
	delete(funcs, "expandenv")
	delete(funcs, "getHostByName")
	funcs["urlQueryEscape"] = url.QueryEscape
	return funcs
}

// RenderStringTemplate renders templateStr with data using the sanitized function map. Each option is passed to
// template.Option (e.g. "missingkey=zero").
func RenderStringTemplate(templateStr string, data any, options ...string) (string, error) {
	tmpl, err := template.New("").Funcs(sanitizedFuncMap).Parse(templateStr)
	if err != nil {
		return "", fmt.Errorf("failed to parse template: %w", err)
	}
	for _, option := range options {
		tmpl.Option(option)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}
	return buf.String(), nil
}
