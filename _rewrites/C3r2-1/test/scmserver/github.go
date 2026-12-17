package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const ghAPI = "/api/v3"

func (s *Server) githubRoutes(rt *router) {
	// GitHub App (JWT) routes.
	rt.add(http.MethodGet, ghAPI+"/app", authGitHubApp, s.ghGetApp)
	rt.add(http.MethodGet, ghAPI+"/app/installations", authGitHubApp, s.ghListInstallations)
	rt.add(http.MethodPost, ghAPI+"/app/installations/{id}/access_tokens", authGitHubApp, s.ghAccessToken)
	rt.add(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/installation", authGitHubApp, s.ghAccountInstallation("owner"))
	rt.add(http.MethodGet, ghAPI+"/orgs/{account}/installation", authGitHubApp, s.ghAccountInstallation("account"))
	rt.add(http.MethodGet, ghAPI+"/users/{account}/installation", authGitHubApp, s.ghAccountInstallation("account"))

	// Token routes.
	rt.handle(http.MethodGet, ghAPI+"/user", func(c *reqCtx) { c.json(http.StatusOK, ghUserJSON(c.principal.name)) })
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}", s.ghGetRepo)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/pulls", s.ghListPulls)
	rt.handle(http.MethodPost, ghAPI+"/repos/{owner}/{repo}/pulls", s.ghCreatePull)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/pulls/{number}", s.ghGetPull)
	rt.handle(http.MethodPatch, ghAPI+"/repos/{owner}/{repo}/pulls/{number}", s.ghEditPull)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/pulls/{number}/merge", s.ghIsMerged)
	rt.handle(http.MethodPut, ghAPI+"/repos/{owner}/{repo}/pulls/{number}/merge", s.ghMerge)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/labels", s.ghListLabels)
	rt.handle(http.MethodPost, ghAPI+"/repos/{owner}/{repo}/labels", s.ghCreateLabel)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/issues/{number}/labels", s.ghListIssueLabels)
	rt.handle(http.MethodPost, ghAPI+"/repos/{owner}/{repo}/issues/{number}/labels", s.ghAddIssueLabels)
	rt.handle(http.MethodDelete, ghAPI+"/repos/{owner}/{repo}/issues/{number}/labels/{name}", s.ghRemoveIssueLabel)
	rt.handle(http.MethodPost, ghAPI+"/repos/{owner}/{repo}/check-runs", s.ghCreateCheckRun)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/check-runs/{id}", s.ghGetCheckRun)
	rt.handle(http.MethodPatch, ghAPI+"/repos/{owner}/{repo}/check-runs/{id}", s.ghUpdateCheckRun)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/commits/{ref}/check-runs", s.ghListCheckRuns)
	rt.handle(http.MethodPost, ghAPI+"/repos/{owner}/{repo}/statuses/{sha}", s.ghCreateStatus)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/commits/{ref}/status", s.ghCombinedStatus)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/commits/{ref}/statuses", s.ghListStatuses)
	rt.handle(http.MethodGet, ghAPI+"/repos/{owner}/{repo}/statuses/{ref}", s.ghListStatuses)
}

// ---- JSON ----

func ghUserJSON(login string) map[string]any {
	return map[string]any{"login": login, "id": stableUserID("user:" + login), "type": "User"}
}

func ghTime(t time.Time) any { return providerTime(GitHub, t) }

func ghRepoJSON(base string, r *repo) map[string]any {
	full := r.fullName()
	return map[string]any{
		"id":             r.id,
		"node_id":        fmt.Sprintf("R_%d", r.id),
		"name":           r.name,
		"full_name":      full,
		"owner":          map[string]any{"login": r.owner, "id": stableUserID("owner:" + strings.ToLower(r.owner)), "type": "Organization"},
		"private":        false,
		"visibility":     "public",
		"html_url":       base + "/" + full,
		"url":            base + ghAPI + "/repos/" + full,
		"clone_url":      base + "/" + full + ".git",
		"git_url":        base + "/" + full + ".git",
		"default_branch": r.defaultBranch,
		"fork":           r.parent != nil,
		"archived":       r.archived,
		"disabled":       false,
		"created_at":     ghTime(r.createdAt),
	}
}

