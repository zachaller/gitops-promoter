package scmserver

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Merge errors.
var (
	errPRNotOpen     = errors.New("pull request is not open")
	errMergeConflict = errors.New("merge conflict")
	errPRNotFound    = errors.New("pull request not found")
)

// headMismatchError reports an expected head that differs from the source branch tip.
type headMismatchError struct {
	expected string
	head     string
}

func (e *headMismatchError) Error() string {
	return fmt.Sprintf("head mismatch: expected %s, source branch is at %s", e.expected, e.head)
}

// branchMissingError reports a missing source or target branch.
type branchMissingError struct {
	branch string
}

func (e *branchMissingError) Error() string {
	return fmt.Sprintf("branch %q not found", e.branch)
}

// botIdent returns provider p's bot identity (B-PR4).
func botIdent(p Provider) ident {
	switch p {
	case GitHub:
		return ident{name: "GitHub", email: "noreply@github.com"}
	case GitLab:
		return ident{name: "GitLab", email: "noreply@gitlab.com"}
	case AzureDevOps:
		return ident{name: "Azure DevOps", email: "noreply@dev.azure.com"}
	case BitbucketCloud:
		return ident{name: "Bitbucket", email: "noreply@bitbucket.org"}
	case Gitea:
		return ident{name: "Gitea", email: "noreply@gitea.io"}
	case Forgejo:
		return ident{name: "Forgejo", email: "noreply@forgejo.org"}
	case BitbucketDataCenter:
		return ident{name: "Bitbucket", email: "noreply@bitbucket.example.com"}
	default:
		return defaultIdent()
	}
}

// principalIdent returns the commit identity of a principal acting on provider p.
func principalIdent(name string, p Provider) ident {
	if name == "" {
		name = "scmserver"
	}
	return ident{name: name, email: name + "@users.noreply." + string(p) + ".test"}
}

// pullHeadRef returns the provider's pull head ref of PR n.
func pullHeadRef(p Provider, n int) string {
	switch p {
	case GitLab:
		return "refs/merge-requests/" + strconv.Itoa(n) + "/head"
	case BitbucketDataCenter:
		return "refs/pull-requests/" + strconv.Itoa(n) + "/from"
	default:
		return "refs/pull/" + strconv.Itoa(n) + "/head"
	}
}

// pullMergeRef returns the provider's preview merge ref of PR n.
func pullMergeRef(p Provider, n int) string {
	switch p {
	case GitLab:
		return "refs/merge-requests/" + strconv.Itoa(n) + "/merge"
	case BitbucketDataCenter:
		return "refs/pull-requests/" + strconv.Itoa(n) + "/merge"
	default:
		return "refs/pull/" + strconv.Itoa(n) + "/merge"
	}
}

// defaultMergeMessage implements B-MSG.
func defaultMergeMessage(r *repo, pr *pullRequest, squash bool, req string) string {
	n := strconv.Itoa(pr.number)
	switch r.provider {
	case GitHub:
		if squash {
			if req != "" {
				return req
			}
			return pr.title + " (#" + n + ")"
		}
		body := req
		if body == "" {
			body = pr.title
		}
		return "Merge pull request #" + n + " from " + r.owner + "/" + pr.source + "\n\n" + body
	case GitLab:
		if req != "" {
			return req
		}
		if squash {
			return pr.title
		}
		return "Merge branch '" + pr.source + "' into '" + pr.target + "'\n\n" + pr.title + "\n\nSee merge request " + r.fullName() + "!" + n
	case AzureDevOps:
		if req != "" {
			return req
		}
		return "Merged PR " + n + ": " + pr.title
	case BitbucketCloud:
		if req != "" {
			return req
		}
		if squash {
			return pr.title + " (pull request #" + n + ")"
		}
		return "Merged in " + pr.source + " (pull request #" + n + ")\n\n" + pr.title
	case Gitea, Forgejo:
		if squash {
			if req != "" {
				return req
			}
			return pr.title + " (#" + n + ")"
		}
		msg := "Merge pull request '" + pr.title + "' (#" + n + ") from " + pr.source + " into " + pr.target
		if req != "" {
			msg += "\n\n" + req
		}
		return msg
	case BitbucketDataCenter:
		msg := bbdcMergeSubject(r, pr)
		if req != "" {
			msg += "\n\n" + req
		}
		return msg
	default:
		if req != "" {
			return req
		}
		return "Merge pull request #" + n
	}
}

