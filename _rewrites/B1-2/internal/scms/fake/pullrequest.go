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

// errPullRequestNotFound is returned when no entry exists for a pull request's key.
var errPullRequestNotFound = errors.New("pull request not found")

var (
	// pullRequests holds every fake pull request, keyed by "<owner>/<name>/<source>/<target>". It is nil until
	// the first Create.
	pullRequests map[string]pullRequestProviderState
	mutexPR      sync.RWMutex

	prCallCounts   = map[types.UID]pullRequestCallCounts{}
	prCallCountsMu sync.Mutex
)

// pullRequestCallCounts counts SCM calls made for one PullRequest object.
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

// PullRequest implements scms.PullRequestProvider with an in-memory store. All instances share the package state.
type PullRequest struct {
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewFakePullRequestProvider returns a fake pull request provider.
func NewFakePullRequestProvider(k8sClient client.Client) *PullRequest {
	return &PullRequest{k8sClient: k8sClient}
}

// recordPullRequestCall applies record to the call counters of the pull request's UID. It does nothing
// when the UID is empty.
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

// readPullRequestCallCount reads one counter of the given UID; unknown UIDs read 0.
func readPullRequestCallCount(uid types.UID, read func(pullRequestCallCounts) uint64) uint64 {
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	counts, ok := prCallCounts[uid]
	if !ok {
		return 0
	}
	return read(counts)
}

// ResetPullRequestCallCounts forgets every call counter of the given UID.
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

// PullRequestSCMCallCount returns the number of FindOpen plus Update calls for the UID.
func PullRequestSCMCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.findOpen + c.update })
}

// LabelCallCount returns how many times AddLabels or RemoveLabels was called for the UID.
func LabelCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.label })
}

// MergeShaMismatchCount returns how many merges were refused because the source head did not match the merge SHA.
func MergeShaMismatchCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.mergeShaMismatch })
}

// getGitRepository resolves the GitRepository referenced by the pull request.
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

// fakeOwnerAndName returns the fake owner and name of the repository.
func fakeOwnerAndName(gitRepo *v1alpha1.GitRepository) (string, string) {
	if gitRepo.Spec.Fake == nil {
		return "", ""
	}
	return gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name
}

// repoKey returns the map key of the pull request in the given repository.
func (pr *PullRequest) repoKey(pullRequest v1alpha1.PullRequest, gitRepo *v1alpha1.GitRepository) string {
	owner, name := fakeOwnerAndName(gitRepo)
	return pr.getMapKey(pullRequest, owner, name)
}

// getMapKey returns "<owner>/<name>/<source>/<target>".
func (pr *PullRequest) getMapKey(pullRequest v1alpha1.PullRequest, owner, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s", owner, name, pullRequest.Spec.SourceBranch, pullRequest.Spec.TargetBranch)
}

// repoURL returns the URL of the repository on the test git server.
func repoURL(owner, name string) string {
	return fmt.Sprintf("http://localhost:%d/%s/%s", gitServerPort(), owner, name)
}

// Create records a new open pull request when the head branch has commits that the base branch lacks.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (id string, err error) {
	logger := log.FromContext(ctx)

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return "", err
	}
	owner, name := fakeOwnerAndName(gitRepo)

	hasCommits, err := pr.hasCommitsBetween(ctx, owner, name, base, head)
	if err != nil {
		return "", fmt.Errorf("failed to compare %s and %s: %w", base, head, err)
	}
	if !hasCommits {
		return "", fmt.Errorf("no commits between %s and %s", base, head)
	}

	key := pr.getMapKey(pullRequest, owner, name)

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
	logger.V(4).Info("fake pull request created", "key", key, "id", id, "title", title)
	return id, nil
}

// hasCommitsBetween reports whether head has commits that base does not. A missing branch counts as having commits.
func (pr *PullRequest) hasCommitsBetween(ctx context.Context, owner, name, base, head string) (bool, error) {
	url := repoURL(owner, name)
	baseRef := "refs/heads/" + base
	headRef := "refs/heads/" + head

	out, err := pr.runGitCmd(ctx, os.TempDir(), "ls-remote", url, baseRef, headRef)
	if err != nil {
		return false, err
	}

	shas := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		shas[strings.TrimSpace(ref)] = strings.TrimSpace(sha)
	}

	baseSha, baseOK := shas[baseRef]
	headSha, headOK := shas[headRef]
	if !baseOK || !headOK {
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

	if _, err = pr.runGitCmd(ctx, dir, "init", "--bare", "."); err != nil {
		return false, err
	}
	if _, err = pr.runGitCmd(ctx, dir, "fetch", "--filter=blob:none", url,
		"+"+baseRef+":refs/base", "+"+headRef+":refs/head"); err != nil {
		return false, err
	}
	count, err := pr.runGitCmd(ctx, dir, "rev-list", "--count", "refs/base..refs/head")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(count) != "0", nil
}

