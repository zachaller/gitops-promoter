package github

import (
	"context"
	"net/http"
	"time"

	"github.com/google/go-github/v93/github"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
)

// ApplyHTTPAuth returns a RoundTripper that authenticates requests as the GitHub App installation
// that serves gitRepo.
func ApplyHTTPAuth(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, gitRepo *v1alpha1.GitRepository) (http.RoundTripper, error) {
	spec := scmProvider.GetSpec()

	org := ""
	if spec != nil && spec.GitHub != nil && spec.GitHub.InstallationID == 0 && gitRepo != nil && gitRepo.Spec.GitHub != nil {
		org = gitRepo.Spec.GitHub.Owner
	}

	_, itr, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}

	if domain := githubDomain(scmProvider); domain != "" {
		_, baseURL, _ := getUrls(domain)
		itr.BaseURL = baseURL
	}

	return itr, nil
}

// getRateLimitMetrics converts go-github's Rate to metrics.RateLimit.
func getRateLimitMetrics(rate github.Rate) *metrics.RateLimit {
	return &metrics.RateLimit{
		Limit:          rate.Limit,
		Remaining:      rate.Remaining,
		ResetRemaining: time.Until(rate.Reset.Time),
	}
}