// bbdcMergeSubject is Bitbucket Data Center's merge commit subject.
func bbdcMergeSubject(r *repo, pr *pullRequest) string {
	return "Merge pull request #" + strconv.Itoa(pr.number) + " in " + r.fullName() + " from " + pr.source + " to " + pr.target
}

// ---- refresh (B-REFRESH) ----

// refreshPR refreshes an open pull request, taking the repository's git mutex.
func (s *Server) refreshPR(r *repo, prID int64) {
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	s.refreshGitHeld(r, prID)
}

// refreshGitHeld refreshes an open pull request. Caller holds r.gitMu (not s.mu).
func (s *Server) refreshGitHeld(r *repo, prID int64) {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil || pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	source, target, number := pr.source, pr.target, pr.number
	prevHead, prevBase := pr.headSHA, pr.baseSHA
	scheduled := pr.mergeScheduled
	hasPreview := pr.previewMergeSHA != "" || pr.conflicts
	s.mu.Unlock()

	head, ok := s.branchSHA(r.dir, source)
	if !ok {
		return
	}
	base, ok := s.branchSHA(r.dir, target)
	if !ok {
		return
	}
	_ = s.setRef(r.dir, pullHeadRef(r.provider, number), head)

	headChanged := head != prevHead
	baseChanged := base != prevBase
	if !headChanged && !baseChanged && scheduled && hasPreview {
		return
	}

	tree, conflict, err := s.mergeTree(r.dir, base, head)
	if err != nil {
		s.logger.Warn("merge-tree failed", "repo", r.fullName(), "pr", number, "error", err)
		return
	}
	preview := ""
	if conflict {
		s.deleteRef(r.dir, pullMergeRef(r.provider, number))
	} else {
		bot := botIdent(r.provider)
		bot.when = s.now()
		msg := "Merge " + head + " into " + base
		if r.provider == AzureDevOps {
			msg = "Merge pull request " + strconv.Itoa(number) + " from " + source + " into " + target
		}
		preview, err = s.commitTree(r.dir, tree, []string{base, head}, msg, bot, bot)
		if err != nil {
			s.logger.Warn("preview merge failed", "repo", r.fullName(), "pr", number, "error", err)
			return
		}
		_ = s.setRef(r.dir, pullMergeRef(r.provider, number), preview)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	pr = s.prs[prID]
	if pr == nil || pr.state != stateOpen || pr.source != source || pr.target != target {
		return
	}
	now := s.now()
	changed := false
	if pr.headSHA != head {
		if pr.headSHA != "" {
			pr.version++
		}
		reason := "push"
		if len(pr.iterations) == 0 {
			reason = "create"
		}
		if r.provider == AzureDevOps {
			pr.iterations = append(pr.iterations, iteration{
				id:      len(pr.iterations) + 1,
				reason:  reason,
				head:    head,
				base:    base,
				created: now,
			})
		}
		changed = true
	}
	if pr.headSHA != head || pr.baseSHA != base || !pr.mergeScheduled {
		pr.mergeableAt = now.Add(s.behavior[r.provider].MergeabilityDelay.Duration)
		pr.mergeScheduled = true
		if pr.completion == nil {
			pr.completionFailure = ""
		}
		changed = true
	}
	if pr.conflicts != conflict || pr.previewMergeSHA != preview {
		changed = true
	}
	pr.headSHA = head
	pr.baseSHA = base
	pr.conflicts = conflict
	pr.previewMergeSHA = preview
	if changed {
		pr.updatedAt = now
	}
}

// ---- merge (B-MERGE) ----

// mergeOpts selects how a pull request is landed.
type mergeOpts struct {
	author       string
	req          string // requested message (B-MSG <req>)
	override     string // full message of the (merge or single) commit; overrides B-MSG
	squashReq    string // GitLab: requested squash commit message
	expectedHead string
	squash       bool
}

// mergeOutcome is the result of a landed merge.
type mergeOutcome struct {
	mergeSHA  string
	squashSHA string
}

// landMerge lands a pull request (B-MERGE), atomically per repository.
func (s *Server) landMerge(r *repo, prID int64, o mergeOpts) (mergeOutcome, error) {
	r.gitMu.Lock()
	defer r.gitMu.Unlock()

	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil {
		s.mu.Unlock()
		return mergeOutcome{}, errPRNotFound
	}
	if pr.state != stateOpen {
		s.mu.Unlock()
		return mergeOutcome{}, errPRNotOpen
	}
	snap := clonePR(pr)
	s.mu.Unlock()

	head, ok := s.branchSHA(r.dir, snap.source)
	if !ok {
		return mergeOutcome{}, &branchMissingError{branch: snap.source}
	}
	base, ok := s.branchSHA(r.dir, snap.target)
	if !ok {
		return mergeOutcome{}, &branchMissingError{branch: snap.target}
	}
	if o.expectedHead != "" && !strings.EqualFold(o.expectedHead, head) {
		return mergeOutcome{}, &headMismatchError{expected: o.expectedHead, head: head}
	}
	tree, conflict, err := s.mergeTree(r.dir, base, head)
	if err != nil {
		return mergeOutcome{}, err
	}
	if conflict {
		s.mu.Lock()
		if pr := s.prs[prID]; pr != nil && pr.state == stateOpen {
			pr.conflicts = true
		}
		s.mu.Unlock()
		return mergeOutcome{}, errMergeConflict
	}

	now := s.now()
	author := principialIdentAt(o.author, r.provider, now)
	committer := botIdent(r.provider)
	if r.provider == BitbucketDataCenter {
		committer = author
	}
	committer.when = now

	message := o.override
	if message == "" {
		message = defaultMergeMessage(r, &snap, o.squash, o.req)
	}
	var out mergeOutcome
	switch {
	case o.squash && r.provider == GitLab:
		squashMsg := defaultMergeMessage(r, &snap, true, o.squashReq)
		sq, err := s.commitTree(r.dir, tree, []string{base}, squashMsg, author, committer)
		if err != nil {
			return mergeOutcome{}, err
		}
		mc, err := s.commitTree(r.dir, tree, []string{base, sq}, message, author, committer)
		if err != nil {
			return mergeOutcome{}, err
		}
		out = mergeOutcome{mergeSHA: mc, squashSHA: sq}
	case o.squash:
		sq, err := s.commitTree(r.dir, tree, []string{base}, message, author, committer)
		if err != nil {
			return mergeOutcome{}, err
		}
		out = mergeOutcome{mergeSHA: sq, squashSHA: sq}
	default:
		mc, err := s.commitTree(r.dir, tree, []string{base, head}, message, author, committer)
		if err != nil {
			return mergeOutcome{}, err
		}
		out = mergeOutcome{mergeSHA: mc}
	}
	if err := s.updateRef(r.dir, "refs/heads/"+snap.target, out.mergeSHA, base); err != nil {
		return mergeOutcome{}, fmt.Errorf("update %s: %w", snap.target, err)
	}
	s.deleteRef(r.dir, pullMergeRef(r.provider, snap.number))

	s.mu.Lock()
	if pr := s.prs[prID]; pr != nil {
		t := now
		pr.state = stateMerged
		pr.headSHA = head
		pr.baseSHA = base
		pr.mergeCommitSHA = out.mergeSHA
		pr.squashCommitSHA = out.squashSHA
		pr.squashed = o.squash
		pr.mergedAt = &t
		closed := now
		pr.closedAt = &closed
		pr.version++
		pr.completion = nil
		pr.asyncMerge = nil
		pr.previewMergeSHA = ""
		pr.conflicts = false
		pr.updatedAt = now
	}
	s.mu.Unlock()

	s.emitPREvent(r, prID, "merged", o.author)
	s.processRefChangesGitHeld(r, []refChange{{ref: "refs/heads/" + snap.target, before: base, after: out.mergeSHA}}, o.author)
	return out, nil
}

// principialIdentAt returns a principal's identity stamped with when.
func principialIdentAt(name string, p Provider, when time.Time) ident {
	id := principalIdent(name, p)
	id.when = when
	return id
}

// ---- ref changes (B-REF) ----

// processRefChangesGitHeld emits push webhooks for changes and settles or refreshes the repository's open pull
// requests. Caller holds r.gitMu (not s.mu).
func (s *Server) processRefChangesGitHeld(r *repo, changes []refChange, pusher string) {
	if len(changes) == 0 {
		return
	}
	for _, c := range changes {
		if strings.HasPrefix(c.ref, "refs/heads/") || strings.HasPrefix(c.ref, "refs/tags/") {
			s.emitPush(r, c, pusher)
		}
	}
	branches := map[string]string{}
	for _, c := range changes {
		if b, ok := strings.CutPrefix(c.ref, "refs/heads/"); ok {
			branches[b] = c.after
		}
	}
	if len(branches) == 0 {
		return
	}

	s.mu.Lock()
	var ids []int64
	for _, pr := range s.prsOfRepoLocked(r.id) {
		if pr.state != stateOpen {
			continue
		}
		_, src := branches[pr.source]
		_, tgt := branches[pr.target]
		if src || tgt {
			ids = append(ids, pr.id)
		}
	}
	s.mu.Unlock()

	closesOnDelete := r.provider == GitHub || r.provider == GitLab || r.provider == Gitea ||
		r.provider == Forgejo || r.provider == BitbucketDataCenter
	for _, id := range ids {
		s.mu.Lock()
		pr := s.prs[id]
		if pr == nil || pr.state != stateOpen {
			s.mu.Unlock()
			continue
		}
		source, target, prevHead, number := pr.source, pr.target, pr.headSHA, pr.number
		s.mu.Unlock()

		srcAfter, srcChanged := branches[source]
		tgtAfter, tgtChanged := branches[target]
		if srcChanged && srcAfter == zeroSHA {
			if closesOnDelete {
				s.mu.Lock()
				if pr := s.prs[id]; pr != nil && pr.state == stateOpen {
					now := s.now()
					pr.state = stateClosed
					pr.closedAt = &now
					pr.version++
					pr.updatedAt = now
				}
				s.mu.Unlock()
				s.emitPREvent(r, id, "closed", pusher)
			}
			continue
		}
		if tgtChanged && tgtAfter != zeroSHA && r.provider != AzureDevOps {
			head := prevHead
			if tip, ok := s.branchSHA(r.dir, source); ok {
				head = tip
			}
			if head != "" && s.isAncestor(r.dir, head, tgtAfter) {
				mc := s.firstMergeOnAncestryPath(r.dir, head, tgtAfter)
				if mc == "" {
					mc = head
				}
				settled := false
				s.mu.Lock()
				if pr := s.prs[id]; pr != nil && pr.state == stateOpen {
					now := s.now()
					pr.state = stateMerged
					pr.headSHA = head
					pr.mergeCommitSHA = mc
					pr.previewMergeSHA = ""
					pr.conflicts = false
					pr.mergedAt = &now
					closed := now
					pr.closedAt = &closed
					pr.version++
					pr.completion = nil
					pr.asyncMerge = nil
					pr.updatedAt = now
					settled = true
				}
				s.mu.Unlock()
				if settled {
					s.deleteRef(r.dir, pullMergeRef(r.provider, number))
					s.emitPREvent(r, id, "merged", pusher)
				}
				continue
			}
		}
		s.refreshGitHeld(r, id)
	}
}

// ---- scheduler (B-AZ9, B-BB3) ----

// runScheduled lands due Azure DevOps completions and Bitbucket Cloud async merges.
func (s *Server) runScheduled() {
	now := s.now()
	s.mu.Lock()
	var completions, asyncs []int64
	for _, pr := range s.prs {
		if pr.state != stateOpen {
			continue
		}
		if pr.completion != nil && !now.Before(pr.completion.dueAt) {
			completions = append(completions, pr.id)
		}
		if pr.asyncMerge != nil && !now.Before(pr.asyncMerge.dueAt) {
			asyncs = append(asyncs, pr.id)
		}
	}
	s.mu.Unlock()
	slices.Sort(completions)
	slices.Sort(asyncs)
	for _, id := range completions {
		_ = s.landCompletion(id)
	}
	for _, id := range asyncs {
		s.landAsyncMerge(id)
	}
}

// errNoCompletion is returned when no Azure completion is queued.
var errNoCompletion = errors.New("no completion is queued")

// landCompletion lands a queued Azure DevOps completion now (B-AZ9). Failures are recorded on the PR.
func (s *Server) landCompletion(prID int64) error {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil || pr.completion == nil {
		s.mu.Unlock()
		return errNoCompletion
	}
	c := pr.completion
	r := s.repos[pr.repoID]
	if r == nil {
		s.mu.Unlock()
		return errNoCompletion
	}
	missing := s.missingRequiredLocked(r, pr)
	s.mu.Unlock()

	var failure string
	if len(missing) > 0 {
		failure = "rejectedByPolicy: required statuses " + strings.Join(missing, ", ") + " have not succeeded"
	} else {
		_, err := s.landMerge(r, prID, mergeOpts{
			author:       c.author,
			req:          c.message,
			squash:       c.strategy == "squash",
			expectedHead: c.expectedHead,
		})
		var hm *headMismatchError
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errMergeConflict):
			failure = "The pull request cannot be completed because it has merge conflicts."
		case errors.As(err, &hm):
			failure = "The source branch was updated after completion was requested."
		default:
			failure = err.Error()
		}
	}
	s.failCompletion(prID, c, failure)
	return nil
}

