package utils

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// gateLabelPrefix prefixes every gate label key.
const gateLabelPrefix = "promoter.argoproj.io/"

// gateKind returns the Kind of a gate parent object, from its TypeMeta or, when unset, from the scheme.
func gateKind(parent client.Object) string {
	if kind := parent.GetObjectKind().GroupVersionKind().Kind; kind != "" {
		return kind
	}
	gvk, err := apiutil.GVKForObject(parent, GetScheme())
	if err != nil || gvk.Kind == "" {
		panic(fmt.Sprintf("unable to resolve the kind of gate parent %T: %v", parent, err))
	}
	return gvk.Kind
}

// gateKebabStem returns the parent's Kind without the "CommitStatus" suffix in kebab-case
// (e.g. ArgoCDCommitStatus -> argo-cd, WebRequestCommitStatus -> web-request).
func gateKebabStem(parent client.Object) string {
	return pascalToKebab(strings.TrimSuffix(gateKind(parent), "CommitStatus"))
}

// pascalToKebab converts a PascalCase identifier to kebab-case. An upper-case letter after the first
// character is preceded by '-' when the previous character is lower-case or the next one is lower-case.
func pascalToKebab(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prevLower := unicode.IsLower(runes[i-1])
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if prevLower || nextLower {
					b.WriteRune('-')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CommitStatusResourceName returns the name of the CommitStatus a gate parent creates for branch.
func CommitStatusResourceName(_ context.Context, parent client.Object, branch string) string {
	return KubeSafeUniqueName(parent.GetName() + "-" + branch + "-" + gateKebabStem(parent))
}

// CommitStatusGateLabelKeyForParent returns the label key identifying CommitStatuses owned by a gate of
// parent's kind (e.g. promoter.argoproj.io/argo-cd-commit-status).
func CommitStatusGateLabelKeyForParent(parent client.Object) string {
	return gateLabelPrefix + gateKebabStem(parent) + "-commit-status"
}

// CommitStatusStandardLabels returns the labels every gate-owned CommitStatus carries.
func CommitStatusStandardLabels(parent client.Object, branch, commitStatusKey string) map[string]string {
	return StampInstanceIDLabel(map[string]string{
		CommitStatusGateLabelKeyForParent(parent): KubeSafeLabel(parent.GetName()),
		promoterv1alpha1.EnvironmentLabel:         KubeSafeLabel(branch),
		promoterv1alpha1.CommitStatusLabel:        commitStatusKey,
	})
}
