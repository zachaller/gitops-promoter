package scmserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("parse duration %q: %w", string(b), err)
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("parse duration %q: %w", s, err)
		}
		d.Duration = v
		return nil
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		d.Duration = time.Duration(n)
		return nil
	}
	if f, err := strconv.ParseFloat(string(b), 64); err == nil {
		d.Duration = time.Duration(f)
		return nil
	}
	return errors.New(`duration must be a string such as "1s" or a number of nanoseconds`)
}

// zeroSHA is the all-zero object name used for created or deleted refs.
const zeroSHA = "0000000000000000000000000000000000000000"