// Update counts the call and does nothing else.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.update++ })
	return nil
}

// Close marks the pull request as closed.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	if pullRequest.Status.ID == "" {
		return errors.New("cannot close pull request: status.id is empty")
	}

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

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

// Merge merges the source branch into the target branch on the test git server, notifies the webhook
// receiver and marks the pull request as merged.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	if pullRequest.Status.ID == "" {
		return scms.MergeResult{}, errors.New("pull request ID is empty, cannot merge")
	}

	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		panic(fmt.Errorf("failed to create temp dir: %w", err))
	}
	defer func() { _ = os.RemoveAll(gitPath) }()

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	owner, name := fakeOwnerAndName(gitRepo)
	url := repoURL(owner, name)
	source := pullRequest.Spec.SourceBranch
	target := pullRequest.Spec.TargetBranch

	setup := [][]string{
		{"clone", "--verbose", "--progress", "--filter=blob:none", "-b", target, url, "."},
		{"config", "user.name", "GitOps Promoter"},
		{"config", "user.email", "GitOpsPromoter@argoproj.io"},
		{"config", "pull.rebase", "false"},
	}
	for _, args := range setup {
		if _, err = pr.runGitCmd(ctx, gitPath, args...); err != nil {
			return scms.MergeResult{}, err
		}
	}
	if _, err = pr.runGitCmd(ctx, gitPath, "fetch", "--all"); err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to fetch all: %w", err)
	}

	sourceSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+source)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of source branch: %w", err)
	}
	sourceSha = strings.TrimSpace(sourceSha)
	if sourceSha != pullRequest.Spec.MergeSha {
		recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.mergeShaMismatch++ })
		return scms.MergeResult{}, fmt.Errorf("source branch HEAD SHA %q does not match expected merge SHA %q", sourceSha, pullRequest.Spec.MergeSha)
	}

	beforeSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+target)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of target branch before merge: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	if _, err = pr.runGitCmd(ctx, gitPath, "merge", "--no-ff", "origin/"+source, "-m", pullRequest.Spec.Commit.Message); err != nil {
		return scms.MergeResult{}, err
	}
	mergedTargetSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get merged target SHA: %w", err)
	}
	mergedTargetSha = strings.TrimSpace(mergedTargetSha)
	if _, err = pr.runGitCmd(ctx, gitPath, "push"); err != nil {
		return scms.MergeResult{}, err
	}

	pr.sendWebhook(ctx, pullRequest, beforeSha)

	key := pr.getMapKey(pullRequest, owner, name)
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

// sendWebhook posts a GitHub-style push event to the test suite's webhook receiver. Failures are only printed.
func (pr *PullRequest) sendWebhook(ctx context.Context, pullRequest v1alpha1.PullRequest, beforeSha string) {
	url := fmt.Sprintf("http://localhost:%d/", constants.WebhookReceiverPort+ginkgo.GinkgoParallelProcess())
	payload := pr.buildGitHubWebhookPayload(beforeSha, "refs/heads/"+pullRequest.Spec.TargetBranch)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(payload))
	if err != nil {
		fmt.Printf("failed to create webhook request: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", fmt.Sprintf("pr-merge-delivery-%d", time.Now().Unix()))

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Printf("failed to send webhook: %v\n", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		fmt.Printf("unexpected webhook response status: %d\n", resp.StatusCode)
	}
}

// buildGitHubWebhookPayload returns the JSON body of a GitHub push event.
func (pr *PullRequest) buildGitHubWebhookPayload(beforeSha, ref string) string {
	payload := map[string]any{
		"before": beforeSha,
		"pusher": map[string]string{"name": "fake-scm"},
		"ref":    ref,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		fmt.Printf("failed to marshal webhook payload: %v\n", err)
		return ""
	}
	return string(data)
}