func (s *Server) ghLabelJSONLocked(r *repo, name string) map[string]any {
	for _, l := range r.labels {
		if l.name == name {
			return map[string]any{"id": l.id, "node_id": fmt.Sprintf("LA_%d", l.id), "name": l.name, "color": l.color, "description": l.description, "default": false}
		}
	}
	id := s.labelNumberLocked(r.fullName() + "\x00" + name)
	return map[string]any{"id": id, "node_id": fmt.Sprintf("LA_%d", id), "name": name, "color": "ededed", "description": "", "default": false}
}

func (s *Server) ghPullJSONLocked(base string, pr *pullRequest) map[string]any {
	r := pr.repo
	now := s.now()
	labels := []any{}
	for _, l := range pr.labels {
		labels = append(labels, s.ghLabelJSONLocked(r, l))
	}
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeable any
	mergeableState := "unknown"
	if pr.state == stateOpen && pr.mergeabilityKnown(now) {
		mergeable = !pr.conflicts
		switch {
		case pr.conflicts:
			mergeableState = "dirty"
		case len(s.missingRequiredLocked(pr)) > 0:
			mergeableState = "blocked"
		default:
			mergeableState = "clean"
		}
	}
	mergeSHA := pr.previewMergeSHA
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
		mergeableState = "unknown"
	}
	var mergeCommit any
	if mergeSHA != "" {
		mergeCommit = mergeSHA
	}
	repoJSON := ghRepoJSON(base, r)
	ref := func(branch, sha string) map[string]any {
		return map[string]any{
			"label": r.owner + ":" + branch,
			"ref":   branch,
			"sha":   sha,
			"repo":  repoJSON,
			"user":  map[string]any{"login": r.owner, "type": "Organization"},
		}
	}
	apiURL := fmt.Sprintf("%s%s/repos/%s/pulls/%d", base, ghAPI, r.fullName(), pr.number)
	return map[string]any{
		"id":                    pr.id,
		"node_id":               fmt.Sprintf("PR_%d", pr.id),
		"number":                pr.number,
		"state":                 state,
		"locked":                false,
		"title":                 pr.title,
		"body":                  pr.body,
		"user":                  ghUserJSON(pr.author),
		"labels":                labels,
		"created_at":            ghTime(pr.createdAt),
		"updated_at":            ghTime(pr.updatedAt),
		"closed_at":             providerTimePtr(GitHub, pr.closedAt),
		"merged_at":             providerTimePtr(GitHub, pr.mergedAt),
		"merged":                pr.state == stateMerged,
		"mergeable":             mergeable,
		"mergeable_state":       mergeableState,
		"merge_commit_sha":      mergeCommit,
		"draft":                 false,
		"head":                  ref(pr.source, pr.headSHA),
		"base":                  ref(pr.target, pr.baseSHA),
		"html_url":              fmt.Sprintf("%s/%s/pull/%d", base, r.fullName(), pr.number),
		"url":                   apiURL,
		"diff_url":              fmt.Sprintf("%s/%s/pull/%d.diff", base, r.fullName(), pr.number),
		"patch_url":             fmt.Sprintf("%s/%s/pull/%d.patch", base, r.fullName(), pr.number),
		"issue_url":             fmt.Sprintf("%s%s/repos/%s/issues/%d", base, ghAPI, r.fullName(), pr.number),
		"author_association":    "OWNER",
		"maintainer_can_modify": false,
	}
}

// ---- helpers ----

// ghRepo resolves {owner}/{repo} for an authenticated request (B-GH3, B-ARCH2).
func (s *Server) ghRepo(c *reqCtx) (*repo, bool) {
	r := s.findRepo(GitHub, c.param("owner"), "", c.param("repo"))
	if r != nil && c.principal.installationID != 0 && !strings.EqualFold(c.principal.account, r.owner) {
		r = nil
	}
	if r == nil {
		c.err(http.StatusNotFound, "Not Found")
		return nil, false
	}
	if c.r.Method != http.MethodGet {
		s.mu.Lock()
		archived := r.archived
		s.mu.Unlock()
		if archived {
			c.err(http.StatusForbidden, "Repository was archived so is read-only.")
			return nil, false
		}
	}
	return r, true
}

// ghPR resolves {number} of r.
func (s *Server) ghPR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("number"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	c.err(http.StatusNotFound, "Not Found")
	return nil, false
}

func (s *Server) ghWritePull(c *reqCtx, status int, pr *pullRequest) {
	s.mu.Lock()
	body := s.ghPullJSONLocked(c.base(), pr)
	s.mu.Unlock()
	c.json(status, body)
}

