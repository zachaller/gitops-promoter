package scmserver

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Merge errors.
var (
	errNotOpen        = errors.New("pull request is not open")
	errMergeConflict  = errors.New("merge conflict")
	errHeadMismatch   = errors.New("head branch was modified")
	errBranchNotFound = errors.New("branch not found")
)

// pullHeadRef returns the provider's pull head ref of PR number n.
func pullHeadRef(p Provider, n int) string {
	switch p {
	case GitLab:
		return fmt.Sprintf("refs/merge-requests/%d/head", n)
	case BitbucketDataCenter:
		return fmt.Sprintf("refs/pull-requests/%d/from", n)
	default:
		return fmt.Sprintf("refs/pull/%d/head", n)
	}
}

// pullMergeRef returns the provider's preview merge ref of PR number n.
func pullMergeRef(p Provider, n int) string {
	switch p {
	case GitLab:
		return fmt.Sprintf("refs/merge-requests/%d/merge", n)
	case BitbucketDataCenter:
		return fmt.Sprintf("refs/pull-requests/%d/merge", n)
	default:
		return fmt.Sprintf("refs/pull/%d/merge", n)
	}
}

// refreshPR refreshes an open PR, taking the repository's git mutex.
func (s *Server) refreshPR(ctx context.Context, rp *repo, prID int64) {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	s.refreshPRLocked(ctx, rp, prID)
}

