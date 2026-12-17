package scmserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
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

// String returns string(p).
func (p Provider) String() string { return string(p) }

// Duration is a time.Duration that marshals to/from JSON as a Go duration string.
type Duration struct{ time.Duration }

// D wraps d in a Duration.
func D(d time.Duration) Duration { return Duration{Duration: d} }

// MarshalJSON encodes the duration as a JSON string such as "1.5s".
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// UnmarshalJSON accepts a duration string or a JSON number of nanoseconds.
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
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		if i, err := n.Int64(); err == nil {
			d.Duration = time.Duration(i)
			return nil
		}
		if f, err := n.Float64(); err == nil {
			d.Duration = time.Duration(f)
			return nil
		}
	}
	return errors.New(`duration must be a string such as "1s" or a number of nanoseconds`)
}

// zeroSHA is the all-zero object ID used for created and deleted refs.
const zeroSHA = "0000000000000000000000000000000000000000"

// Pull request states.
const (
	stateOpen   = "open"
	stateClosed = "closed"
	stateMerged = "merged"
)

// repo is a hosted repository: a bare git repository plus metadata. Fields other than gitMu are guarded by the
// store mutex.
type repo struct {
	createdAt     time.Time
	protection    map[string][]string // target branch -> required contexts
	gitMu         *sync.Mutex         // serializes ref read-modify-write operations on this repository
	parent        *repo               // GitHub fork parent
	provider      Provider
	owner         string
	project       string
	name          string
	defaultBranch string
	uuid          string
	projectUUID   string
	dir           string // absolute path of the bare repository
	relDir        string // path relative to DataDir
	labels        []*repoLabel
	id            int64
	nextPRNumber  int
	archived      bool
	deleted       bool
}

// fullName returns owner/name, or org/project/name for Azure DevOps.
func (r *repo) fullName() string {
	if r.provider == AzureDevOps {
		return r.owner + "/" + r.project + "/" + r.name
	}
	return r.owner + "/" + r.name
}

// root returns the root of r's fork network.
func (r *repo) root() *repo {
	cur := r
	for i := 0; cur.parent != nil && i < 1000; i++ {
		cur = cur.parent
	}
	return cur
}

// depth returns the number of parents above r.
func (r *repo) depth() int {
	n := 0
	for cur := r; cur.parent != nil && n < 1000; cur = cur.parent {
		n++
	}
	return n
}

// repoLabel is a repository label (GitHub, GitLab, Gitea/Forgejo).
type repoLabel struct {
	name        string
	color       string
	description string
	id          int64
}

// iteration is an Azure DevOps pull request iteration.
type iteration struct {
	created time.Time
	reason  string
	head    string
	base    string
	id      int
}

// prStatus is an Azure DevOps pull request status.
type prStatus struct {
	created     time.Time
	state       string
	description string
	targetURL   string
	name        string
	genre       string
	id          int
	iterationID int
}

// completion is a queued Azure DevOps completion.
type completion struct {
	requestedAt  time.Time
	dueAt        time.Time
	author       string
	strategy     string
	message      string
	expectedHead string
	options      map[string]any
}

// asyncMerge is a pending Bitbucket Cloud asynchronous merge task.
type asyncMerge struct {
	dueAt    time.Time
	task     string
	author   string
	strategy string
	message  string
}

// mergeTask records the outcome of a Bitbucket Cloud merge task.
type mergeTask struct {
	failure string
	prID    int64
	done    bool
}

// pullRequest is the server state for a PR/MR. Guarded by the store mutex.
type pullRequest struct {
	createdAt             time.Time
	updatedAt             time.Time
	mergeableAt           time.Time
	hiddenUntil           time.Time
	closedAt              *time.Time
	mergedAt              *time.Time
	completionRequestedAt *time.Time
	completion            *completion
	asyncMerge            *asyncMerge
	title                 string
	body                  string
	source                string
	target                string
	author                string
	state                 string
	headSHA               string
	baseSHA               string
	previewMergeSHA       string
	mergeCommitSHA        string
	squashCommitSHA       string
	completionFailure     string
	labels                []string
	iterations            []iteration
	prStatuses            []prStatus
	id                    int64
	repoID                int64
	number                int
	version               int
	conflicts             bool
	squashed              bool
	mergeScheduled        bool
	closeSourceBranch     bool
}

// commitStatus is one commit status, build status or check run.
type commitStatus struct {
	createdAt   time.Time
	updatedAt   time.Time
	startedAt   *time.Time
	completedAt *time.Time
	output      map[string]any
	kind        string // statusKind*
	sha         string
	context     string
	genre       string
	state       string
	description string
	targetURL   string
	status      string
	conclusion  string
	externalID  string
	ref         string
	parent      string
	buildNumber string
	duration    *int64
	testResults any
	name        string
	id          int64
	repoID      int64
}

// Commit status kinds.
const (
	statusKindStatus = "status" // GitHub/Gitea/GitLab/Azure commit status
	statusKindCheck  = "check"  // GitHub check run
	statusKindBuild  = "build"  // Bitbucket build status
	statusKindLegacy = "legacy" // Bitbucket Data Center legacy build status
)

// principal is the authenticated caller.
type principal struct {
	name           string
	key            string
	installationID int64
	appID          int64
}
