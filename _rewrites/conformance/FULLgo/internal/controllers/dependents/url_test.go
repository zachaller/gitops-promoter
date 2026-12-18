package dependents

import (
	"testing"

	"promoter/api/v1alpha1"
)

func TestURL(t *testing.T) {
	d := &v1alpha1.DependentsSuccessfulCommitStatus{}
	d.Spec.URL.Template = `https://example.com/ui?env={{ .Environment }}{{ if .DependsOnQuery }}&{{ .DependsOnQuery }}{{ end }}`
	s, err := renderURL(d, &urlData{DependentsSuccessfulCommitStatus: d, PromotionStrategy: &v1alpha1.PromotionStrategy{}, Environment: "environment/staging", DependsOn: []string{"environment/development"}, DependsOnQuery: "env=environment%2Fdevelopment"})
	if err != nil || s != "https://example.com/ui?env=environment/staging&env=environment%2Fdevelopment" {
		t.Fatal(s, err)
	}
}
