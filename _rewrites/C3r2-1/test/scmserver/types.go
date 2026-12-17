package scmserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Provider identifies an SCM provider impersonated by the server.
type Provider string

// The providers the server impersonates.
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
	for _, candidate := range AllProviders {
		if candidate == p {
			return true
		}
	}
	return false
}

// String returns string(p).
func (p Provider) String() string {
	return string(p)
}

// Duration is a time.Duration that marshals to/from JSON as a Go duration string such as "1.5s".
type Duration struct{ time.Duration }

// D wraps d in a Duration.
func D(d time.Duration) Duration {
	return Duration{Duration: d}
}

// MarshalJSON encodes the duration as a JSON string such as "1.5s".
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// UnmarshalJSON accepts a duration string parsed by time.ParseDuration or a JSON number of nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("parse duration %q: %w", string(b), err)
		}
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("parse duration %q: %w", s, err)
		}
		d.Duration = parsed
		return nil
	}
	if len(b) > 0 && (b[0] == '-' || (b[0] >= '0' && b[0] <= '9')) {
		var n json.Number
		if err := json.Unmarshal(b, &n); err == nil {
			if i, err := n.Int64(); err == nil {
				d.Duration = time.Duration(i)
				return nil
			}
			if f, err := n.Float64(); err == nil {
				d.Duration = time.Duration(f)
				return nil
			}
		}
	}
	return errors.New(`duration must be a string such as "1s" or a number of nanoseconds`)
}
