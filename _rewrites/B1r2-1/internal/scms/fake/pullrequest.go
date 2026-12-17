package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

var (
	// pullRequests holds every fake pull request, keyed by getMapKey. It is nil until the first Create.
	pullRequests map[string]pullRequestProviderState
	// mutexPR guards pullRequests.
	mutexPR sync.RWMutex

	// prCallCounts holds per-PullRequest-UID SCM call counters.
	prCallCounts = map[types.UID]pullRequestCallCounts{}
	// prCallCountsMu guards prCallCounts.
	prCallCountsMu sync.Mutex
)

// errPullRequestNotFound is returned when no fake pull request exists for the key.
var errPullRequestNotFound = errors.New("pull request not found")

// pullRequestCallCounts counts calls the controllers make to the fake SCM for one PullRequest.
type pullRequestCallCounts struct {
	findOpen         uint64
	update           uint64
	label            uint64
	mergeShaMismatch uint64
}

// pullRequestProviderState is one fake pull request.
type pullRequestProviderState struct {
	createdAt        time.Time
	id               string
	state            v1alpha1.PullRequestState
	mergedTargetSha  string
	labels           []string
	hideFromFindOpen bool
}

// PullRequest implements scms.PullRequestProvider against an in-memory store shared by all instances.
type PullRequest struct {
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewFakePullRequestProvider returns a fake pull request provider.
func NewFakePullRequestProvider(k8sClient client.Client) *PullRequest {
	return &PullRequest{k8sClient: k8sClient}
}

// recordPullRequestCall applies record to the call counters of the pull request's UID.
func recordPullRequestCall(pullRequest v1alpha1.PullRequest, record func(*pullRequestCallCounts)) {
	if pullRequest.UID == "" {
		return
	}
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	counts := prCallCounts[pullRequest.UID]
	record(&counts)
	prCallCounts[pullRequest.UID] = counts
}

// readPullRequestCallCount reads one counter of the UID; unknown UIDs read as zero.
func readPullRequestCallCount(uid types.UID, read func(pullRequestCallCounts) uint64) uint64 {
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	return read(prCallCounts[uid])
}

// ResetPullRequestCallCounts forgets all call counters of the UID.
func ResetPullRequestCallCounts(uid types.UID) {
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	delete(prCallCounts, uid)
}

// FindOpenCallCount returns how many times FindOpen was called for the UID.
func FindOpenCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.findOpen })
}

// UpdateCallCount returns how many times Update was called for the UID.
func UpdateCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.update })
}

// PullRequestSCMCallCount returns the sum of FindOpen and Update calls for the UID.
func PullRequestSCMCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.findOpen + c.update })
}

// LabelCallCount returns how many times AddLabels or RemoveLabels was called for the UID.
func LabelCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.label })
}

// MergeShaMismatchCount returns how many merges of the UID were refused because the source head did not match.
func MergeShaMismatchCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.mergeShaMismatch })
}

// mapKey returns the store key of a pull request in the repository owner/name.
func mapKey(pullRequest v1alpha1.PullRequest, owner, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s", owner, name, pullRequest.Spec.SourceBranch, pullRequest.Spec.TargetBranch)
}

// getMapKey returns the store key of a pull request in the repository owner/name.
func (pr *PullRequest) getMapKey(pullRequest v1alpha1.PullRequest, owner, name string) string {
	return mapKey(pullRequest, owner, name)
}

// getGitRepository resolves the GitRepository the pull request refers to.
func getGitRepository(ctx context.Context, k8sClient client.Client, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	return gitRepo, nil
}

// keyFor resolves the GitRepository and returns the repository owner, name and store key.
func (pr *PullRequest) keyFor(ctx context.Context, pullRequest v1alpha1.PullRequest) (owner, name, key string, err error) {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return "", "", "", err
	}
	owner, name = fakeRepoOwnerAndName(gitRepo)
	return owner, name, pr.getMapKey(pullRequest, owner, name), nil
}