// refreshPRLocked implements B-REFRESH. Callers hold rp.gitMu.
func (s *Server) refreshPRLocked(ctx context.Context, rp *repo, prID int64) {
	s.mu.Lock()
	pr, ok := s.prs[prID]
	if !ok || !pr.isOpen() {
		s.mu.Unlock()
		return
	}
	src, tgt, number := pr.source, pr.target, pr.number
	oldHead, oldBase, scheduled, oldPreview := pr.headSHA, pr.baseSHA, pr.mergeScheduled, pr.previewMergeSHA
	s.mu.Unlock()

	head, ok1 := branchSHA(ctx, rp.dir, src)
	base, ok2 := branchSHA(ctx, rp.dir, tgt)
	if !ok1 || !ok2 {
		return
	}
	if head == oldHead && base == oldBase && scheduled && (oldPreview != "" || s.prConflicts(prID)) {
		return
	}
	_ = updateRef(ctx, rp.dir, pullHeadRef(rp.provider, number), head, "")
	tree, conflict, err := mergeTree(ctx, rp.dir, base, head)
	if err != nil {
		s.logger.Warn("merge-tree failed", "repo", rp.fullName(), "error", err)
		return
	}
	preview := ""
	if conflict {
		deleteRef(ctx, rp.dir, pullMergeRef(rp.provider, number))
	} else {
		msg := fmt.Sprintf("Merge %s into %s", head, base)
		if rp.provider == AzureDevOps {
			msg = fmt.Sprintf("Merge pull request %d from %s into %s", number, src, tgt)
		}
		bot := botIdent(rp.provider)
		preview, err = commitTree(ctx, rp.dir, tree, []string{base, head}, msg, bot, bot)
		if err != nil {
			s.logger.Warn("create preview merge failed", "repo", rp.fullName(), "error", err)
			return
		}
		_ = updateRef(ctx, rp.dir, pullMergeRef(rp.provider, number), preview, "")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok = s.prs[prID]
	if !ok || !pr.isOpen() {
		return
	}
	now := s.now()
	b := s.behaviorLocked(rp.provider)
	changed := false
	headChanged := pr.headSHA != head
	baseChanged := pr.baseSHA != base
	if headChanged {
		if pr.headSHA != "" {
			pr.version++
		}
		reason := "push"
		if len(pr.iterations) == 0 {
			reason = "create"
		}
		if rp.provider == AzureDevOps {
			pr.iterations = append(pr.iterations, iteration{
				id: len(pr.iterations) + 1, source: head, target: base, reason: reason, created: now,
			})
		}
		pr.headSHA = head
		changed = true
	}
	if baseChanged {
		pr.baseSHA = base
		changed = true
	}
	if headChanged || baseChanged || !pr.mergeScheduled {
		pr.mergeableAt = now.Add(b.MergeabilityDelay.Duration)
		pr.mergeScheduled = true
		if pr.completion == nil {
			pr.completionFailure = ""
		}
		changed = true
	}
	if pr.conflicts != conflict || pr.previewMergeSHA != preview {
		changed = true
	}
	pr.conflicts = conflict
	pr.previewMergeSHA = preview
	if changed {
		pr.updatedAt = now
	}
}

func (s *Server) prConflicts(prID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := s.prs[prID]
	return ok && pr.conflicts
}

// mergeOptions describes one merge to land.
type mergeOptions struct {
	author       string
	message      string // requested message ("" = default)
	expectedHead string
	squash       bool
	// squashMessage overrides the squash commit message when non-empty (GitLab squash_commit_message).
	squashMessage string
	// messageFinal marks message as the complete commit message, bypassing the provider default.
	messageFinal bool
}

// mergeResult is the outcome of landing a merge.
type mergeResult struct {
	mergeSHA  string
	squashSHA string
}

// landMerge lands a merge of PR prID (B-MERGE), taking the repository's git mutex.
func (s *Server) landMerge(ctx context.Context, rp *repo, prID int64, opts mergeOptions) (mergeResult, error) {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	return s.landMergeLocked(ctx, rp, prID, opts)
}

// landMergeLocked implements B-MERGE. Callers hold rp.gitMu.
func (s *Server) landMergeLocked(ctx context.Context, rp *repo, prID int64, opts mergeOptions) (mergeResult, error) {
	s.mu.Lock()
	pr, ok := s.prs[prID]
	if !ok || !pr.isOpen() {
		s.mu.Unlock()
		return mergeResult{}, errNotOpen
	}
	snap := pr.clone()
	s.mu.Unlock()

	head, ok := branchSHA(ctx, rp.dir, snap.source)
	if !ok {
		return mergeResult{}, fmt.Errorf("%w: %s", errBranchNotFound, snap.source)
	}
	base, ok := branchSHA(ctx, rp.dir, snap.target)
	if !ok {
		return mergeResult{}, fmt.Errorf("%w: %s", errBranchNotFound, snap.target)
	}
	if opts.expectedHead != "" && !strings.EqualFold(opts.expectedHead, head) {
		return mergeResult{}, errHeadMismatch
	}
	tree, conflict, err := mergeTree(ctx, rp.dir, base, head)
	if err != nil {
		return mergeResult{}, err
	}
	if conflict {
		s.mu.Lock()
		if pr, ok := s.prs[prID]; ok {
			pr.conflicts = true
		}
		s.mu.Unlock()
		return mergeResult{}, errMergeConflict
	}

	committer := botIdent(rp.provider)
	author := userIdent(rp.provider, opts.author)
	if rp.provider == BitbucketDataCenter {
		committer = author
	}
	mergeMsg, squashMsg := mergeMessages(rp, snap, opts.message)
	if opts.messageFinal {
		mergeMsg, squashMsg = opts.message, opts.message
	}
	if opts.squashMessage != "" {
		squashMsg = opts.squashMessage
	}
	var res mergeResult
	switch {
	case opts.squash && rp.provider == GitLab:
		sq, err := commitTree(ctx, rp.dir, tree, []string{base}, squashMsg, author, committer)
		if err != nil {
			return mergeResult{}, err
		}
		mc, err := commitTree(ctx, rp.dir, tree, []string{base, sq}, mergeMsg, author, committer)
		if err != nil {
			return mergeResult{}, err
		}
		res = mergeResult{mergeSHA: mc, squashSHA: sq}
	case opts.squash:
		sq, err := commitTree(ctx, rp.dir, tree, []string{base}, squashMsg, author, committer)
		if err != nil {
			return mergeResult{}, err
		}
		res = mergeResult{mergeSHA: sq, squashSHA: sq}
	default:
		mc, err := commitTree(ctx, rp.dir, tree, []string{base, head}, mergeMsg, author, committer)
		if err != nil {
			return mergeResult{}, err
		}
		res = mergeResult{mergeSHA: mc}
	}

	before, err := s.listRefs(ctx, rp)
	if err != nil {
		return mergeResult{}, err
	}
	if err := updateRef(ctx, rp.dir, "refs/heads/"+snap.target, res.mergeSHA, base); err != nil {
		return mergeResult{}, fmt.Errorf("update target branch: %w", err)
	}
	deleteRef(ctx, rp.dir, pullMergeRef(rp.provider, snap.number))

	s.mu.Lock()
	pr, ok = s.prs[prID]
	if !ok {
		s.mu.Unlock()
		return res, nil
	}
	now := s.now()
	pr.state = stateMerged
	pr.headSHA = head
	pr.baseSHA = base
	pr.mergeCommitSHA = res.mergeSHA
	pr.squashCommitSHA = res.squashSHA
	pr.squashed = opts.squash
	pr.mergedAt = &now
	closed := now
	pr.closedAt = &closed
	pr.version++
	pr.completion = nil
	pr.asyncMerge = nil
	pr.previewMergeSHA = ""
	pr.conflicts = false
	pr.updatedAt = now
	merged := pr.clone()
	s.mu.Unlock()

	s.emitPullRequestEvent(rp, merged, "merged")
	after, err := s.listRefs(ctx, rp)
	if err == nil {
		s.processRefChangesLocked(ctx, rp, before, after, opts.author)
	}
	return res, nil
}

// mergeMessages returns the default merge and squash commit messages (B-MSG).
func mergeMessages(rp *repo, pr *pullRequest, req string) (merge, squash string) {
	n := pr.number
	switch rp.provider {
	case GitHub:
		body := req
		if body == "" {
			body = pr.title
		}
		merge = fmt.Sprintf("Merge pull request #%d from %s/%s\n\n%s", n, rp.owner, pr.source, body)
		squash = fmt.Sprintf("%s (#%d)", pr.title, n)
		if req != "" {
			squash = req
		}
	case GitLab:
		merge = fmt.Sprintf("Merge branch '%s' into '%s'\n\n%s\n\nSee merge request %s!%d", pr.source, pr.target, pr.title, rp.fullName(), n)
		squash = pr.title
		if req != "" {
			merge, squash = req, req
		}
	case AzureDevOps:
		merge = fmt.Sprintf("Merged PR %d: %s", n, pr.title)
		if req != "" {
			merge = req
		}
		squash = merge
	case BitbucketCloud:
		merge = fmt.Sprintf("Merged in %s (pull request #%d)\n\n%s", pr.source, n, pr.title)
		squash = fmt.Sprintf("%s (pull request #%d)", pr.title, n)
		if req != "" {
			merge, squash = req, req
		}
	case Gitea, Forgejo:
		merge = fmt.Sprintf("Merge pull request '%s' (#%d) from %s into %s", pr.title, n, pr.source, pr.target)
		if req != "" {
			merge += "\n\n" + req
		}
		squash = fmt.Sprintf("%s (#%d)", pr.title, n)
		if req != "" {
			squash = req
		}
	case BitbucketDataCenter:
		merge = fmt.Sprintf("Merge pull request #%d in %s from %s to %s", n, rp.fullName(), pr.source, pr.target)
		if req != "" {
			merge += "\n\n" + req
		}
		squash = merge
	default:
		merge, squash = req, req
	}
	return merge, squash
}

// closeOnSourceDelete lists the providers that close a PR whose source branch is deleted.
func closeOnSourceDelete(p Provider) bool {
	switch p {
	case GitHub, GitLab, Gitea, Forgejo, BitbucketDataCenter:
		return true
	default:
		return false
	}
}

// refChange is one changed ref.
type refChange struct {
	ref    string
	before string
	after  string
}

// processRefChangesLocked implements B-REF. Callers hold rp.gitMu.
func (s *Server) processRefChangesLocked(ctx context.Context, rp *repo, before, after map[string]string, pusher string) {
	var changes []refChange
	seen := map[string]bool{}
	for ref := range before {
		seen[ref] = true
	}
	for ref := range after {
		seen[ref] = true
	}
	for ref := range seen {
		if !strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/") {
			continue
		}
		b, a := before[ref], after[ref]
		if a == b {
			continue
		}
		if b == "" {
			b = zeroSHA
		}
		if a == "" {
			a = zeroSHA
		}
		changes = append(changes, refChange{ref: ref, before: b, after: a})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].ref < changes[j].ref })
	if len(changes) == 0 {
		return
	}
	for _, c := range changes {
		s.emitPushEvent(ctx, rp, c, pusher)
	}

	changedBranches := map[string]bool{}
	for _, c := range changes {
		if b, ok := strings.CutPrefix(c.ref, "refs/heads/"); ok {
			changedBranches[b] = true
		}
	}
	s.mu.Lock()
	var ids []int64
	for _, pr := range s.pullRequestsOfLocked(rp.id) {
		if pr.isOpen() && (changedBranches[pr.source] || changedBranches[pr.target]) {
			ids = append(ids, pr.id)
		}
	}
	s.mu.Unlock()

	for _, id := range ids {
		s.mu.Lock()
		pr, ok := s.prs[id]
		if !ok || !pr.isOpen() {
			s.mu.Unlock()
			continue
		}
		src, tgt, number := pr.source, pr.target, pr.number
		s.mu.Unlock()

		srcSHA := after["refs/heads/"+src]
		tgtSHA := after["refs/heads/"+tgt]
		switch {
		case srcSHA == "" && closeOnSourceDelete(rp.provider):
			s.mu.Lock()
			if pr, ok := s.prs[id]; ok && pr.isOpen() {
				now := s.now()
				pr.state = stateClosed
				pr.closedAt = &now
				pr.version++
				pr.updatedAt = now
				snap := pr.clone()
				s.mu.Unlock()
				s.emitPullRequestEvent(rp, snap, "closed")
			} else {
				s.mu.Unlock()
			}
		case changedBranches[tgt] && rp.provider != AzureDevOps && srcSHA != "" && tgtSHA != "" &&
			isAncestor(ctx, rp.dir, srcSHA, tgtSHA):
			mergeSHA := firstMergeCommit(ctx, rp.dir, srcSHA, tgtSHA)
			if mergeSHA == "" {
				mergeSHA = srcSHA
			}
			deleteRef(ctx, rp.dir, pullMergeRef(rp.provider, number))
			s.mu.Lock()
			if pr, ok := s.prs[id]; ok && pr.isOpen() {
				now := s.now()
				pr.state = stateMerged
				pr.headSHA = srcSHA
				if b := before["refs/heads/"+tgt]; b != "" {
					pr.baseSHA = b
				}
				pr.mergeCommitSHA = mergeSHA
				pr.squashCommitSHA = ""
				pr.previewMergeSHA = ""
				pr.mergedAt = &now
				closed := now
				pr.closedAt = &closed
				pr.version++
				pr.completion = nil
				pr.asyncMerge = nil
				pr.updatedAt = now
				snap := pr.clone()
				s.mu.Unlock()
				s.emitPullRequestEvent(rp, snap, "merged")
			} else {
				s.mu.Unlock()
			}
		default:
			s.refreshPRLocked(ctx, rp, id)
		}
	}
}

