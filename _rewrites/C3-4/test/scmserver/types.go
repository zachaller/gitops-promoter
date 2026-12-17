package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Provider identifies an SCM provider impersonated by the server.
type Provider string

// Providers impersonated by the server.
const (
	GitHub              Provider = "github"
	GitLab              Provider = "gitlab"
	AzureDevOps         Provider = "azuredevops"
	BitbucketCloud      Provider = "bitbucket"
	Gitea               Provider = "gitea"
	Forgejo             Provider = "forgejo"
	BitbucketDataCenter Provider = "bitbucketdatacenter"
)

// AllProviders lists every provider in this exact, stable order.
var AllProviders = []Provider{GitHub, GitLab, AzureDevOps, BitbucketCloud, Gitea, Forgejo, BitbucketDataCenter}

// Valid reports whether p is one of AllProviders.
func (p Provider) Valid() bool {
	for _, q := range AllProviders {
		if p == q {
			return true
		}
	}
	return false
}

// String returns the provider name.
func (p Provider) String() string { return string(p) }

// Duration is a time.Duration that marshals to/from JSON as a Go duration string.
type Duration struct{ time.Duration }

// D wraps a time.Duration.
func D(d time.Duration) Duration { return Duration{Duration: d} }

// MarshalJSON renders the duration as a string such as "1.5s".
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// UnmarshalJSON accepts a duration string or a number of nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("parse duration: %w", err)
	}
	switch val := v.(type) {
	case string:
		parsed, err := time.ParseDuration(val)
		if err != nil {
			return fmt.Errorf("parse duration %q: %w", val, err)
		}
		d.Duration = parsed
		return nil
	case float64:
		d.Duration = time.Duration(val)
		return nil
	default:
		return errors.New(`duration must be a string such as "1s" or a number of nanoseconds`)
	}
}