// Create creates a new open fake pull request.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (id string, err error) {
	owner, name, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return "", err
	}

	hasCommits, err := pr.hasCommitsBetween(ctx, owner, name, base, head)
	if err != nil {
		return "", fmt.Errorf("failed to compare %s and %s: %w", base, head, err)
	}
	if !hasCommits {
		return "", fmt.Errorf("no commits between %s and %s", base, head)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		pullRequests = make(map[string]pullRequestProviderState)
	}
	if existing, ok := pullRequests[key]; ok && existing.state == v1alpha1.PullRequestOpen {
		return "", errors.New("pull request already exists and is open")
	}

	id = strconv.Itoa(len(pullRequests) + 1)
	pullRequests[key] = pullRequestProviderState{
		id:        id,
		state:     v1alpha1.PullRequestOpen,
		createdAt: time.Now(),
	}
	return id, nil
}

// hasCommitsBetween reports whether head has commits that base does not have on the test git server.
func (pr *PullRequest) hasCommitsBetween(ctx context.Context, owner, name, base, head string) (bool, error) {
	url := gitServerURL(owner, name)
	baseRef := "refs/heads/" + base
	headRef := "refs/heads/" + head

	out, err := pr.runGitCmd(ctx, "", "ls-remote", url, baseRef, headRef)
	if err != nil {
		return false, err
	}

	refs := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 2)
		if len(fields) != 2 {
			continue
		}
		refs[strings.TrimSpace(fields[1])] = strings.TrimSpace(fields[0])
	}
	baseSha, baseOk := refs[baseRef]
	headSha, headOk := refs[headRef]
	if !baseOk || !headOk {
		return true, nil
	}
	if baseSha == headSha {
		return false, nil
	}

	dir, err := os.MkdirTemp("", "*")
	if err != nil {
		return false, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if _, err := pr.runGitCmd(ctx, dir, "init", "--bare", "."); err != nil {
		return false, err
	}
	if _, err := pr.runGitCmd(ctx, dir, "fetch", "--filter=blob:none", url,
		"+"+baseRef+":refs/base", "+"+headRef+":refs/head"); err != nil {
		return false, err
	}
	count, err := pr.runGitCmd(ctx, dir, "rev-list", "--count", "refs/base..refs/head")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(count) != "0", nil
}

// Update counts the call and otherwise does nothing.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.update++ })
	return nil
}

// Close marks the fake pull request closed.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	if pullRequest.Status.ID == "" {
		return errors.New("cannot close pull request: status.id is empty")
	}
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return errPullRequestNotFound
	}
	pullRequests[key] = pullRequestProviderState{
		id:        entry.id,
		state:     v1alpha1.PullRequestClosed,
		createdAt: entry.createdAt,
		labels:    entry.labels,
	}
	return nil
}

