package utils

import (
	"fmt"
	"strings"
	"unicode"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// gateKind returns the Kind of a gate parent object, resolving it from the scheme when TypeMeta is empty.
// It panics when the kind cannot be determined.
func gateKind(parent client.Object) string {
	if kind := parent.GetObjectKind().GroupVersionKind().Kind; kind != "" {
		return kind
	}
	gvk, err := apiutil.GVKForObject(parent, GetScheme())
	if err != nil || gvk.Kind == "" {
		panic(fmt.Sprintf("unable to determine the kind of gate object %T: %v", parent, err))
	}
	return gvk.Kind
}

// pascalToKebab converts a PascalCase identifier to kebab-case, keeping acronyms together
// (e.g. ArgoCD -> argo-cd, WebRequest -> web-request).
func pascalToKebab(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prevLower := unicode.IsLower(runes[i-1])
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if prevLower || nextLower {
					b.WriteByte('-')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// gateStem returns the kebab-case gate stem of a parent, e.g. "timed" for a TimedCommitStatus.
func gateStem(parent client.Object) string {
	return pascalToKebab(strings.TrimSuffix(gateKind(parent), "CommitStatus"))
}

// CommitStatusGateLabelKeyForParent returns the label key that links a child CommitStatus to its gate parent,
// e.g. promoter.argoproj.io/argo-cd-commit-status.
func CommitStatusGateLabelKeyForParent(parent client.Object) string {
	return promoterv1alpha1.CommitStatusGateLabelPrefix + gateStem(parent) + "-commit-status"
}

// CommitStatusStandardLabels returns the labels every gate-owned CommitStatus carries.
func CommitStatusStandardLabels(parent client.Object, branch, commitStatusKey string) map[string]string {
	return StampInstanceIDLabel(map[string]string{
		CommitStatusGateLabelKeyForParent(parent): KubeSafeLabel(parent.GetName()),
		promoterv1alpha1.EnvironmentLabel:         KubeSafeLabel(branch),
		promoterv1alpha1.CommitStatusLabel:        commitStatusKey,
	})
}