// transitionPR closes or reopens an open/closed PR (admin and provider APIs). It refreshes a reopened PR and
// emits the PR webhook.
func (s *Server) closePR(ctx context.Context, rp *repo, prID int64) error {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	s.mu.Lock()
	pr, ok := s.prs[prID]
	if !ok || !pr.isOpen() {
		s.mu.Unlock()
		return errNotOpen
	}
	now := s.now()
	pr.state = stateClosed
	pr.closedAt = &now
	pr.version++
	pr.completion = nil
	pr.asyncMerge = nil
	pr.updatedAt = now
	snap := pr.clone()
	s.mu.Unlock()
	s.emitPullRequestEvent(rp, snap, "closed")
	return nil
}

var errOnlyClosedReopen = errors.New("only closed pull requests can be reopened")

// reopenPR reopens a closed PR, refreshes it and emits the reopened webhook.
func (s *Server) reopenPR(ctx context.Context, rp *repo, prID int64) error {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	s.mu.Lock()
	pr, ok := s.prs[prID]
	if !ok || pr.state != stateClosed {
		s.mu.Unlock()
		return errOnlyClosedReopen
	}
	now := s.now()
	pr.state = stateOpen
	pr.closedAt = nil
	pr.version++
	pr.updatedAt = now
	// Force a fresh mergeability computation.
	pr.mergeScheduled = false
	pr.previewMergeSHA = ""
	s.mu.Unlock()
	s.refreshPRLocked(ctx, rp, prID)
	if snap := s.prSnapshot(prID); snap != nil {
		s.emitPullRequestEvent(rp, snap, "reopened")
	}
	return nil
}