// Merge merges the source branch into the target branch on the test git server and marks the fake pull request merged.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	if pullRequest.Status.ID == "" {
		return scms.MergeResult{}, errors.New("pull request ID is empty, cannot merge")
	}

	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		panic("could not make temp dir for repo server")
	}
	defer func() { _ = os.RemoveAll(gitPath) }()

	owner, name, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	url := gitServerURL(owner, name)
	sourceBranch := pullRequest.Spec.SourceBranch
	targetBranch := pullRequest.Spec.TargetBranch

	if _, err := pr.runGitCmd(ctx, gitPath, "clone", "--verbose", "--progress", "--filter=blob:none", "-b", targetBranch, url, "."); err != nil {
		return scms.MergeResult{}, err
	}
	if _, err := pr.runGitCmd(ctx, gitPath, "config", "user.name", "GitOps Promoter"); err != nil {
		return scms.MergeResult{}, err
	}
	if _, err := pr.runGitCmd(ctx, gitPath, "config", "user.email", "GitOpsPromoter@argoproj.io"); err != nil {
		return scms.MergeResult{}, err
	}
	if _, err := pr.runGitCmd(ctx, gitPath, "config", "pull.rebase", "false"); err != nil {
		return scms.MergeResult{}, err
	}
	if _, err := pr.runGitCmd(ctx, gitPath, "fetch", "--all"); err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to fetch all: %w", err)
	}

	sourceSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+sourceBranch)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of source branch: %w", err)
	}
	sourceSha = strings.TrimSpace(sourceSha)
	if sourceSha != pullRequest.Spec.MergeSha {
		recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.mergeShaMismatch++ })
		return scms.MergeResult{}, fmt.Errorf("source branch HEAD SHA %q does not match expected merge SHA %q", sourceSha, pullRequest.Spec.MergeSha)
	}

	beforeSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+targetBranch)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of target branch before merge: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	if _, err := pr.runGitCmd(ctx, gitPath, "merge", "--no-ff", "origin/"+sourceBranch, "-m", pullRequest.Spec.Commit.Message); err != nil {
		return scms.MergeResult{}, err
	}
	mergedTargetSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get merged target SHA: %w", err)
	}
	mergedTargetSha = strings.TrimSpace(mergedTargetSha)
	if _, err := pr.runGitCmd(ctx, gitPath, "push"); err != nil {
		return scms.MergeResult{}, err
	}
	logger.V(4).Info("Merged fake pull request", "id", pullRequest.Status.ID, "mergedTargetSha", mergedTargetSha)

	pr.sendWebhook(ctx, pullRequest, beforeSha)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return scms.MergeResult{}, errPullRequestNotFound
	}
	pullRequests[key] = pullRequestProviderState{
		id:              entry.id,
		state:           v1alpha1.PullRequestMerged,
		createdAt:       entry.createdAt,
		labels:          entry.labels,
		mergedTargetSha: mergedTargetSha,
	}
	return scms.MergeResult{CommitSHA: mergedTargetSha}, nil
}

// FindOpen reports the open fake pull request for the branch pair, if any. It never returns an error.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.findOpen++ })

	found, id, createdAt, labels := pr.findOpen(ctx, pullRequest)
	if !found {
		return scms.FindOpenResult{}, nil
	}
	return scms.FindOpenResult{
		Found:          true,
		ID:             id,
		CreationTime:   createdAt,
		SCMLabels:      labels,
		LabelsReported: true,
	}, nil
}

// findOpen looks up the open, visible fake pull request for the branch pair.
func (pr *PullRequest) findOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (bool, string, time.Time, []string) {
	logger := log.FromContext(ctx)

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	if pullRequests == nil {
		return false, "", time.Time{}, nil
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		logger.Error(err, "failed to get GitRepository")
		return false, "", time.Time{}, nil
	}
	owner, name := fakeRepoOwnerAndName(gitRepo)

	entry, ok := pullRequests[pr.getMapKey(pullRequest, owner, name)]
	if !ok || entry.state != v1alpha1.PullRequestOpen || entry.hideFromFindOpen {
		return false, "", time.Time{}, nil
	}
	return true, entry.id, entry.createdAt, slices.Clone(entry.labels)
}

// Get returns the fake pull request whose ID matches status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok || entry.id != pullRequest.Status.ID {
		return scms.GetPullRequestResult{}, nil
	}
	result := scms.GetPullRequestResult{
		Found: true,
		State: entry.state,
	}
	if entry.state == v1alpha1.PullRequestMerged {
		result.MergedTargetSHA = entry.mergedTargetSha
	}
	return result, nil
}

// GetUrl returns the URL of the fake pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	owner, name, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return "", err
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return "", errPullRequestNotFound
	}
	return fmt.Sprintf("http://localhost:%d/%s/%s/pull/%s", gitServerBasePort, owner, name, entry.id), nil
}

// AddLabels adds labels to the fake pull request, skipping ones already present.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return errPullRequestNotFound
	}
	labels := slices.Clone(entry.labels)
	for _, label := range labelNames {
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	entry.labels = labels
	pullRequests[key] = entry
	return nil
}

// RemoveLabels removes labels from the fake pull request. A missing pull request is not an error.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return nil
	}
	entry.labels = slices.DeleteFunc(slices.Clone(entry.labels), func(label string) bool {
		return slices.Contains(labelNames, label)
	})
	pullRequests[key] = entry
	return nil
}

