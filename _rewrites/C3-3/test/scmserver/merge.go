package scmserver

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// botIdentity returns the provider bot that commits previews and merges (B-PR4).
func botIdentity(p Provider) identity {
	switch p {
	case GitHub:
		return identity{"GitHub", "noreply@github.com"}
	case GitLab:
		return identity{"GitLab", "noreply@gitlab.com"}
	case AzureDevOps:
		return identity{"Azure DevOps", "noreply@dev.azure.com"}
	case BitbucketCloud:
		return identity{"Bitbucket", "noreply@bitbucket.org"}
	case Gitea:
		return identity{"Gitea", "noreply@gitea.io"}
	case Forgejo:
		return identity{"Forgejo", "noreply@forgejo.org"}
	case BitbucketDataCenter:
		return identity{"Bitbucket", "noreply@bitbucket.example.com"}
	}
	return identity{"scmserver", "scmserver@example.com"}
}

// userIdentity is a principal acting as commit author.
func userIdentity(p Provider, name string) identity {
	return identity{name: name, email: name + "@users.noreply." + string(p) + ".test"}
}

// pullRefs returns the provider's pull head ref and merge ref for PR number n.
func pullRefs(p Provider, n int) (headRef, mergeRef string) {
	num := strconv.Itoa(n)
	switch p {
	case GitLab:
		return "refs/merge-requests/" + num + "/head", "refs/merge-requests/" + num + "/merge"
	case BitbucketDataCenter:
		return "refs/pull-requests/" + num + "/from", "refs/pull-requests/" + num + "/merge"
	default:
		return "refs/pull/" + num + "/head", "refs/pull/" + num + "/merge"
	}
}

// refresh recomputes an open PR's head, base, mergeability and preview merge (B-REFRESH).
func (s *Server) refresh(pr *pullRequest) {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.refreshLocked(pr)
}

// refreshLocked is refresh for callers holding the repository's git mutex.
func (s *Server) refreshLocked(pr *pullRequest) {
	r := pr.repo
	s.mu.Lock()
	if pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	source, target, number := pr.source, pr.target, pr.number
	prevHead, prevBase, prevPreview, prevConflicts := pr.headSHA, pr.baseSHA, pr.previewMergeSHA, pr.conflicts
	s.mu.Unlock()

	head := s.branchSHA(r.dir, source)
	base := s.branchSHA(r.dir, target)
	if head == "" || base == "" {
		return
	}
	headRef, mergeRef := pullRefs(r.provider, number)
	_ = s.updateRef(r.dir, headRef, head, "")

	preview := ""
	conflict := false
	if head == prevHead && base == prevBase && prevPreview != "" && !prevConflicts && s.resolveCommit(r.dir, prevPreview) != "" {
		preview = prevPreview
		_ = s.updateRef(r.dir, mergeRef, preview, "")
	} else {
		tree, c, err := s.mergeTree(r.dir, base, head)
		if err != nil {
			s.logger.Error("merge-tree failed", "repo", r.fullName(), "pr", number, "error", err)
			return
		}
		conflict = c
		if conflict {
			s.deleteRef(r.dir, mergeRef)
		} else {
			msg := "Merge " + head + " into " + base
			if r.provider == AzureDevOps {
				msg = fmt.Sprintf("Merge pull request %d from %s into %s", number, source, target)
			}
			bot := botIdentity(r.provider)
			sha, err := s.commitTree(r.dir, tree, []string{base, head}, msg, bot, bot)
			if err != nil {
				s.logger.Error("create preview merge failed", "repo", r.fullName(), "pr", number, "error", err)
				return
			}
			preview = sha
			_ = s.updateRef(r.dir, mergeRef, preview, "")
		}
	}

	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if pr.state != stateOpen {
		return
	}
	changed := false
	headChanged := head != pr.headSHA
	if headChanged {
		if pr.headSHA != "" {
			pr.version++
		}
		if r.provider == AzureDevOps {
			reason := "push"
			if len(pr.iterations) == 0 {
				reason = "create"
			}
			pr.iterations = append(pr.iterations, iteration{
				id: len(pr.iterations) + 1, source: head, target: base, reason: reason, created: now,
			})
		}
		changed = true
	}
	if headChanged || base != pr.baseSHA || !pr.mergeScheduled {
		pr.mergeableAt = now.Add(s.behaviorLocked(r.provider).MergeabilityDelay.Duration)
		pr.mergeScheduled = true
		if pr.completion == nil {
			pr.completionFailure = ""
		}
		changed = true
	}
	if pr.conflicts != conflict || pr.previewMergeSHA != preview {
		changed = true
	}
	pr.headSHA, pr.baseSHA, pr.conflicts, pr.previewMergeSHA = head, base, conflict, preview
	if changed {
		pr.updatedAt = now
	}
}