// createPROptions describes a new pull request.
type createPROptions struct {
	title  string
	body   string
	source string
	target string
	author string
	labels []string
}

// createPR creates an open PR (B-PR1). It returns the new PR's ID. The caller checks branches and duplicates.
func (s *Server) createPR(ctx context.Context, rp *repo, o createPROptions) int64 {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	s.mu.Lock()
	now := s.now()
	number := 0
	if rp.provider == AzureDevOps {
		key := strings.ToLower(rp.owner)
		s.azureNumbers[key]++
		number = s.azureNumbers[key]
	} else {
		rp.nextNumber++
		number = rp.nextNumber
	}
	labels := o.labels
	if labels == nil {
		labels = []string{}
	}
	pr := &pullRequest{
		id:          s.newIDLocked(),
		repoID:      rp.id,
		number:      number,
		title:       o.title,
		body:        o.body,
		source:      o.source,
		target:      o.target,
		author:      o.author,
		labels:      labels,
		state:       stateOpen,
		createdAt:   now,
		updatedAt:   now,
		hiddenUntil: now.Add(s.behaviorLocked(rp.provider).ListLag.Duration),
	}
	s.prs[pr.id] = pr
	s.mu.Unlock()
	s.refreshPRLocked(ctx, rp, pr.id)
	if snap := s.prSnapshot(pr.id); snap != nil {
		s.emitPullRequestEvent(rp, snap, "opened")
	}
	return pr.id
}