func ghValidation(c *reqCtx, msg string, errs ...map[string]any) {
	writeGitHubError(c.w, http.StatusUnprocessableEntity, msg, errs)
}

// ---- app routes ----

func (s *Server) ghGetApp(c *reqCtx) {
	c.json(http.StatusOK, map[string]any{
		"id":          c.principal.appID,
		"slug":        "promoter-app",
		"node_id":     fmt.Sprintf("A_%d", c.principal.appID),
		"name":        "promoter-app",
		"owner":       map[string]any{"login": "promoter", "type": "Organization"},
		"description": "GitOps Promoter test app",
		"html_url":    c.base() + "/apps/promoter-app",
		"permissions": ghPermissions(),
		"events":      []string{"push", "pull_request"},
	})
}

func ghPermissions() map[string]string {
	return map[string]string{"contents": "write", "pull_requests": "write", "checks": "write", "statuses": "write", "metadata": "read"}
}

func (s *Server) ghInstallationJSON(c *reqCtx, inst GitHubInstallation) map[string]any {
	return map[string]any{
		"id":                   inst.ID,
		"app_id":               c.principal.appID,
		"app_slug":             "promoter-app",
		"target_type":          "Organization",
		"account":              map[string]any{"login": inst.Account, "id": stableUserID("owner:" + strings.ToLower(inst.Account)), "type": "Organization"},
		"repository_selection": "all",
		"access_tokens_url":    fmt.Sprintf("%s%s/app/installations/%d/access_tokens", c.base(), ghAPI, inst.ID),
		"html_url":             fmt.Sprintf("%s/settings/installations/%d", c.base(), inst.ID),
		"permissions":          ghPermissions(),
		"events":               []string{"push", "pull_request"},
	}
}

func (s *Server) ghListInstallations(c *reqCtx) {
	insts := s.appInstallations(c.principal.appID)
	pg := parsePage(c.r, "per_page", 30, 100)
	setLinkHeader(c.w, c.r, "per_page", pg, len(insts))
	out := []any{}
	for _, inst := range pageSlice(insts, pg) {
		out = append(out, s.ghInstallationJSON(c, inst))
	}
	c.json(http.StatusOK, out)
}

func (s *Server) ghAccessToken(c *reqCtx) {
	id, _ := strconv.ParseInt(c.param("id"), 10, 64)
	for _, inst := range s.appInstallations(c.principal.appID) {
		if inst.ID == id {
			token, expires := s.issueInstallationToken(c.principal.appID, inst)
			c.json(http.StatusCreated, map[string]any{
				"token":                token,
				"expires_at":           expires.UTC().Format(time.RFC3339),
				"permissions":          ghPermissions(),
				"repository_selection": "all",
			})
			return
		}
	}
	c.err(http.StatusNotFound, "Not Found")
}

func (s *Server) ghAccountInstallation(param string) handlerFunc {
	return func(c *reqCtx) {
		account := c.param(param)
		for _, inst := range s.appInstallations(c.principal.appID) {
			if strings.EqualFold(inst.Account, account) {
				c.json(http.StatusOK, s.ghInstallationJSON(c, inst))
				return
			}
		}
		c.err(http.StatusNotFound, "Not Found")
	}
}

// ---- repositories and pull requests ----

func (s *Server) ghGetRepo(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := ghRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

// ghResolveHeadOwner resolves owner within r's fork network (B-GH8).
func (s *Server) ghResolveHeadOwnerLocked(r *repo, owner string) *repo {
	root, _ := r.root()
	var best *repo
	bestDepth := 0
	for _, cand := range s.repos {
		if cand.provider != GitHub || cand.deleted || !strings.EqualFold(cand.owner, owner) {
			continue
		}
		cr, depth := cand.root()
		if cr != root {
			continue
		}
		if best == nil || depth < bestDepth || (depth == bestDepth && cand.id < best.id) {
			best, bestDepth = cand, depth
		}
	}
	return best
}

func (s *Server) ghListPulls(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	head := q.Get("head")
	baseFilter := q.Get("base")
	pg := parsePage(c.r, "per_page", 30, 100)

	s.mu.Lock()
	now := s.now()
	headOwner, headBranch, hasHead := strings.Cut(head, ":")
	var resolved *repo
	if hasHead {
		resolved = s.ghResolveHeadOwnerLocked(r, headOwner)
	}
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
			continue
		}
		switch state {
		case "open":
			if pr.state != stateOpen {
				continue
			}
		case "closed":
			if pr.state == stateOpen {
				continue
			}
		case "all":
		default:
			continue
		}
		if hasHead && (resolved != r || pr.source != headBranch) {
			continue
		}
		if baseFilter != "" && pr.target != baseFilter {
			continue
		}
		matched = append(matched, pr)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].number > matched[j].number })
	out := []any{}
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.ghPullJSONLocked(c.base(), pr))
	}
	s.mu.Unlock()
	setLinkHeader(c.w, c.r, "per_page", pg, len(matched))
	c.json(http.StatusOK, out)
}