// failCompletion records a completion failure and clears the queue (when c is still the queued completion).
func (s *Server) failCompletion(prID int64, c *completion, failure string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.prs[prID]
	if pr == nil || pr.completion == nil || (c != nil && pr.completion != c) {
		return false
	}
	pr.completion = nil
	pr.completionFailure = failure
	pr.updatedAt = s.now()
	return true
}

// landAsyncMerge lands a due Bitbucket Cloud async merge and records the task outcome.
func (s *Server) landAsyncMerge(prID int64) {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil || pr.asyncMerge == nil {
		s.mu.Unlock()
		return
	}
	am := pr.asyncMerge
	r := s.repos[pr.repoID]
	s.mu.Unlock()
	if r == nil {
		return
	}
	_, err := s.landMerge(r, prID, mergeOpts{author: am.author, req: am.message, squash: am.strategy == "squash"})

	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.mergeTasks[am.task]
	if task != nil {
		task.done = true
		if err != nil {
			if errors.Is(err, errMergeConflict) {
				task.failure = "You can't merge until you resolve all merge conflicts."
			} else {
				task.failure = err.Error()
			}
		}
	}
	if pr := s.prs[prID]; pr != nil && pr.asyncMerge == am {
		pr.asyncMerge = nil
	}
}

// closePR closes an open pull request and emits the closed webhook.
func (s *Server) closePR(r *repo, prID int64, actor string) error {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil {
		s.mu.Unlock()
		return errPRNotFound
	}
	if pr.state != stateOpen {
		s.mu.Unlock()
		return errPRNotOpen
	}
	now := s.now()
	pr.state = stateClosed
	pr.closedAt = &now
	pr.version++
	pr.updatedAt = now
	pr.completion = nil
	pr.asyncMerge = nil
	s.mu.Unlock()
	s.emitPREvent(r, prID, "closed", actor)
	return nil
}