// mergeOptions describes a merge to land (B-MERGE).
type mergeOptions struct {
	author       string
	mergeMsg     string
	squashMsg    string
	expectedHead string
	squash       bool
}

var (
	errNotOpen       = errors.New("pull request is not open")
	errMergeConflict = errors.New("merge conflict")
)

// branchNotFoundError reports a missing source or target branch.
type branchNotFoundError struct{ branch string }

func (e *branchNotFoundError) Error() string { return fmt.Sprintf("branch %q not found", e.branch) }

// headMismatchError reports an expected head that is not the PR's head.
type headMismatchError struct{ expected, actual string }

func (e *headMismatchError) Error() string {
	return fmt.Sprintf("head %s does not match the expected head %s", e.actual, e.expected)
}

// defaultMergeMessages returns the B-MSG merge and squash messages for pr with the requested message req.
// Callers hold s.mu.
func defaultMergeMessages(pr *pullRequest, req string) (merge, squash string) {
	n := strconv.Itoa(pr.number)
	r := pr.repo
	switch r.provider {
	case GitHub:
		body := req
		if body == "" {
			body = pr.title
		}
		merge = "Merge pull request #" + n + " from " + r.owner + "/" + pr.source + "\n\n" + body
		squash = req
		if squash == "" {
			squash = pr.title + " (#" + n + ")"
		}
	case GitLab:
		merge = req
		if merge == "" {
			merge = "Merge branch '" + pr.source + "' into '" + pr.target + "'\n\n" + pr.title + "\n\nSee merge request " + r.fullName() + "!" + n
		}
		squash = req
		if squash == "" {
			squash = pr.title
		}
	case AzureDevOps:
		merge = req
		if merge == "" {
			merge = "Merged PR " + n + ": " + pr.title
		}
		squash = merge
	case BitbucketCloud:
		merge = req
		if merge == "" {
			merge = "Merged in " + pr.source + " (pull request #" + n + ")\n\n" + pr.title
		}
		squash = req
		if squash == "" {
			squash = pr.title + " (pull request #" + n + ")"
		}
	case Gitea, Forgejo:
		merge = "Merge pull request '" + pr.title + "' (#" + n + ") from " + pr.source + " into " + pr.target
		if req != "" {
			merge += "\n\n" + req
		}
		squash = req
		if squash == "" {
			squash = pr.title + " (#" + n + ")"
		}
	case BitbucketDataCenter:
		merge = "Merge pull request #" + n + " in " + r.fullName() + " from " + pr.source + " to " + pr.target
		if req != "" {
			merge += "\n\n" + req
		}
		squash = merge
	}
	return merge, squash
}

// landMerge lands a merge of pr atomically for its repository (B-MERGE).
func (s *Server) landMerge(pr *pullRequest, m mergeOptions) error {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	return s.landMergeLocked(pr, m)
}

