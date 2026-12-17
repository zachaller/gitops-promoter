package utils

import (
	"bytes"
	"fmt"
	"net/url"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
)

// sanitizedFuncMap is the slim-sprig generic function map without functions that read the environment or
// the network, plus urlQueryEscape.
var sanitizedFuncMap = func() template.FuncMap {
	funcs := sprig.GenericFuncMap()
	delete(funcs, "env")
	delete(funcs, "expandenv")
	delete(funcs, "getHostByName")
	funcs["urlQueryEscape"] = url.QueryEscape
	return template.FuncMap(funcs)
}()

// RenderStringTemplate renders templateStr with data. Each option is passed to template.Option
// (e.g. "missingkey=error").
func RenderStringTemplate(templateStr string, data any, options ...string) (string, error) {
	tmpl, err := template.New("").Funcs(sanitizedFuncMap).Parse(templateStr)
	if err != nil {
		return "", fmt.Errorf("failed to parse template: %w", err)
	}
	for _, option := range options {
		tmpl = tmpl.Option(option)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}
	return buf.String(), nil
}
