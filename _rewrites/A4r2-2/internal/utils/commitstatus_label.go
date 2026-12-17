package utils

import (
	"fmt"
	"strings"
	"unicode"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// gateKind returns the Kind of a gate parent object, from its TypeMeta or, when unset, from the scheme.
// It panics when the kind cannot be resolved.
func gateKind(parent client.Object) string {
	if kind := parent.GetObjectKind().GroupVersionKind().Kind; kind != "" {
		return kind
	}
	gvk, err := apiutil.GVKForObject(parent, GetScheme())
	if err != nil {
		panic(fmt.Sprintf("failed to resolve kind of gate parent %T: %v", parent, err))
	}
	return gvk.Kind
}

// gateKebabStem returns the gate kind without its "CommitStatus" suffix, converted to kebab-case
// (e.g. ArgoCDCommitStatus -> argo-cd).
func gateKebabStem(parent client.Object) string {
	return pascalToKebab(strings.TrimSuffix(gateKind(parent), "CommitStatus"))
}

// pascalToKebab converts a PascalCase identifier to kebab-case. An upper-case letter after the first position is
// preceded by a dash when the previous character is lower-case or the next one is lower-case.
func pascalToKebab(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CommitStatusGateLabelKeyForParent returns the label key that links a CommitStatus to its gate parent,
// e.g. promoter.argoproj.io/argo-cd-commit-status.
func CommitStatusGateLabelKeyForParent(parent client.Object) string {
	return promoterv1alpha1.CommitStatusGateLabelPrefix + gateKebabStem(parent) + "-commit-status"
}

// CommitStatusStandardLabels returns the labels every gate-owned CommitStatus carries.
func CommitStatusStandardLabels(parent client.Object, branch, commitStatusKey string) map[string]string {
	return StampInstanceIDLabel(map[string]string{
		CommitStatusGateLabelKeyForParent(parent): KubeSafeLabel(parent.GetName()),
		promoterv1alpha1.EnvironmentLabel:         KubeSafeLabel(branch),
		promoterv1alpha1.CommitStatusLabel:        commitStatusKey,
	})
}