// openPRFor returns the open PR of rp from source into target, if any. Callers hold s.mu.
func (s *Server) openPRForLocked(rp *repo, source, target string) *pullRequest {
	for _, pr := range s.pullRequestsOfLocked(rp.id) {
		if pr.isOpen() && pr.source == source && pr.target == target {
			return pr
		}
	}
	return nil
}

// deletePR removes a PR entirely.
func (s *Server) deletePR(prID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.prs, prID)
}

// retargetPR changes an open PR's target branch and refreshes it.
func (s *Server) retargetPR(ctx context.Context, rp *repo, prID int64, target string) {
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	s.mu.Lock()
	if pr, ok := s.prs[prID]; ok && pr.target != target {
		pr.target = target
		pr.updatedAt = s.now()
	}
	s.mu.Unlock()
	s.refreshPRLocked(ctx, rp, prID)
}

// scheduler lands due Azure completions and Bitbucket Cloud async merges every 20ms.
func (s *Server) scheduler(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runDue(ctx)
		}
	}
}

func (s *Server) runDue(ctx context.Context) {
	type due struct {
		rp *repo
		id int64
	}
	var completions, merges []due
	s.mu.Lock()
	now := s.now()
	for _, pr := range s.prs {
		rp, ok := s.repos[pr.repoID]
		if !ok || !pr.isOpen() {
			continue
		}
		if pr.completion != nil && !now.Before(pr.completion.due) {
			completions = append(completions, due{rp, pr.id})
		}
		if pr.asyncMerge != nil && !now.Before(pr.asyncMerge.due) {
			merges = append(merges, due{rp, pr.id})
		}
	}
	s.mu.Unlock()
	for _, d := range completions {
		s.landCompletion(ctx, d.rp, d.id)
	}
	for _, d := range merges {
		s.landAsyncMerge(ctx, d.rp, d.id)
	}
}