// FindOpen reports the open, visible pull request for the source/target pair. It never fails.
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

// findOpen looks up the open pull request under the read lock and returns a copy of its labels.
func (pr *PullRequest) findOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (bool, string, time.Time, []string) {
	logger := log.FromContext(ctx)

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	if pullRequests == nil {
		return false, "", time.Time{}, nil
	}

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		logger.Error(err, "fake SCM failed to look up the GitRepository of the pull request")
		return false, "", time.Time{}, nil
	}

	entry, ok := pullRequests[pr.repoKey(pullRequest, gitRepo)]
	if !ok || entry.state != v1alpha1.PullRequestOpen || entry.hideFromFindOpen {
		return false, "", time.Time{}, nil
	}
	return true, entry.id, entry.createdAt, slices.Clone(entry.labels)
}

// Get returns the pull request whose key and ID match.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	key := pr.repoKey(pullRequest, gitRepo)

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

// GetUrl returns the pull request's URL on the test git server.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return "", err
	}
	owner, name := fakeOwnerAndName(gitRepo)
	key := pr.getMapKey(pullRequest, owner, name)

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return "", errPullRequestNotFound
	}
	return fmt.Sprintf("http://localhost:5000/%s/%s/pull/%s", owner, name, entry.id), nil
}

// AddLabels appends the labels that are not on the pull request yet.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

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

// RemoveLabels drops the given labels from the pull request. A missing pull request is not an error.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	entry, ok := pullRequests[key]
	if !ok {
		return nil
	}
	labels := make([]string, 0, len(entry.labels))
	for _, label := range entry.labels {
		if !slices.Contains(labelNames, label) {
			labels = append(labels, label)
		}
	}
	entry.labels = labels
	pullRequests[key] = entry
	return nil
}

// GetRecordedState returns whether an entry exists for the pull request and, if so, its state and ID.
func (pr *PullRequest) GetRecordedState(ctx context.Context, pullRequest v1alpha1.PullRequest) (exists bool, state v1alpha1.PullRequestState, id string, err error) {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return false, "", "", err
	}
	key := pr.repoKey(pullRequest, gitRepo)

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return false, "", "", nil
	}
	return true, entry.state, entry.id, nil
}

// SetHideFromFindOpen hides (or shows) the pull request from FindOpen.
func (pr *PullRequest) SetHideFromFindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest, hide bool) error {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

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

// MarkMergedExternally marks the pull request as merged without touching git, as if merged on the SCM.
func (pr *PullRequest) MarkMergedExternally(ctx context.Context, pullRequest v1alpha1.PullRequest, mergedTargetSha string) error {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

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

// DeletePullRequest removes the pull request's entry, if any.
func (pr *PullRequest) DeletePullRequest(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return err
	}
	key := pr.repoKey(pullRequest, gitRepo)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return nil
	}
	delete(pullRequests, key)
	return nil
}

// GetAppliedLabels returns a copy of the pull request's labels, or nil when there is no entry.
func (pr *PullRequest) GetAppliedLabels(ctx context.Context, pullRequest v1alpha1.PullRequest) ([]string, error) {
	gitRepo, err := getGitRepository(ctx, pr.k8sClient, pullRequest)
	if err != nil {
		return nil, err
	}
	key := pr.repoKey(pullRequest, gitRepo)

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	entry, ok := pullRequests[key]
	if !ok {
		return nil, nil
	}
	return slices.Clone(entry.labels), nil
}

// SetScmLabels replaces the labels of the pull request on the fake SCM, as if changed by a user. No call is counted.
func SetScmLabels(ctx context.Context, k8sClient client.Client, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	gitRepo, err := getGitRepository(ctx, k8sClient, pullRequest)
	if err != nil {
		return err
	}
	owner, name := fakeOwnerAndName(gitRepo)
	key := (&PullRequest{}).getMapKey(pullRequest, owner, name)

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

// runGitCmd runs git in gitPath with a minimal environment and returns its stdout.
func (pr *PullRequest) runGitCmd(ctx context.Context, gitPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = gitPath
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0"}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), "already exists and is not an empty directory") ||
			strings.Contains(stdout.String(), "nothing to commit, working tree clean") {
			return stdout.String(), nil
		}
		return "", fmt.Errorf("failed to run git command: %s", stderr.String())
	}
	return stdout.String(), nil
}