func (s *Server) ghCreatePull(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Head  string  `json:"head"`
		Base  string  `json:"base"`
		Body  *string `json:"body"`
	}
	if !c.decode(&body) {
		return
	}
	title := ""
	if body.Title != nil {
		title = *body.Title
	}
	if title == "" || body.Head == "" || body.Base == "" {
		var errs []map[string]any
		for field, v := range map[string]string{"title": title, "head": body.Head, "base": body.Base} {
			if v == "" {
				errs = append(errs, map[string]any{"resource": "PullRequest", "field": field, "code": "missing_field"})
			}
		}
		sort.Slice(errs, func(i, j int) bool { return errs[i]["field"].(string) < errs[j]["field"].(string) })
		ghValidation(c, "Validation Failed", errs...)
		return
	}
	headBranch := body.Head
	if owner, branch, found := strings.Cut(body.Head, ":"); found {
		if !strings.EqualFold(owner, r.owner) {
			ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "head", "code": "invalid"})
			return
		}
		headBranch = branch
	}
	desc := ""
	if body.Body != nil {
		desc = *body.Body
	}
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: title, body: desc, source: headBranch, target: body.Base, author: c.principal.name,
		check: func(chk prCheck) error {
			switch {
			case !chk.headOK:
				ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "head", "code": "invalid"})
			case !chk.baseOK:
				ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "base", "code": "invalid"})
			case chk.existing != nil:
				msg := fmt.Sprintf("A pull request already exists for %s:%s.", r.owner, headBranch)
				ghValidation(c, msg, map[string]any{"resource": "PullRequest", "code": "custom", "message": msg})
			case chk.ancestor:
				msg := fmt.Sprintf("No commits between %s and %s", body.Base, headBranch)
				ghValidation(c, msg, map[string]any{"resource": "PullRequest", "code": "custom", "message": msg})
			default:
				return nil
			}
			return errAnswered
		},
	})
	if err != nil {
		if !errors.Is(err, errAnswered) {
			c.err(http.StatusNotFound, "Not Found")
		}
		return
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s%s/repos/%s/pulls/%d", c.base(), ghAPI, r.fullName(), pr.number))
	s.ghWritePull(c, http.StatusCreated, pr)
}

func (s *Server) ghGetPull(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	s.ghWritePull(c, http.StatusOK, pr)
}

func (s *Server) ghEditPull(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !c.decode(&body) {
		return
	}
	ctx := c.r.Context()
	if body.State != nil && *body.State != "open" && *body.State != "closed" {
		ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "state", "code": "invalid"})
		return
	}
	if body.Base != nil && *body.Base != "" {
		if _, ok := s.branchSHA(ctx, r.dir, *body.Base); !ok {
			ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "base", "code": "invalid"})
			return
		}
	}
	s.mu.Lock()
	if body.State != nil && *body.State == "open" && pr.state == stateMerged {
		s.mu.Unlock()
		ghValidation(c, "state cannot be changed. The pull request has been merged.")
		return
	}
	now := s.now()
	if body.Title != nil {
		pr.title = *body.Title
		pr.updatedAt = now
	}
	if body.Body != nil {
		pr.body = *body.Body
		pr.updatedAt = now
	}
	retarget := false
	if body.Base != nil && *body.Base != "" && *body.Base != pr.target && pr.state == stateOpen {
		pr.target = *body.Base
		pr.updatedAt = now
		retarget = true
	}
	state := pr.state
	s.mu.Unlock()
	if body.State != nil {
		switch {
		case *body.State == "closed" && state == stateOpen:
			_ = s.closePR(pr)
		case *body.State == "open" && state == stateClosed:
			_ = s.reopenPR(ctx, pr)
		}
	}
	if retarget {
		s.refresh(ctx, pr)
	}
	s.ghWritePull(c, http.StatusOK, pr)
}