// GetRecordedState returns whether a fake pull request exists for the branch pair and, if so, its state and ID.
func (pr *PullRequest) GetRecordedState(ctx context.Context, pullRequest v1alpha1.PullRequest) (exists bool, state v1alpha1.PullRequestState, id string, err error) {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return false, "", "", err
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return false, "", "", nil
	}
	return true, entry.state, entry.id, nil
}

// SetHideFromFindOpen makes FindOpen ignore (or stop ignoring) the fake pull request.
func (pr *PullRequest) SetHideFromFindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest, hide bool) error {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return errPullRequestNotFound
	}
	entry.hideFromFindOpen = hide
	pullRequests[key] = entry
	return nil
}

// MarkMergedExternally marks the fake pull request merged at mergedTargetSha without touching git.
func (pr *PullRequest) MarkMergedExternally(ctx context.Context, pullRequest v1alpha1.PullRequest, mergedTargetSha string) error {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return errPullRequestNotFound
	}
	pullRequests[key] = pullRequestProviderState{
		id:              entry.id,
		state:           v1alpha1.PullRequestMerged,
		createdAt:       entry.createdAt,
		labels:          entry.labels,
		mergedTargetSha: mergedTargetSha,
	}
	return nil
}

// DeletePullRequest removes the fake pull request from the store. A missing pull request is not an error.
func (pr *PullRequest) DeletePullRequest(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return err
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return nil
	}
	delete(pullRequests, key)
	return nil
}

// GetAppliedLabels returns a copy of the fake pull request's labels, or nil when it does not exist.
func (pr *PullRequest) GetAppliedLabels(ctx context.Context, pullRequest v1alpha1.PullRequest) ([]string, error) {
	_, _, key, err := pr.keyFor(ctx, pullRequest)
	if err != nil {
		return nil, err
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return nil, nil
	}
	return slices.Clone(entry.labels), nil
}

// SetScmLabels replaces the labels of the fake pull request, simulating labels changed on the SCM by someone else.
func SetScmLabels(ctx context.Context, k8sClient client.Client, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	gitRepo, err := getGitRepository(ctx, k8sClient, pullRequest)
	if err != nil {
		return err
	}
	owner, name := fakeRepoOwnerAndName(gitRepo)
	key := mapKey(pullRequest, owner, name)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return errPullRequestNotFound
	}
	entry.labels = slices.Clone(labelNames)
	pullRequests[key] = entry
	return nil
}

// sendWebhook posts a GitHub-style push event for the target branch to the test suite's webhook receiver.
// Failures are only printed.
func (pr *PullRequest) sendWebhook(ctx context.Context, pullRequest v1alpha1.PullRequest, beforeSha string) {
	payload := pr.buildGitHubWebhookPayload(beforeSha, "refs/heads/"+pullRequest.Spec.TargetBranch)
	url := fmt.Sprintf("http://localhost:%d/", constants.WebhookReceiverPort+ginkgo.GinkgoParallelProcess())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(payload))
	if err != nil {
		fmt.Printf("fake scm: failed to create webhook request: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", fmt.Sprintf("pr-merge-delivery-%d", time.Now().Unix()))

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Printf("fake scm: failed to send webhook: %v\n", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		fmt.Printf("fake scm: webhook receiver returned unexpected status code %d\n", resp.StatusCode)
	}
}

// buildGitHubWebhookPayload returns the JSON body of a GitHub push event.
func (pr *PullRequest) buildGitHubWebhookPayload(beforeSha, ref string) string {
	payload := map[string]any{
		"before": beforeSha,
		"pusher": map[string]any{
			"name": "fake-scm",
		},
		"ref": ref,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		// A map of strings always marshals.
		return "{}"
	}
	return string(data)
}

// runGitCmd runs git with args in gitPath and returns its stdout.
func (pr *PullRequest) runGitCmd(ctx context.Context, gitPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = gitPath
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0"}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start git command: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		if strings.Contains(stderr.String(), "already exists and is not an empty directory") ||
			strings.Contains(stdout.String(), "nothing to commit, working tree clean") {
			return stdout.String(), nil
		}
		return "", fmt.Errorf("failed to run git command: %s", stderr.String())
	}
	return stdout.String(), nil
}