// landMergeLocked is landMerge for callers holding the repository's git mutex.
func (s *Server) landMergeLocked(pr *pullRequest, m mergeOptions) error {
	r := pr.repo
	s.mu.Lock()
	if pr.state != stateOpen {
		s.mu.Unlock()
		return errNotOpen
	}
	source, target, number := pr.source, pr.target, pr.number
	s.mu.Unlock()

	head := s.branchSHA(r.dir, source)
	if head == "" {
		return &branchNotFoundError{branch: source}
	}
	base := s.branchSHA(r.dir, target)
	if base == "" {
		return &branchNotFoundError{branch: target}
	}
	if m.expectedHead != "" && !strings.EqualFold(m.expectedHead, head) {
		return &headMismatchError{expected: m.expectedHead, actual: head}
	}
	tree, conflict, err := s.mergeTree(r.dir, base, head)
	if err != nil {
		return err
	}
	if conflict {
		s.mu.Lock()
		pr.conflicts = true
		s.mu.Unlock()
		return errMergeConflict
	}
	author := userIdentity(r.provider, m.author)
	committer := botIdentity(r.provider)
	if r.provider == BitbucketDataCenter {
		committer = author
	}
	var mergeSHA, squashSHA string
	switch {
	case m.squash && r.provider == GitLab:
		squashSHA, err = s.commitTree(r.dir, tree, []string{base}, m.squashMsg, author, committer)
		if err != nil {
			return err
		}
		mergeSHA, err = s.commitTree(r.dir, tree, []string{base, squashSHA}, m.mergeMsg, author, committer)
	case m.squash:
		squashSHA, err = s.commitTree(r.dir, tree, []string{base}, m.squashMsg, author, committer)
		mergeSHA = squashSHA
	default:
		mergeSHA, err = s.commitTree(r.dir, tree, []string{base, head}, m.mergeMsg, author, committer)
	}
	if err != nil {
		return err
	}
	if err := s.updateRef(r.dir, "refs/heads/"+target, mergeSHA, base); err != nil {
		return fmt.Errorf("update target branch: %w", err)
	}
	_, mergeRef := pullRefs(r.provider, number)
	s.deleteRef(r.dir, mergeRef)

	now := s.now()
	s.mu.Lock()
	pr.state = stateMerged
	pr.headSHA = head
	pr.baseSHA = base
	pr.mergeCommitSHA = mergeSHA
	pr.squashCommitSHA = squashSHA
	pr.squashed = m.squash
	pr.previewMergeSHA = ""
	pr.mergedAt = timePtr(now)
	pr.closedAt = timePtr(now)
	pr.updatedAt = now
	pr.version++
	pr.completion = nil
	pr.asyncMerge = nil
	s.mu.Unlock()

	s.emitPREvent(pr, "merged", m.author)
	s.processRefChanges(r, []refChange{{ref: "refs/heads/" + target, old: base, new: mergeSHA}}, m.author)
	return nil
}

// closesOnSourceDelete lists the providers that close a PR whose source branch is deleted.
func closesOnSourceDelete(p Provider) bool {
	switch p {
	case GitHub, GitLab, Gitea, Forgejo, BitbucketDataCenter:
		return true
	}
	return false
}