func (s *Server) ghIsMerged(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	merged := pr.state == stateMerged
	s.mu.Unlock()
	if merged {
		c.empty(http.StatusNoContent)
		return
	}
	c.err(http.StatusNotFound, "Not Found")
}

func (s *Server) ghMerge(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	var body struct {
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
	}
	if !c.decode(&body) {
		return
	}
	squash := false
	switch body.MergeMethod {
	case "", "merge":
	case "squash":
		squash = true
	case "rebase":
		c.err(http.StatusMethodNotAllowed, "Rebase merges are not allowed on this repository.")
		return
	default:
		ghValidation(c, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "merge_method", "code": "invalid"})
		return
	}
	s.mu.Lock()
	open := pr.state == stateOpen
	missing := s.missingRequiredLocked(pr)
	sn := snapshotLocked(pr)
	s.mu.Unlock()
	if !open {
		c.err(http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	if len(missing) == 1 {
		c.err(http.StatusMethodNotAllowed, fmt.Sprintf("Required status check %q is expected.", missing[0]))
		return
	}
	if len(missing) > 1 {
		c.err(http.StatusMethodNotAllowed, fmt.Sprintf("%d of %d required status checks are expected.", len(missing), len(r.protectionCopy(s, sn.target))))
		return
	}
	mergeMsg, squashMsg := defaultMessages(sn, body.CommitMessage)
	if body.CommitTitle != "" {
		rest := body.CommitMessage
		if rest == "" {
			rest = sn.title
		}
		mergeMsg = body.CommitTitle + "\n\n" + rest
		squashMsg = mergeMsg
	}
	sha, err := s.landMerge(c.r.Context(), pr, landOpts{
		author: c.principal.name, squash: squash, mergeMessage: mergeMsg, squashMessage: squashMsg, expectedHead: body.SHA,
	})
	if err != nil {
		if errors.Is(err, errHeadMismatch) {
			c.err(http.StatusConflict, "Head branch was modified. Review and try the merge again.")
			return
		}
		c.err(http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	c.json(http.StatusOK, map[string]any{"sha": sha, "merged": true, "message": "Pull Request successfully merged"})
}

// protectionCopy returns the required contexts of branch.
func (r *repo) protectionCopy(s *Server, branch string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), r.protection[branch]...)
}

// ---- labels ----

var ghColorRe = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

func ghRepoLabelJSON(l *repoLabel) map[string]any {
	return map[string]any{"id": l.id, "node_id": fmt.Sprintf("LA_%d", l.id), "name": l.name, "color": l.color, "description": l.description, "default": false}
}

func (s *Server) ghListLabels(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pg := parsePage(c.r, "per_page", 30, 100)
	s.mu.Lock()
	all := append([]*repoLabel(nil), r.labels...)
	out := []any{}
	for _, l := range pageSlice(all, pg) {
		out = append(out, ghRepoLabelJSON(l))
	}
	s.mu.Unlock()
	setLinkHeader(c.w, c.r, "per_page", pg, len(all))
	c.json(http.StatusOK, out)
}

func (s *Server) ghCreateLabel(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !c.decode(&body) {
		return
	}
	if body.Name == "" {
		ghValidation(c, "Validation Failed", map[string]any{"resource": "Label", "field": "name", "code": "missing_field"})
		return
	}
	if body.Color == "" {
		body.Color = "ededed"
	}
	if !ghColorRe.MatchString(body.Color) {
		ghValidation(c, "Validation Failed", map[string]any{"resource": "Label", "field": "color", "code": "invalid"})
		return
	}
	s.mu.Lock()
	for _, l := range r.labels {
		if strings.EqualFold(l.name, body.Name) {
			s.mu.Unlock()
			ghValidation(c, "Validation Failed", map[string]any{"resource": "Label", "field": "name", "code": "already_exists"})
			return
		}
	}
	l := &repoLabel{id: s.newIDLocked(), name: body.Name, color: strings.ToLower(body.Color), description: body.Description}
	r.labels = append(r.labels, l)
	out := ghRepoLabelJSON(l)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) ghPRLabelsJSONLocked(r *repo, pr *pullRequest) []any {
	out := []any{}
	for _, name := range pr.labels {
		out = append(out, s.ghLabelJSONLocked(r, name))
	}
	return out
}

func (s *Server) ghListIssueLabels(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	out := s.ghPRLabelsJSONLocked(r, pr)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) ghAddIssueLabels(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	data, err := readBody(c.r)
	if err != nil {
		c.err(http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		var obj struct {
			Labels []string `json:"labels"`
		}
		if err2 := json.Unmarshal(data, &obj); err2 != nil {
			c.err(http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
			return
		}
		names = obj.Labels
	}
	s.mu.Lock()
	for _, name := range names {
		if name == "" {
			continue
		}
		found := false
		for _, l := range r.labels {
			if strings.EqualFold(l.name, name) {
				found = true
				name = l.name
				break
			}
		}
		if !found {
			r.labels = append(r.labels, &repoLabel{id: s.newIDLocked(), name: name, color: "ededed"})
		}
		if !containsString(pr.labels, name) {
			pr.labels = append(pr.labels, name)
		}
	}
	pr.updatedAt = s.now()
	out := s.ghPRLabelsJSONLocked(r, pr)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) ghRemoveIssueLabel(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	pr, ok := s.ghPR(c, r)
	if !ok {
		return
	}
	name := c.param("name")
	s.mu.Lock()
	idx := -1
	for i, l := range pr.labels {
		if strings.EqualFold(l, name) {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		c.err(http.StatusNotFound, "Label does not exist")
		return
	}
	pr.labels = append(pr.labels[:idx], pr.labels[idx+1:]...)
	pr.updatedAt = s.now()
	out := s.ghPRLabelsJSONLocked(r, pr)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

// ---- check runs (B-GH6) ----

var (
	ghCheckStatuses    = []string{"queued", "in_progress", "completed", "waiting", "requested", "pending"}
	ghCheckConclusions = []string{"action_required", "cancelled", "failure", "neutral", "success", "skipped", "stale", "timed_out"}
)

type ghCheckRunBody struct {
	Name        *string        `json:"name"`
	HeadSHA     *string        `json:"head_sha"`
	DetailsURL  *string        `json:"details_url"`
	ExternalID  *string        `json:"external_id"`
	Status      *string        `json:"status"`
	Conclusion  *string        `json:"conclusion"`
	StartedAt   *time.Time     `json:"started_at"`
	CompletedAt *time.Time     `json:"completed_at"`
	Output      map[string]any `json:"output"`
}

func (s *Server) ghCheckRunJSONLocked(base string, st *commitStatus) map[string]any {
	var conclusion any
	if st.conclusion != "" {
		conclusion = st.conclusion
	}
	output := map[string]any{"title": nil, "summary": nil, "text": nil, "annotations_count": 0}
	for k, v := range st.output {
		output[k] = v
	}
	return map[string]any{
		"id":           st.id,
		"node_id":      fmt.Sprintf("CR_%d", st.id),
		"head_sha":     st.sha,
		"name":         st.context,
		"status":       st.status,
		"conclusion":   conclusion,
		"details_url":  st.targetURL,
		"external_id":  st.externalID,
		"started_at":   providerTimePtr(GitHub, st.startedAt),
		"completed_at": providerTimePtr(GitHub, st.completedAt),
		"output":       output,
		"html_url":     fmt.Sprintf("%s/%s/runs/%d", base, st.repo.fullName(), st.id),
		"url":          fmt.Sprintf("%s%s/repos/%s/check-runs/%d", base, ghAPI, st.repo.fullName(), st.id),
		"app":          map[string]any{"id": 0, "slug": "promoter-app", "name": "promoter-app"},
	}
}

// ghValidateCheckRun validates a create/update body; it answers 422 and returns false on failure.
func ghValidateCheckRun(c *reqCtx, b *ghCheckRunBody) bool {
	fail := func(field string) bool {
		ghValidation(c, "Invalid request.\n\nInvalid value for \""+field+"\".", map[string]any{"resource": "CheckRun", "field": field, "code": "invalid"})
		return false
	}
	if b.DetailsURL != nil && *b.DetailsURL != "" {
		u, err := url.Parse(*b.DetailsURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fail("details_url")
		}
	} else if b.DetailsURL != nil {
		return fail("details_url")
	}
	if b.Output != nil {
		title, _ := b.Output["title"].(string)
		summary, _ := b.Output["summary"].(string)
		if title == "" || summary == "" {
			return fail("output")
		}
	}
	if b.Status != nil && !containsString(ghCheckStatuses, *b.Status) {
		return fail("status")
	}
	if b.Conclusion != nil {
		if !containsString(ghCheckConclusions, *b.Conclusion) {
			return fail("conclusion")
		}
		completed := "completed"
		b.Status = &completed
	} else if b.Status != nil && *b.Status == "completed" {
		ghValidation(c, "Invalid request.\n\nNo subschema in \"anyOf\" matched.\n\"conclusion\" wasn't supplied.",
			map[string]any{"resource": "CheckRun", "field": "conclusion", "code": "missing_field"})
		return false
	}
	return true
}

func (s *Server) ghRequireApp(c *reqCtx) bool {
	if c.principal.installationID == 0 {
		c.err(http.StatusForbidden, "You must authenticate via a GitHub App.")
		return false
	}
	return true
}

func applyCheckRun(st *commitStatus, b *ghCheckRunBody, now time.Time) {
	if b.Name != nil {
		st.context = *b.Name
	}
	if b.DetailsURL != nil {
		st.targetURL = *b.DetailsURL
	}
	if b.ExternalID != nil {
		st.externalID = *b.ExternalID
	}
	if b.Status != nil {
		st.status = *b.Status
	}
	if b.Conclusion != nil {
		st.conclusion = *b.Conclusion
	}
	if b.StartedAt != nil {
		t := *b.StartedAt
		st.startedAt = &t
	}
	if b.CompletedAt != nil {
		t := *b.CompletedAt
		st.completedAt = &t
	}
	if st.status == "completed" && st.completedAt == nil {
		t := now
		st.completedAt = &t
	}
	if b.Output != nil {
		st.output = b.Output
		if summary, ok := b.Output["summary"].(string); ok {
			st.description = summary
		}
	}
	st.state = st.status
	st.updatedAt = now
}

func (s *Server) ghCreateCheckRun(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok || !s.ghRequireApp(c) {
		return
	}
	var b ghCheckRunBody
	if !c.decode(&b) {
		return
	}
	if b.Name == nil || *b.Name == "" {
		ghValidation(c, "Invalid request.\n\n\"name\" wasn't supplied.", map[string]any{"resource": "CheckRun", "field": "name", "code": "missing_field"})
		return
	}
	if b.HeadSHA == nil || *b.HeadSHA == "" {
		ghValidation(c, "Invalid request.\n\n\"head_sha\" wasn't supplied.", map[string]any{"resource": "CheckRun", "field": "head_sha", "code": "missing_field"})
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, *b.HeadSHA)
	if !found || !strings.EqualFold(sha, *b.HeadSHA) {
		ghValidation(c, "No commit found for SHA: "+*b.HeadSHA)
		return
	}
	if !ghValidateCheckRun(c, &b) {
		return
	}
	if b.Status == nil {
		queued := "queued"
		b.Status = &queued
	}
	s.mu.Lock()
	now := s.now()
	st := &commitStatus{repo: r, sha: sha, checkRun: true, createdAt: now, creator: c.principal.name}
	applyCheckRun(st, &b, now)
	if st.startedAt == nil {
		t := now
		st.startedAt = &t
	}
	s.addStatusLocked(st)
	out := s.ghCheckRunJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) ghFindCheckRun(c *reqCtx, r *repo) (*commitStatus, bool) {
	id, err := strconv.ParseInt(c.param("id"), 10, 64)
	if err == nil {
		s.mu.Lock()
		for _, st := range s.statuses {
			if st.id == id && st.repo == r && st.checkRun {
				s.mu.Unlock()
				return st, true
			}
		}
		s.mu.Unlock()
	}
	c.err(http.StatusNotFound, "Not Found")
	return nil, false
}

func (s *Server) ghGetCheckRun(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	st, ok := s.ghFindCheckRun(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	out := s.ghCheckRunJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) ghUpdateCheckRun(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok || !s.ghRequireApp(c) {
		return
	}
	st, ok := s.ghFindCheckRun(c, r)
	if !ok {
		return
	}
	var b ghCheckRunBody
	if !c.decode(&b) {
		return
	}
	if b.Name != nil && *b.Name == "" {
		ghValidation(c, "Invalid request.\n\nInvalid value for \"name\".", map[string]any{"resource": "CheckRun", "field": "name", "code": "invalid"})
		return
	}
	if !ghValidateCheckRun(c, &b) {
		return
	}
	s.mu.Lock()
	applyCheckRun(st, &b, s.now())
	out := s.ghCheckRunJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) ghListCheckRuns(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("ref"))
	if !found {
		ghValidation(c, "No commit found for SHA: "+c.param("ref"))
		return
	}
	nameFilter := c.query("check_name")
	s.mu.Lock()
	runs := []any{}
	for _, st := range s.statusesForLocked(r, sha) {
		if st.checkRun && (nameFilter == "" || st.context == nameFilter) {
			runs = append(runs, s.ghCheckRunJSONLocked(c.base(), st))
		}
	}
	s.mu.Unlock()
	for i, j := 0, len(runs)-1; i < j; i, j = i+1, j-1 {
		runs[i], runs[j] = runs[j], runs[i]
	}
	c.json(http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": runs})
}

// ---- commit statuses ----

func (s *Server) ghStatusJSONLocked(base string, st *commitStatus) map[string]any {
	return map[string]any{
		"id":          st.id,
		"node_id":     fmt.Sprintf("SC_%d", st.id),
		"state":       st.state,
		"description": st.description,
		"target_url":  st.targetURL,
		"context":     st.context,
		"created_at":  ghTime(st.createdAt),
		"updated_at":  ghTime(st.updatedAt),
		"creator":     ghUserJSON(st.creator),
		"url":         fmt.Sprintf("%s%s/repos/%s/statuses/%s", base, ghAPI, st.repo.fullName(), st.sha),
	}
}

func (s *Server) ghCreateStatus(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !c.decode(&body) {
		return
	}
	switch body.State {
	case "error", "failure", "pending", "success":
	default:
		ghValidation(c, "Validation Failed", map[string]any{"resource": "Status", "field": "state", "code": "custom",
			"message": "state is not included in the list"})
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		ghValidation(c, "No commit found for SHA: "+c.param("sha"))
		return
	}
	if body.Context == "" {
		body.Context = "default"
	}
	s.mu.Lock()
	now := s.now()
	st := &commitStatus{repo: r, sha: sha, context: body.Context, state: body.State, description: body.Description,
		targetURL: body.TargetURL, createdAt: now, updatedAt: now, creator: c.principal.name}
	s.addStatusLocked(st)
	out := s.ghStatusJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) ghLatestStatusesLocked(r *repo, sha string) []*commitStatus {
	latest := map[string]*commitStatus{}
	var order []string
	for _, st := range s.statusesForLocked(r, sha) {
		if st.checkRun {
			continue
		}
		if _, ok := latest[st.context]; !ok {
			order = append(order, st.context)
		}
		latest[st.context] = st
	}
	out := make([]*commitStatus, 0, len(order))
	for _, ctx := range order {
		out = append(out, latest[ctx])
	}
	return out
}

func (s *Server) ghCombinedStatus(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("ref"))
	if !found {
		ghValidation(c, "No commit found for SHA: "+c.param("ref"))
		return
	}
	s.mu.Lock()
	latest := s.ghLatestStatusesLocked(r, sha)
	state := "success"
	if len(latest) == 0 {
		state = "pending"
	}
	statuses := []any{}
	for _, st := range latest {
		switch st.state {
		case "error", "failure":
			state = "failure"
		case "pending":
			if state != "failure" {
				state = "pending"
			}
		}
		statuses = append(statuses, s.ghStatusJSONLocked(c.base(), st))
	}
	repoJSON := ghRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{
		"state": state, "sha": sha, "total_count": len(statuses), "statuses": statuses, "repository": repoJSON,
	})
}

func (s *Server) ghListStatuses(c *reqCtx) {
	r, ok := s.ghRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("ref"))
	if !found {
		c.json(http.StatusOK, []any{})
		return
	}
	pg := parsePage(c.r, "per_page", 30, 100)
	s.mu.Lock()
	var all []*commitStatus
	for _, st := range s.statusesForLocked(r, sha) {
		if !st.checkRun {
			all = append([]*commitStatus{st}, all...)
		}
	}
	out := []any{}
	for _, st := range pageSlice(all, pg) {
		out = append(out, s.ghStatusJSONLocked(c.base(), st))
	}
	s.mu.Unlock()
	setLinkHeader(c.w, c.r, "per_page", pg, len(all))
	c.json(http.StatusOK, out)
}
