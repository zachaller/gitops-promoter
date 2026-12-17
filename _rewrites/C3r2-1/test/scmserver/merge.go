package scmserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Merge errors.
var (
	errPRNotOpen      = errors.New("pull request is not open")
	errMergeConflict  = errors.New("merge conflict")
	errHeadMismatch   = errors.New("head mismatch")
	errBranchNotFound = errors.New("branch not found")
	errAnswered       = errors.New("response already written")
)

// pullRefs returns the provider's pull head ref and merge ref for PR number n.
func pullRefs(p Provider, n int) (head, merge string) {
	switch p {
	case GitLab:
		return fmt.Sprintf("refs/merge-requests/%d/head", n), fmt.Sprintf("refs/merge-requests/%d/merge", n)
	case BitbucketDataCenter:
		return fmt.Sprintf("refs/pull-requests/%d/from", n), fmt.Sprintf("refs/pull-requests/%d/merge", n)
	default:
		return fmt.Sprintf("refs/pull/%d/head", n), fmt.Sprintf("refs/pull/%d/merge", n)
	}
}

// ---- creation ----

// prCheck is what a provider's create handler sees before a PR is created.
type prCheck struct {
	head     string
	base     string
	headOK   bool
	baseOK   bool
	ancestor bool // head is contained in base
	existing *pullRequest
}

// prCreate describes a PR to create.
type prCreate struct {
	title  string
	body   string
	source string
	target string
	author string
	labels []string
	// check runs under s.mu; a non-nil error aborts the creation (errAnswered when it wrote a response).
	check func(c prCheck) error
}