// processRefChanges reacts to ref updates of r (B-REF). Callers hold r.gitMu.
func (s *Server) processRefChanges(r *repo, changes []refChange, pusher string) {
	changed := map[string]refChange{}
	for _, c := range changes {
		if strings.HasPrefix(c.ref, "refs/heads/") || strings.HasPrefix(c.ref, "refs/tags/") {
			s.emitPush(r, c, pusher)
		}
		if name, ok := strings.CutPrefix(c.ref, "refs/heads/"); ok {
			changed[name] = c
		}
	}
	if len(changed) == 0 {
		return
	}
	s.mu.Lock()
	var affected []*pullRequest
	for _, pr := range s.repoPRsLocked(r) {
		if pr.state != stateOpen {
			continue
		}
		_, src := changed[pr.source]
		_, tgt := changed[pr.target]
		if src || tgt {
			affected = append(affected, pr)
		}
	}
	s.mu.Unlock()

	for _, pr := range affected {
		s.mu.Lock()
		if pr.state != stateOpen {
			s.mu.Unlock()
			continue
		}
		source, target, storedHead := pr.source, pr.target, pr.headSHA
		s.mu.Unlock()

		if c, ok := changed[source]; ok && c.new == zeroSHA && closesOnSourceDelete(r.provider) {
			now := s.now()
			s.mu.Lock()
			pr.state = stateClosed
			pr.closedAt = timePtr(now)
			pr.updatedAt = now
			pr.version++
			pr.completion = nil
			s.mu.Unlock()
			s.emitPREvent(pr, "closed", pusher)
			continue
		}
		if c, ok := changed[target]; ok && c.new != zeroSHA && r.provider != AzureDevOps {
			head := s.branchSHA(r.dir, source)
			if head == "" {
				head = storedHead
			}
			if head != "" && s.isAncestor(r.dir, head, c.new) {
				mergeSHA := s.firstMergeOnPath(r.dir, head, c.new)
				if mergeSHA == "" {
					mergeSHA = head
				}
				_, mergeRef := pullRefs(r.provider, pr.number)
				s.deleteRef(r.dir, mergeRef)
				now := s.now()
				s.mu.Lock()
				pr.state = stateMerged
				pr.headSHA = head
				if c.old != zeroSHA {
					pr.baseSHA = c.old
				}
				pr.mergeCommitSHA = mergeSHA
				pr.squashCommitSHA = ""
				pr.previewMergeSHA = ""
				pr.mergedAt = timePtr(now)
				pr.closedAt = timePtr(now)
				pr.updatedAt = now
				pr.version++
				pr.completion = nil
				pr.asyncMerge = nil
				s.mu.Unlock()
				s.emitPREvent(pr, "merged", pusher)
				continue
			}
		}
		s.refreshLocked(pr)
	}
}

// requiredReport evaluates branch protection for pr (B-REQ). running is true when a missing context's latest
// status is still pending or running. Callers hold s.mu.
func (s *Server) requiredReportLocked(pr *pullRequest) (missing []string, running bool) {
	r := pr.repo
	required := r.protection[pr.target]
	if len(required) == 0 {
		return nil, false
	}
	for _, ctx := range required {
		switch r.provider {
		case AzureDevOps:
			if !azureStatusSatisfied(pr, ctx) {
				missing = append(missing, ctx)
			}
		case BitbucketDataCenter:
			var latest *commitStatus
			for _, cs := range s.statusesLocked(r.id, pr.headSHA) {
				if cs.legacy || cs.parent != ctx {
					continue
				}
				if latest == nil || !cs.updatedAt.Before(latest.updatedAt) {
					latest = cs
				}
			}
			if latest == nil || latest.state != "SUCCESSFUL" {
				missing = append(missing, ctx)
				if latest != nil && latest.state == "INPROGRESS" {
					running = true
				}
			}
		default:
			latest := s.latestStatusLocked(r.id, pr.headSHA, ctx, nil)
			if latest == nil || !statusSucceeded(latest.state, latest.conclusion) {
				missing = append(missing, ctx)
				if latest != nil {
					switch strings.ToLower(latest.state) {
					case "pending", "running", "inprogress", "in_progress", "queued":
						running = true
					}
				}
			}
		}
	}
	return missing, running
}

// azureStatusSatisfied applies the Azure DevOps status policy to a required context (B-AZ10).
func azureStatusSatisfied(pr *pullRequest, ctx string) bool {
	var latest *prStatus
	for _, st := range pr.statuses {
		if st.context == ctx || (st.genre != "" && st.genre+"/"+st.context == ctx) {
			latest = st
		}
	}
	if latest == nil || !strings.EqualFold(latest.state, "succeeded") {
		return false
	}
	return latest.iterationID == 0 || latest.iterationID == len(pr.iterations)
}