// errNotClosed is returned when reopening a pull request that is not closed.
var errNotClosed = errors.New("only closed pull requests can be reopened")

// reopenPR reopens a closed pull request, refreshes it and emits the reopened webhook.
func (s *Server) reopenPR(r *repo, prID int64, actor string) error {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil {
		s.mu.Unlock()
		return errPRNotFound
	}
	if pr.state != stateClosed {
		s.mu.Unlock()
		return errNotClosed
	}
	now := s.now()
	pr.state = stateOpen
	pr.closedAt = nil
	pr.version++
	pr.updatedAt = now
	pr.mergeScheduled = false
	s.mu.Unlock()
	s.refreshPR(r, prID)
	s.emitPREvent(r, prID, "reopened", actor)
	return nil
}

// createPR registers a new pull request (B-PR1) after the caller validated it, refreshes it and emits the
// opened webhook. When an open PR for (source, target) already exists it returns that PR as existing. guard, when
// set, runs under the store mutex in the same critical section that creates the PR; its error aborts creation.
func (s *Server) createPR(r *repo, title, body, source, target, author string, labels []string, guard func() error) (created, existing *pullRequest, err error) {
	s.mu.Lock()
	if guard != nil {
		if err := guard(); err != nil {
			s.mu.Unlock()
			return nil, nil, err
		}
	}
	if ex := s.openPRForLocked(r.id, source, target); ex != nil {
		s.mu.Unlock()
		return nil, ex, nil
	}
	pr := s.newPRLocked(r, title, body, source, target, author, labels)
	id := pr.id
	s.mu.Unlock()
	s.refreshPR(r, id)
	s.emitPREvent(r, id, "opened", author)
	return pr, nil, nil
}