// createPR creates a PR (B-PR1): it refreshes it and emits the opened webhook.
func (s *Server) createPR(ctx context.Context, r *repo, req prCreate) (*pullRequest, error) {
	listLag := s.Behavior(r.provider).ListLag.Duration
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	head, headOK := s.branchSHA(ctx, r.dir, req.source)
	base, baseOK := s.branchSHA(ctx, r.dir, req.target)
	ancestor := headOK && baseOK && s.isAncestor(ctx, r.dir, head, base)

	s.mu.Lock()
	if r.deleted {
		s.mu.Unlock()
		return nil, errNotFound
	}
	chk := prCheck{head: head, base: base, headOK: headOK, baseOK: baseOK, ancestor: ancestor,
		existing: r.openPRFor(req.source, req.target)}
	if req.check != nil {
		if err := req.check(chk); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if !headOK || !baseOK {
		s.mu.Unlock()
		return nil, errBranchNotFound
	}
	var number int
	if r.provider == AzureDevOps {
		key := strings.ToLower(r.owner)
		s.azureNumbers[key]++
		number = s.azureNumbers[key]
	} else {
		r.nextNumber++
		number = r.nextNumber
	}
	now := s.now()
	pr := &pullRequest{
		id:          s.newIDLocked(),
		repo:        r,
		number:      number,
		title:       req.title,
		body:        req.body,
		source:      req.source,
		target:      req.target,
		author:      req.author,
		state:       stateOpen,
		labels:      dedupe(req.labels),
		createdAt:   now,
		updatedAt:   now,
		hiddenUntil: now.Add(listLag),
	}
	r.prs = append(r.prs, pr)
	s.mu.Unlock()

	s.refreshLocked(ctx, pr)
	s.emitPREvent(pr, "opened")
	return pr, nil
}

func dedupe(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// ---- refresh (B-REFRESH) ----

// refreshLocked recomputes an open PR's head, base, preview merge and mergeability. Caller holds the repo's gitMu.
func (s *Server) refreshLocked(ctx context.Context, pr *pullRequest) {
	s.mu.Lock()
	if pr.deleted || pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	r := pr.repo
	p, dir := r.provider, r.dir
	src, tgt, number := pr.source, pr.target, pr.number
	prevHead, prevBase, prevPreview, prevConflicts := pr.headSHA, pr.baseSHA, pr.previewMergeSHA, pr.conflicts
	s.mu.Unlock()

	head, okH := s.branchSHA(ctx, dir, src)
	base, okB := s.branchSHA(ctx, dir, tgt)
	if !okH || !okB {
		return
	}
	headRef, mergeRef := pullRefs(p, number)
	if err := s.updateRef(ctx, dir, headRef, head, ""); err != nil {
		s.logger.Warn("update pull head ref", "error", err)
	}
	preview, conflict := prevPreview, prevConflicts
	if head != prevHead || base != prevBase || (prevPreview == "" && !prevConflicts) {
		tree, c, err := s.mergeTree(ctx, dir, base, head)
		if err != nil {
			s.logger.Warn("merge-tree", "error", err)
			return
		}
		conflict = c
		if conflict {
			preview = ""
			s.deleteRef(ctx, dir, mergeRef)
		} else {
			msg := fmt.Sprintf("Merge %s into %s", head, base)
			if p == AzureDevOps {
				msg = fmt.Sprintf("Merge pull request %d from %s into %s", number, src, tgt)
			}
			bot := botIdentity(p)
			sha, err := s.commitTree(ctx, dir, tree, []string{base, head}, msg, bot, bot)
			if err != nil {
				s.logger.Warn("create preview merge", "error", err)
				return
			}
			preview = sha
			if err := s.updateRef(ctx, dir, mergeRef, sha, ""); err != nil {
				s.logger.Warn("update merge ref", "error", err)
			}
		}
	}
	delay := s.Behavior(p).MergeabilityDelay.Duration

	s.mu.Lock()
	defer s.mu.Unlock()
	if pr.deleted || pr.state != stateOpen {
		return
	}
	now := s.now()
	changed := false
	headChanged := pr.headSHA != head
	baseChanged := pr.baseSHA != base
	if headChanged {
		if pr.headSHA != "" {
			pr.version++
		}
		if p == AzureDevOps {
			reason := "push"
			if len(pr.iterations) == 0 {
				reason = "create"
			}
			pr.iterations = append(pr.iterations, prIteration{id: len(pr.iterations) + 1, head: head, base: base, reason: reason, created: now})
		}
		changed = true
	}
	if headChanged || baseChanged || !pr.mergeScheduled {
		pr.mergeableAt = now.Add(delay)
		pr.mergeScheduled = true
		if pr.completion == nil {
			pr.completionFailure = ""
		}
		changed = true
	}
	if pr.conflicts != conflict || pr.previewMergeSHA != preview {
		changed = true
	}
	pr.headSHA, pr.baseSHA = head, base
	pr.conflicts, pr.previewMergeSHA = conflict, preview
	if changed {
		pr.updatedAt = now
	}
}

// refresh takes the repo's git mutex and refreshes pr.
func (s *Server) refresh(ctx context.Context, pr *pullRequest) {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.refreshLocked(ctx, pr)
}

// ---- merging (B-MERGE) ----

type landOpts struct {
	author        string
	squash        bool
	mergeMessage  string
	squashMessage string
	expectedHead  string
}

// prSnapshot is the PR data needed for default messages.
type prSnapshot struct {
	provider Provider
	number   int
	title    string
	source   string
	target   string
	owner    string
	fullName string
}

func snapshotLocked(pr *pullRequest) prSnapshot {
	return prSnapshot{
		provider: pr.repo.provider, number: pr.number, title: pr.title, source: pr.source, target: pr.target,
		owner: pr.repo.owner, fullName: pr.repo.fullName(),
	}
}

func (s *Server) snapshot(pr *pullRequest) prSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return snapshotLocked(pr)
}

// defaultMessages returns the B-MSG merge and squash messages for requested message req.
func defaultMessages(sn prSnapshot, req string) (merge, squash string) {
	n := sn.number
	switch sn.provider {
	case GitHub:
		body := req
		if body == "" {
			body = sn.title
		}
		merge = fmt.Sprintf("Merge pull request #%d from %s/%s\n\n%s", n, sn.owner, sn.source, body)
		squash = req
		if squash == "" {
			squash = fmt.Sprintf("%s (#%d)", sn.title, n)
		}
	case GitLab:
		merge = req
		if merge == "" {
			merge = fmt.Sprintf("Merge branch '%s' into '%s'\n\n%s\n\nSee merge request %s!%d", sn.source, sn.target, sn.title, sn.fullName, n)
		}
		squash = sn.title
	case AzureDevOps:
		merge = req
		if merge == "" {
			merge = fmt.Sprintf("Merged PR %d: %s", n, sn.title)
		}
		squash = merge
	case BitbucketCloud:
		merge = req
		if merge == "" {
			merge = fmt.Sprintf("Merged in %s (pull request #%d)\n\n%s", sn.source, n, sn.title)
		}
		squash = req
		if squash == "" {
			squash = fmt.Sprintf("%s (pull request #%d)", sn.title, n)
		}
	case Gitea, Forgejo:
		merge = fmt.Sprintf("Merge pull request '%s' (#%d) from %s into %s", sn.title, n, sn.source, sn.target)
		if req != "" {
			merge += "\n\n" + req
		}
		squash = req
		if squash == "" {
			squash = fmt.Sprintf("%s (#%d)", sn.title, n)
		}
	case BitbucketDataCenter:
		merge = fmt.Sprintf("Merge pull request #%d in %s from %s to %s", n, sn.fullName, sn.source, sn.target)
		if req != "" {
			merge += "\n\n" + req
		}
		squash = merge
	}
	return merge, squash
}

// landMergeLocked lands a merge of pr. Caller holds the repo's gitMu. On success it emits the merged webhook and
// processes the target branch change as a push by the author.
func (s *Server) landMergeLocked(ctx context.Context, pr *pullRequest, o landOpts) (string, error) {
	s.mu.Lock()
	if pr.deleted || pr.state != stateOpen {
		s.mu.Unlock()
		return "", errPRNotOpen
	}
	r := pr.repo
	p, dir := r.provider, r.dir
	src, tgt, number := pr.source, pr.target, pr.number
	sn := snapshotLocked(pr)
	s.mu.Unlock()

	head, ok := s.branchSHA(ctx, dir, src)
	if !ok {
		return "", fmt.Errorf("source branch %s: %w", src, errBranchNotFound)
	}
	base, ok := s.branchSHA(ctx, dir, tgt)
	if !ok {
		return "", fmt.Errorf("target branch %s: %w", tgt, errBranchNotFound)
	}
	if o.expectedHead != "" && !strings.EqualFold(o.expectedHead, head) {
		return "", fmt.Errorf("%w: expected %s but the head is %s", errHeadMismatch, o.expectedHead, head)
	}
	tree, conflict, err := s.mergeTree(ctx, dir, base, head)
	if err != nil {
		return "", err
	}
	if conflict {
		s.mu.Lock()
		pr.conflicts = true
		s.mu.Unlock()
		return "", errMergeConflict
	}
	defMerge, defSquash := defaultMessages(sn, "")
	if o.mergeMessage == "" {
		o.mergeMessage = defMerge
	}
	if o.squashMessage == "" {
		o.squashMessage = defSquash
	}
	author := principalIdentity(p, o.author)
	committer := botIdentity(p)
	if p == BitbucketDataCenter {
		committer = author
	}
	var mergeSHA, squashSHA string
	switch {
	case o.squash && p == GitLab:
		squashSHA, err = s.commitTree(ctx, dir, tree, []string{base}, o.squashMessage, author, committer)
		if err != nil {
			return "", err
		}
		mergeSHA, err = s.commitTree(ctx, dir, tree, []string{base, squashSHA}, o.mergeMessage, author, committer)
	case o.squash:
		squashSHA, err = s.commitTree(ctx, dir, tree, []string{base}, o.squashMessage, author, committer)
		mergeSHA = squashSHA
	default:
		mergeSHA, err = s.commitTree(ctx, dir, tree, []string{base, head}, o.mergeMessage, author, committer)
	}
	if err != nil {
		return "", err
	}
	if err := s.updateRef(ctx, dir, "refs/heads/"+tgt, mergeSHA, base); err != nil {
		return "", err
	}
	_, mergeRef := pullRefs(p, number)
	s.deleteRef(ctx, dir, mergeRef)

	s.mu.Lock()
	now := s.now()
	pr.state = stateMerged
	pr.headSHA = head
	pr.baseSHA = base
	pr.mergeCommitSHA = mergeSHA
	pr.squashCommitSHA = squashSHA
	pr.squashed = o.squash
	pr.mergedAt = &now
	closed := now
	pr.closedAt = &closed
	pr.version++
	pr.completion = nil
	pr.asyncMerge = nil
	pr.conflicts = false
	pr.updatedAt = now
	s.mu.Unlock()

	s.emitPREvent(pr, "merged")
	s.processRefChangesLocked(ctx, r, []refChange{{ref: "refs/heads/" + tgt, before: base, after: mergeSHA}}, o.author)
	return mergeSHA, nil
}

// landMerge takes the repo's git mutex and lands a merge.
func (s *Server) landMerge(ctx context.Context, pr *pullRequest, o landOpts) (string, error) {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	return s.landMergeLocked(ctx, pr, o)
}

// ---- state transitions ----

// closePR closes an open PR and emits the closed webhook.
func (s *Server) closePR(pr *pullRequest) error { return s.closePRChecked(pr, nil) }

// closePRChecked is closePR with a check that runs under s.mu before the state test; a non-nil error from it
// aborts the close.
func (s *Server) closePRChecked(pr *pullRequest, check func() error) error {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.mu.Lock()
	if check != nil {
		if err := check(); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if pr.deleted || pr.state != stateOpen {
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
	s.emitPREvent(pr, "closed")
	return nil
}

var errNotClosed = errors.New("only closed pull requests can be reopened")

// reopenPR reopens a closed PR, emits the reopened webhook and refreshes it.
func (s *Server) reopenPR(ctx context.Context, pr *pullRequest) error {
	return s.reopenPRChecked(ctx, pr, nil)
}

// reopenPRChecked is reopenPR with a check that runs under s.mu before the state test.
func (s *Server) reopenPRChecked(ctx context.Context, pr *pullRequest, check func() error) error {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.mu.Lock()
	if check != nil {
		if err := check(); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if pr.deleted || pr.state != stateClosed {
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
	s.emitPREvent(pr, "reopened")
	s.refreshLocked(ctx, pr)
	return nil
}

// ---- ref changes (B-REF) ----

// processRefChangesLocked emits push webhooks and settles the repo's open PRs. Caller holds the repo's gitMu.
func (s *Server) processRefChangesLocked(ctx context.Context, r *repo, changes []refChange, pusher string) {
	branchChanges := map[string]refChange{}
	for _, ch := range changes {
		if strings.HasPrefix(ch.ref, "refs/heads/") || strings.HasPrefix(ch.ref, "refs/tags/") {
			s.emitPush(ctx, r, ch, pusher)
		}
		if b, ok := strings.CutPrefix(ch.ref, "refs/heads/"); ok {
			branchChanges[b] = ch
		}
	}
	if len(branchChanges) == 0 {
		return
	}
	s.mu.Lock()
	p, dir := r.provider, r.dir
	var affected []*pullRequest
	for _, pr := range r.prs {
		if pr.deleted || pr.state != stateOpen {
			continue
		}
		_, srcChanged := branchChanges[pr.source]
		_, tgtChanged := branchChanges[pr.target]
		if srcChanged || tgtChanged {
			affected = append(affected, pr)
		}
	}
	s.mu.Unlock()

	for _, pr := range affected {
		s.mu.Lock()
		src, tgt, prevHead, number := pr.source, pr.target, pr.headSHA, pr.number
		s.mu.Unlock()
		srcCh, srcChanged := branchChanges[src]
		tgtCh, tgtChanged := branchChanges[tgt]
		if srcChanged && srcCh.after == zeroSHA {
			switch p {
			case GitHub, GitLab, Gitea, Forgejo, BitbucketDataCenter:
				if s.closeOnSourceDelete(pr) {
					s.emitPREvent(pr, "closed")
				}
				continue
			default:
			}
		}
		if tgtChanged && tgtCh.after != zeroSHA && p != AzureDevOps {
			head, ok := s.branchSHA(ctx, dir, src)
			if !ok {
				head = prevHead
			}
			if head != "" && s.isAncestor(ctx, dir, head, tgtCh.after) {
				mergeSHA := head
				out, err := s.git(ctx, dir, nil, nil, "rev-list", "--ancestry-path", "--merges", "--reverse", head+".."+tgtCh.after)
				if err == nil {
					if fields := strings.Fields(string(out)); len(fields) > 0 {
						mergeSHA = fields[0]
					}
				}
				_, mergeRef := pullRefs(p, number)
				s.deleteRef(ctx, dir, mergeRef)
				s.mu.Lock()
				ok := !pr.deleted && pr.state == stateOpen
				if ok {
					now := s.now()
					pr.state = stateMerged
					pr.headSHA = head
					pr.baseSHA = tgtCh.before
					pr.mergeCommitSHA = mergeSHA
					pr.mergedAt = &now
					closed := now
					pr.closedAt = &closed
					pr.version++
					pr.previewMergeSHA = ""
					pr.completion = nil
					pr.asyncMerge = nil
					pr.updatedAt = now
				}
				s.mu.Unlock()
				if ok {
					s.emitPREvent(pr, "merged")
				}
				continue
			}
		}
		s.refreshLocked(ctx, pr)
	}
}

func (s *Server) closeOnSourceDelete(pr *pullRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pr.deleted || pr.state != stateOpen {
		return false
	}
	now := s.now()
	pr.state = stateClosed
	pr.closedAt = &now
	pr.version++
	pr.updatedAt = now
	pr.completion = nil
	pr.asyncMerge = nil
	return true
}

// ---- admin commits and branches (B13, B14) ----

// Commit creates a commit on a branch (B13).
func (s *Server) Commit(ctx context.Context, repoID int64, req CommitRequest) (CommitResponse, error) {
	if req.Branch == "" {
		return CommitResponse{}, badRequest(errors.New("branch is required"))
	}
	s.mu.Lock()
	r, err := s.repoByIDLocked(repoID)
	s.mu.Unlock()
	if err != nil {
		return CommitResponse{}, err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	dir := r.dir
	before, exists := s.branchSHA(ctx, dir, req.Branch)
	parent := ""
	switch {
	case req.Orphan:
	case req.Parent != "":
		sha, ok := s.resolveCommit(ctx, dir, req.Parent)
		if !ok {
			return CommitResponse{}, badRequest(fmt.Errorf("parent %q: %w", req.Parent, errNotFoundRevision))
		}
		parent = sha
	case exists:
		parent = before
	default:
		if sha, ok := s.branchSHA(ctx, dir, r.defaultBranch); ok {
			parent = sha
		}
	}
	msg := req.Message
	if msg == "" {
		msg = "Update " + req.Branch
	}
	author := defaultAuthor()
	if req.AuthorName != "" {
		author.name = req.AuthorName
	}
	if req.AuthorEmail != "" {
		author.email = req.AuthorEmail
	}
	sha, err := s.writeCommit(ctx, dir, parent, req.Orphan, req.Files, req.Delete, msg, author, author)
	if err != nil {
		return CommitResponse{}, err
	}
	if !exists {
		before = zeroSHA
	}
	if exists && !req.Force && !s.isAncestor(ctx, dir, before, sha) {
		return CommitResponse{}, badRequest(fmt.Errorf("commit %s does not descend from %s (set force to rewrite the branch)", sha, before))
	}
	for ref, text := range req.Notes {
		if _, err := s.git(ctx, dir, identityEnv(author, author), nil, "notes", "--ref", ref, "add", "-f", "-m", text, sha); err != nil {
			return CommitResponse{}, err
		}
	}
	if err := s.updateRef(ctx, dir, "refs/heads/"+req.Branch, sha, before); err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesLocked(ctx, r, []refChange{{ref: "refs/heads/" + req.Branch, before: before, after: sha}}, "scmserver")
	return CommitResponse{SHA: sha, Before: before}, nil
}

var errNotFoundRevision = errors.New("revision not found")

// SetBranch points a branch at an existing commit (B14).
func (s *Server) SetBranch(ctx context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error) {
	if branch == "" {
		return CommitResponse{}, badRequest(errors.New("branch is required"))
	}
	s.mu.Lock()
	r, err := s.repoByIDLocked(repoID)
	s.mu.Unlock()
	if err != nil {
		return CommitResponse{}, err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	dir := r.dir
	sha, ok := s.resolveCommit(ctx, dir, req.SHA)
	if !ok {
		return CommitResponse{}, badRequest(fmt.Errorf("commit %q: %w", req.SHA, errNotFoundRevision))
	}
	before, exists := s.branchSHA(ctx, dir, branch)
	if !exists {
		before = zeroSHA
	}
	if exists && before == sha {
		return CommitResponse{SHA: sha, Before: before}, nil
	}
	if exists && !req.Force && !s.isAncestor(ctx, dir, before, sha) {
		return CommitResponse{}, badRequest(fmt.Errorf("%s does not descend from %s (set force to rewrite the branch)", sha, before))
	}
	if err := s.updateRef(ctx, dir, "refs/heads/"+branch, sha, before); err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesLocked(ctx, r, []refChange{{ref: "refs/heads/" + branch, before: before, after: sha}}, "scmserver")
	return CommitResponse{SHA: sha, Before: before}, nil
}

// ---- required statuses ----

// requiredMissingLocked returns the required contexts not satisfied for pr, per provider rules.
func (s *Server) requiredMissingLocked(pr *pullRequest) []string {
	switch pr.repo.provider {
	case AzureDevOps:
		return s.azureMissingLocked(pr)
	case BitbucketDataCenter:
		return s.bbdcMissingLocked(pr)
	default:
		return s.missingRequiredLocked(pr)
	}
}

// azureMissingLocked evaluates required statuses on PR statuses (B-AZ10).
func (s *Server) azureMissingLocked(pr *pullRequest) []string {
	required := pr.repo.protection[pr.target]
	var missing []string
	latestIter := len(pr.iterations)
	for _, c := range required {
		var latest *prStatus
		for _, st := range pr.prStatuses {
			if st.context == c || (st.genre != "" && st.genre+"/"+st.context == c) {
				latest = st
			}
		}
		if latest == nil || !strings.EqualFold(latest.state, "succeeded") ||
			(latest.iterationID != 0 && latest.iterationID != latestIter) {
			missing = append(missing, c)
		}
	}
	return missing
}

// bbdcMissingLocked evaluates required builds (B-BBDC8).
func (s *Server) bbdcMissingLocked(pr *pullRequest) []string {
	required := pr.repo.protection[pr.target]
	if len(required) == 0 {
		return nil
	}
	statuses := s.statusesForLocked(pr.repo, pr.headSHA)
	var missing []string
	for _, k := range required {
		var latest *commitStatus
		for _, st := range statuses {
			if st.legacy || st.parent != k {
				continue
			}
			if latest == nil || !st.updatedAt.Before(latest.updatedAt) {
				latest = st
			}
		}
		if latest == nil || latest.state != "SUCCESSFUL" {
			missing = append(missing, k)
		}
	}
	return missing
}

// ---- scheduler (B2, B-AZ9, B-BB3) ----

func (s *Server) runScheduler(ctx context.Context) {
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
	now := s.now()
	var completions, merges []*pullRequest
	s.mu.Lock()
	for _, r := range s.repos {
		for _, pr := range r.prs {
			if pr.deleted || pr.state != stateOpen {
				continue
			}
			if pr.completion != nil && !now.Before(pr.completion.due) {
				completions = append(completions, pr)
			}
			if pr.asyncMerge != nil && !now.Before(pr.asyncMerge.due) {
				merges = append(merges, pr)
			}
		}
	}
	s.mu.Unlock()
	for _, pr := range completions {
		s.landCompletion(ctx, pr)
	}
	for _, pr := range merges {
		s.landAsyncMerge(ctx, pr)
	}
}

// landCompletion lands a queued Azure DevOps completion (B-AZ9).
func (s *Server) landCompletion(ctx context.Context, pr *pullRequest) {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.mu.Lock()
	c := pr.completion
	if c == nil || pr.deleted || pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	missing := s.azureMissingLocked(pr)
	sn := snapshotLocked(pr)
	s.mu.Unlock()
	fail := func(msg string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if pr.completion == c {
			pr.completion = nil
			pr.completionFailure = msg
			pr.updatedAt = s.now()
		}
	}
	if len(missing) > 0 {
		fail("rejectedByPolicy: required statuses " + strings.Join(missing, ", ") + " have not succeeded")
		return
	}
	msg, _ := defaultMessages(sn, c.message)
	_, err := s.landMergeLocked(ctx, pr, landOpts{author: c.author, squash: c.squash, mergeMessage: msg, squashMessage: msg, expectedHead: c.expectedHead})
	switch {
	case err == nil:
		if c.deleteSource {
			s.deleteBranchLocked(ctx, pr.repo, sn.source, c.author)
		}
	case errors.Is(err, errMergeConflict):
		fail("The pull request cannot be completed because it has merge conflicts.")
	case errors.Is(err, errHeadMismatch):
		fail("The source branch was updated after completion was requested.")
	default:
		fail(err.Error())
	}
}

// deleteBranchLocked deletes a branch and processes the change. Caller holds the repo's gitMu.
func (s *Server) deleteBranchLocked(ctx context.Context, r *repo, branch, pusher string) {
	sha, ok := s.branchSHA(ctx, r.dir, branch)
	if !ok {
		return
	}
	if err := s.updateRef(ctx, r.dir, "refs/heads/"+branch, zeroSHA, sha); err != nil {
		_, err = s.git(ctx, r.dir, nil, nil, "update-ref", "-d", "refs/heads/"+branch, sha)
		if err != nil {
			return
		}
	}
	s.processRefChangesLocked(ctx, r, []refChange{{ref: "refs/heads/" + branch, before: sha, after: zeroSHA}}, pusher)
}

// landAsyncMerge lands a due Bitbucket Cloud asynchronous merge.
func (s *Server) landAsyncMerge(ctx context.Context, pr *pullRequest) {
	pr.repo.gitMu.Lock()
	defer pr.repo.gitMu.Unlock()
	s.mu.Lock()
	t := pr.asyncMerge
	if t == nil || pr.deleted || pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	closeSource := pr.closeSourceBranch
	src := pr.source
	s.mu.Unlock()
	_, err := s.landMergeLocked(ctx, pr, landOpts{author: t.author, squash: t.squash, mergeMessage: t.message, squashMessage: t.message})
	s.mu.Lock()
	if err != nil {
		t.status = "FAILED"
		t.failure = err.Error()
		if errors.Is(err, errMergeConflict) {
			t.failure = "You can't merge until you resolve all merge conflicts."
		}
		if pr.asyncMerge == t {
			pr.asyncMerge = nil
		}
	} else {
		t.status = "SUCCESS"
	}
	s.mu.Unlock()
	if err == nil && closeSource {
		s.deleteBranchLocked(ctx, pr.repo, src, t.author)
	}
}
