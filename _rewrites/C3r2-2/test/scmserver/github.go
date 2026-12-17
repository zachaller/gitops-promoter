package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// githubRoutes registers the GitHub REST API (B-GH).
func (s *Server) githubRoutes(rt *router) {
	const v3 = "/api/v3"
	// GitHub App (JWT) routes.
	rt.handle(http.MethodGet, v3+"/app", authJWT, s.ghGetApp)
	rt.handle(http.MethodGet, v3+"/app/installations", authJWT, s.ghListInstallations)
	rt.handle(http.MethodPost, v3+"/app/installations/{id}/access_tokens", authJWT, s.ghCreateAccessToken)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/installation", authJWT, s.ghFindInstallation("owner"))
	rt.handle(http.MethodGet, v3+"/orgs/{account}/installation", authJWT, s.ghFindInstallation("account"))
	rt.handle(http.MethodGet, v3+"/users/{account}/installation", authJWT, s.ghFindInstallation("account"))

	// Token routes.
	rt.handle(http.MethodGet, v3+"/user", authToken, s.ghGetUser)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}", authToken, s.ghGetRepo)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/pulls", authToken, s.ghListPulls)
	rt.handle(http.MethodPost, v3+"/repos/{owner}/{repo}/pulls", authToken, s.ghCreatePull)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/pulls/{number}", authToken, s.ghGetPull)
	rt.handle(http.MethodPatch, v3+"/repos/{owner}/{repo}/pulls/{number}", authToken, s.ghUpdatePull)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/pulls/{number}/merge", authToken, s.ghIsMerged)
	rt.handle(http.MethodPut, v3+"/repos/{owner}/{repo}/pulls/{number}/merge", authToken, s.ghMergePull)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/labels", authToken, s.ghListLabels)
	rt.handle(http.MethodPost, v3+"/repos/{owner}/{repo}/labels", authToken, s.ghCreateLabel)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/issues/{number}/labels", authToken, s.ghListIssueLabels)
	rt.handle(http.MethodPost, v3+"/repos/{owner}/{repo}/issues/{number}/labels", authToken, s.ghAddIssueLabels)
	rt.handle(http.MethodDelete, v3+"/repos/{owner}/{repo}/issues/{number}/labels/{name}", authToken, s.ghRemoveIssueLabel)
	rt.handle(http.MethodPost, v3+"/repos/{owner}/{repo}/check-runs", authToken, s.ghCreateCheckRun)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/check-runs/{id}", authToken, s.ghGetCheckRun)
	rt.handle(http.MethodPatch, v3+"/repos/{owner}/{repo}/check-runs/{id}", authToken, s.ghUpdateCheckRun)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/commits/{ref}/check-runs", authToken, s.ghListCheckRuns)
	rt.handle(http.MethodPost, v3+"/repos/{owner}/{repo}/statuses/{sha}", authToken, s.ghCreateStatus)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/commits/{ref}/status", authToken, s.ghCombinedStatus)
	rt.handle(http.MethodGet, v3+"/repos/{owner}/{repo}/commits/{ref}/statuses", authToken, s.ghListStatuses)
}

func ghBase(r *http.Request) string { return baseURLFromRequest(r) }

func ghNotFound(w http.ResponseWriter) {
	writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
}

func ghValidation(w http.ResponseWriter, msg string, errs ...map[string]any) {
	extra := map[string]any{}
	if len(errs) > 0 {
		list := make([]any, 0, len(errs))
		for _, e := range errs {
			list = append(list, e)
		}
		extra["errors"] = list
	}
	writeProviderErrorExtra(w, GitHub, http.StatusUnprocessableEntity, msg, extra)
}

// ---- GitHub App routes ----

func (s *Server) ghGetApp(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	app := rc.app
	now := s.now()
	writeJSON(w, http.StatusOK, map[string]any{
		"id":          app.id,
		"slug":        githubAppSlug,
		"node_id":     "A_" + strconv.FormatInt(app.id, 10),
		"name":        "Promoter App",
		"client_id":   app.clientID,
		"owner":       map[string]any{"login": "promoter", "type": "Organization", "id": 1},
		"description": "GitOps Promoter test app",
		"html_url":    ghBase(r) + "/apps/" + githubAppSlug,
		"created_at":  ts(GitHub, now),
		"updated_at":  ts(GitHub, now),
		"permissions": ghAppPermissions(),
		"events":      []string{"push", "pull_request"},
	})
}

func ghAppPermissions() map[string]string {
	return map[string]string{"checks": "write", "contents": "write", "pull_requests": "write", "statuses": "write", "metadata": "read"}
}

func (s *Server) ghInstallationJSON(r *http.Request, app *githubApp, inst GitHubInstallation) map[string]any {
	base := ghBase(r)
	return map[string]any{
		"id":                   inst.ID,
		"app_id":               app.id,
		"app_slug":             githubAppSlug,
		"target_type":          "Organization",
		"account":              map[string]any{"login": inst.Account, "id": stableUserID("user:" + inst.Account), "type": "Organization"},
		"repository_selection": "all",
		"access_tokens_url":    base + "/api/v3/app/installations/" + strconv.FormatInt(inst.ID, 10) + "/access_tokens",
		"html_url":             base + "/settings/installations/" + strconv.FormatInt(inst.ID, 10),
		"permissions":          ghAppPermissions(),
		"events":               []string{"push", "pull_request"},
	}
}

func (s *Server) ghListInstallations(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	s.mu.Lock()
	app := s.githubApps[rc.app.id]
	var insts []GitHubInstallation
	if app != nil {
		insts = append(insts, app.installations...)
	}
	s.mu.Unlock()
	pw := paginate(w, r, len(insts), pageParams{sizeParam: "per_page", defaultSize: 30, maxSize: 100, linkHeader: true})
	out := []any{}
	for _, inst := range pageSlice(insts, pw) {
		out = append(out, s.ghInstallationJSON(r, rc.app, inst))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreateAccessToken(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	id, err := strconv.ParseInt(rc.param("id"), 10, 64)
	if err != nil {
		ghNotFound(w)
		return
	}
	s.mu.Lock()
	app := s.githubApps[rc.app.id]
	var inst *GitHubInstallation
	if app != nil {
		for i := range app.installations {
			if app.installations[i].ID == id {
				inst = &app.installations[i]
				break
			}
		}
	}
	if inst == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	token := newInstallationToken()
	expires := s.now().Add(s.behavior[GitHub].TokenTTL.Duration)
	s.installTokens[token] = &installationToken{expiresAt: expires, account: inst.Account, installationID: id, appID: app.id}
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":                token,
		"expires_at":           expires.UTC().Format(time.RFC3339),
		"permissions":          ghAppPermissions(),
		"repository_selection": "all",
	})
}

func (s *Server) ghFindInstallation(param string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
		account := rc.param(param)
		s.mu.Lock()
		app := s.githubApps[rc.app.id]
		var found *GitHubInstallation
		if app != nil {
			for i := range app.installations {
				if strings.EqualFold(app.installations[i].Account, account) {
					inst := app.installations[i]
					found = &inst
					break
				}
			}
		}
		s.mu.Unlock()
		if found == nil {
			ghNotFound(w)
			return
		}
		writeJSON(w, http.StatusOK, s.ghInstallationJSON(r, rc.app, *found))
	}
}

// ---- token routes ----

func (s *Server) ghGetUser(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	writeJSON(w, http.StatusOK, map[string]any{
		"login": rc.pr.name,
		"id":    stableUserID(rc.pr.key),
		"type":  "User",
		"name":  rc.pr.name,
	})
}

// ghRepo resolves {owner}/{repo} for the principal (B-GH3) and refuses writes to archived repos (B-ARCH2).
func (s *Server) ghRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) (*repo, bool) {
	s.mu.Lock()
	rp := s.findRepoLocked(GitHub, rc.param("owner"), "", rc.param("repo"))
	if rp != nil && rc.pr != nil && rc.pr.installationID != 0 {
		account := ""
		if app := s.githubApps[rc.pr.appID]; app != nil {
			for _, inst := range app.installations {
				if inst.ID == rc.pr.installationID {
					account = inst.Account
				}
			}
		}
		if !strings.EqualFold(account, rp.owner) {
			rp = nil
		}
	}
	archived := rp != nil && rp.archived
	s.mu.Unlock()
	if rp == nil {
		ghNotFound(w)
		return nil, false
	}
	if archived && r.Method != http.MethodGet {
		writeProviderError(w, GitHub, http.StatusForbidden, "Repository was archived so is read-only.")
		return nil, false
	}
	return rp, true
}

// ghPR resolves {number} of a repository.
func (s *Server) ghPR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("number"))
	if err != nil {
		ghNotFound(w)
		return 0, false
	}
	s.mu.Lock()
	pr := s.prByNumberLocked(rp.id, n)
	s.mu.Unlock()
	if pr == nil {
		ghNotFound(w)
		return 0, false
	}
	return pr.id, true
}

// ghRepoJSONLocked renders a GitHub repository. Caller holds s.mu.
func (s *Server) ghRepoJSONLocked(r *repo, base string) map[string]any {
	out := map[string]any{
		"id":             r.id,
		"node_id":        "R_" + strconv.FormatInt(r.id, 10),
		"name":           r.name,
		"full_name":      r.fullName(),
		"owner":          map[string]any{"login": r.owner, "id": stableUserID("user:" + r.owner), "type": "Organization"},
		"private":        false,
		"visibility":     "public",
		"html_url":       base + "/" + r.fullName(),
		"url":            base + "/api/v3/repos/" + r.fullName(),
		"clone_url":      base + "/" + r.fullName() + ".git",
		"git_url":        base + "/" + r.fullName() + ".git",
		"default_branch": r.defaultBranch,
		"fork":           r.parent != nil,
		"archived":       r.archived,
		"disabled":       false,
		"created_at":     ts(GitHub, r.createdAt),
		"permissions":    map[string]any{"admin": true, "push": true, "pull": true},
	}
	if r.parent != nil {
		out["parent"] = map[string]any{"id": r.parent.id, "full_name": r.parent.fullName(), "name": r.parent.name}
	}
	return out
}

func (s *Server) ghGetRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := s.ghRepoJSONLocked(rp, ghBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// ghLabelJSON renders a label.
func ghLabelJSON(l *repoLabel, base string, r *repo) map[string]any {
	return map[string]any{
		"id":          l.id,
		"node_id":     "LA_" + strconv.FormatInt(l.id, 10),
		"url":         base + "/api/v3/repos/" + r.fullName() + "/labels/" + url.PathEscape(l.name),
		"name":        l.name,
		"color":       l.color,
		"description": l.description,
		"default":     false,
	}
}

// findLabelLocked finds a repository label by name (case-insensitive). Caller holds s.mu.
func findLabelLocked(r *repo, name string) *repoLabel {
	for _, l := range r.labels {
		if strings.EqualFold(l.name, name) {
			return l
		}
	}
	return nil
}

// ghPRLabelsLocked renders a PR's labels. Caller holds s.mu.
func (s *Server) ghPRLabelsLocked(r *repo, pr *pullRequest, base string) []any {
	out := make([]any, 0, len(pr.labels))
	for _, name := range pr.labels {
		l := findLabelLocked(r, name)
		if l == nil {
			l = &repoLabel{name: name, color: "ededed"}
		}
		out = append(out, ghLabelJSON(l, base, r))
	}
	return out
}

// ghPullJSONLocked renders a GitHub pull request (B-GH7). Caller holds s.mu.
func (s *Server) ghPullJSONLocked(r *repo, pr *pullRequest, base string) map[string]any {
	repoJSON := s.ghRepoJSONLocked(r, base)
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeable any
	mergeableState := "unknown"
	if pr.state == stateOpen && s.mergeabilityKnownLocked(pr) {
		mergeable = !pr.conflicts
		switch {
		case pr.conflicts:
			mergeableState = "dirty"
		case len(s.missingRequiredLocked(r, pr)) > 0:
			mergeableState = "blocked"
		default:
			mergeableState = "clean"
		}
	}
	var mergeSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
	} else if pr.previewMergeSHA != "" {
		mergeSHA = pr.previewMergeSHA
	}
	user := map[string]any{"login": pr.author, "id": stableUserID("user:" + pr.author), "type": "User"}
	ref := func(branch, sha string) map[string]any {
		return map[string]any{
			"label": r.owner + ":" + branch,
			"ref":   branch,
			"sha":   sha,
			"repo":  repoJSON,
			"user":  repoJSON["owner"],
		}
	}
	return map[string]any{
		"id":               pr.id,
		"node_id":          "PR_" + strconv.FormatInt(pr.id, 10),
		"number":           pr.number,
		"state":            state,
		"locked":           false,
		"draft":            false,
		"title":            pr.title,
		"body":             pr.body,
		"user":             user,
		"labels":           s.ghPRLabelsLocked(r, pr, base),
		"created_at":       ts(GitHub, pr.createdAt),
		"updated_at":       ts(GitHub, pr.updatedAt),
		"closed_at":        tsPtr(GitHub, pr.closedAt),
		"merged_at":        tsPtr(GitHub, pr.mergedAt),
		"merged":           pr.state == stateMerged,
		"mergeable":        mergeable,
		"mergeable_state":  mergeableState,
		"merge_commit_sha": mergeSHA,
		"head":             ref(pr.source, pr.headSHA),
		"base":             ref(pr.target, pr.baseSHA),
		"html_url":         base + "/" + r.fullName() + "/pull/" + strconv.Itoa(pr.number),
		"url":              base + "/api/v3/repos/" + r.fullName() + "/pulls/" + strconv.Itoa(pr.number),
		"issue_url":        base + "/api/v3/repos/" + r.fullName() + "/issues/" + strconv.Itoa(pr.number),
	}
}

func (s *Server) ghWritePull(w http.ResponseWriter, r *http.Request, rp *repo, prID int64, status int) {
	s.mu.Lock()
	pr := s.prs[prID]
	if pr == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	out := s.ghPullJSONLocked(rp, pr, ghBase(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// ghResolveHeadOwnerLocked implements B-GH8's owner resolution within rp's fork network. Caller holds s.mu.
func (s *Server) ghResolveHeadOwnerLocked(rp *repo, owner string) *repo {
	root := rp.root()
	var best *repo
	for _, cand := range s.sortedReposLocked() {
		if cand.provider != GitHub || cand.root() != root || !strings.EqualFold(cand.owner, owner) {
			continue
		}
		if best == nil || cand.depth() < best.depth() {
			best = cand
		}
	}
	return best
}

func (s *Server) ghListPulls(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	baseFilter := q.Get("base")
	head := q.Get("head")
	s.mu.Lock()
	headOwnerOK := true
	headBranch := ""
	if owner, branch, found := strings.Cut(head, ":"); found {
		headBranch = branch
		resolved := s.ghResolveHeadOwnerLocked(rp, owner)
		headOwnerOK = resolved == rp
	}
	var list []*pullRequest
	for _, pr := range s.prsOfRepoLocked(rp.id) {
		if s.hiddenLocked(pr) {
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
		if baseFilter != "" && pr.target != baseFilter {
			continue
		}
		if strings.Contains(head, ":") && (!headOwnerOK || pr.source != headBranch) {
			continue
		}
		list = append(list, pr)
	}
	slices.Reverse(list)
	pw := paginate(w, r, len(list), pageParams{sizeParam: "per_page", defaultSize: 30, maxSize: 100, linkHeader: true})
	out := []any{}
	base := ghBase(r)
	for _, pr := range pageSlice(list, pw) {
		out = append(out, s.ghPullJSONLocked(rp, pr, base))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreatePull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
	}
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	if body.Title == "" || body.Head == "" || body.Base == "" {
		var errs []map[string]any
		for field, v := range map[string]string{"title": body.Title, "head": body.Head, "base": body.Base} {
			if v == "" {
				errs = append(errs, map[string]any{"resource": "PullRequest", "field": field, "code": "missing_field"})
			}
		}
		ghValidation(w, "Validation Failed", errs...)
		return
	}
	headBranch := body.Head
	if owner, branch, found := strings.Cut(body.Head, ":"); found {
		if !strings.EqualFold(owner, rp.owner) {
			ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "head", "code": "invalid"})
			return
		}
		headBranch = branch
	}
	headSHA, okHead := s.branchSHA(rp.dir, headBranch)
	baseSHA, okBase := s.branchSHA(rp.dir, body.Base)
	if !okHead || !okBase {
		field := "head"
		if okHead {
			field = "base"
		}
		ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "field": field, "code": "invalid"})
		return
	}
	if headBranch == body.Base || s.isAncestor(rp.dir, headSHA, baseSHA) {
		ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "code": "custom",
			"message": "No commits between " + body.Base + " and " + body.Head})
		return
	}
	created, existing, _ := s.createPR(rp, body.Title, body.Body, headBranch, body.Base, rc.pr.name, nil, nil)
	if existing != nil {
		ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "code": "custom",
			"message": "A pull request already exists for " + rp.owner + ":" + headBranch + "."})
		return
	}
	s.mu.Lock()
	number := created.number
	s.mu.Unlock()
	w.Header().Set("Location", ghBase(r)+"/api/v3/repos/"+rp.fullName()+"/pulls/"+strconv.Itoa(number))
	s.ghWritePull(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) ghGetPull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	s.ghWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghUpdatePull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	if body.Base != nil && *body.Base != "" {
		if _, ok := s.branchSHA(rp.dir, *body.Base); !ok {
			ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "base", "code": "invalid"})
			return
		}
	}
	if body.State != nil && *body.State != "open" && *body.State != "closed" {
		ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "state", "code": "invalid"})
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	if body.State != nil && *body.State == "open" && pr.state == stateMerged {
		s.mu.Unlock()
		ghValidation(w, "state cannot be changed. The pull request has been merged.")
		return
	}
	retarget := false
	now := s.now()
	if body.Title != nil {
		pr.title = *body.Title
		pr.updatedAt = now
	}
	if body.Body != nil {
		pr.body = *body.Body
		pr.updatedAt = now
	}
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
			_ = s.closePR(rp, id, rc.pr.name)
		case *body.State == "open" && state == stateClosed:
			_ = s.reopenPR(rp, id, rc.pr.name)
		default:
		}
	}
	if retarget {
		s.refreshPR(rp, id)
	}
	s.ghWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghIsMerged(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	merged := s.prs[id] != nil && s.prs[id].state == stateMerged
	s.mu.Unlock()
	if merged {
		writeEmpty(w, http.StatusNoContent)
		return
	}
	ghNotFound(w)
}

func (s *Server) ghMergePull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
	}
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	switch body.MergeMethod {
	case "", "merge", "squash":
	case "rebase":
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Rebase merges are not allowed on this repository.")
		return
	default:
		ghValidation(w, "Validation Failed", map[string]any{"resource": "PullRequest", "field": "merge_method", "code": "invalid"})
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil || pr.state != stateOpen {
		s.mu.Unlock()
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	required := len(rp.protection[pr.target])
	missing := s.missingRequiredLocked(rp, pr)
	title := pr.title
	s.mu.Unlock()
	if len(missing) == 1 {
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, fmt.Sprintf("Required status check %q is expected.", missing[0]))
		return
	}
	if len(missing) > 1 {
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, fmt.Sprintf("%d of %d required status checks are expected.", len(missing), required))
		return
	}
	o := mergeOpts{author: rc.pr.name, squash: body.MergeMethod == "squash", expectedHead: body.SHA, req: body.CommitMessage}
	if body.CommitTitle != "" {
		msg := body.CommitMessage
		if msg == "" {
			msg = title
		}
		o.override = body.CommitTitle + "\n\n" + msg
	}
	out, err := s.landMerge(rp, id, o)
	if err != nil {
		var hm *headMismatchError
		if errors.As(err, &hm) {
			writeProviderError(w, GitHub, http.StatusConflict, "Head branch was modified. Review and try the merge again.")
			return
		}
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sha": out.mergeSHA, "merged": true, "message": "Pull Request successfully merged"})
}

// ---- labels ----

var ghColorRe = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

func (s *Server) ghListLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	labels := append([]*repoLabel(nil), rp.labels...)
	pw := paginate(w, r, len(labels), pageParams{sizeParam: "per_page", defaultSize: 30, maxSize: 100, linkHeader: true})
	out := []any{}
	for _, l := range pageSlice(labels, pw) {
		out = append(out, ghLabelJSON(l, ghBase(r), rp))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreateLabel(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	body.Color = strings.TrimPrefix(body.Color, "#")
	if body.Name == "" {
		ghValidation(w, "Validation Failed", map[string]any{"resource": "Label", "field": "name", "code": "missing_field"})
		return
	}
	if body.Color == "" {
		body.Color = "ededed"
	}
	if !ghColorRe.MatchString(body.Color) {
		ghValidation(w, "Validation Failed", map[string]any{"resource": "Label", "field": "color", "code": "invalid"})
		return
	}
	s.mu.Lock()
	if findLabelLocked(rp, body.Name) != nil {
		s.mu.Unlock()
		ghValidation(w, "Validation Failed", map[string]any{"resource": "Label", "field": "name", "code": "already_exists"})
		return
	}
	l := &repoLabel{id: s.nextIDLocked(), name: body.Name, color: body.Color, description: body.Description}
	rp.labels = append(rp.labels, l)
	out := ghLabelJSON(l, ghBase(r), rp)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) ghWriteIssueLabels(w http.ResponseWriter, r *http.Request, rp *repo, id int64) {
	s.mu.Lock()
	pr := s.prs[id]
	out := []any{}
	if pr != nil {
		out = s.ghPRLabelsLocked(rp, pr, ghBase(r))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghListIssueLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	s.ghWriteIssueLabels(w, r, rp, id)
}

func (s *Server) ghAddIssueLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	raw, err := readBody(r)
	if err != nil {
		writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		var obj struct {
			Labels []string `json:"labels"`
		}
		if err2 := json.Unmarshal(raw, &obj); err2 != nil {
			writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
			return
		}
		names = obj.Labels
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr != nil {
		for _, name := range names {
			l := findLabelLocked(rp, name)
			if l == nil {
				l = &repoLabel{id: s.nextIDLocked(), name: name, color: "ededed"}
				rp.labels = append(rp.labels, l)
			}
			if !slices.ContainsFunc(pr.labels, func(x string) bool { return strings.EqualFold(x, l.name) }) {
				pr.labels = append(pr.labels, l.name)
				pr.updatedAt = s.now()
			}
		}
	}
	s.mu.Unlock()
	s.ghWriteIssueLabels(w, r, rp, id)
}

func (s *Server) ghRemoveIssueLabel(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.ghPR(w, rp, rc)
	if !ok {
		return
	}
	name := rc.param("name")
	s.mu.Lock()
	pr := s.prs[id]
	idx := -1
	if pr != nil {
		idx = slices.IndexFunc(pr.labels, func(x string) bool { return strings.EqualFold(x, name) })
	}
	if idx < 0 {
		s.mu.Unlock()
		writeProviderError(w, GitHub, http.StatusNotFound, "Label does not exist")
		return
	}
	pr.labels = slices.Delete(pr.labels, idx, idx+1)
	pr.updatedAt = s.now()
	s.mu.Unlock()
	s.ghWriteIssueLabels(w, r, rp, id)
}

// ---- check runs (B-GH6) ----

var (
	ghCheckStatuses    = []string{"queued", "in_progress", "completed", "waiting", "requested", "pending"}
	ghCheckConclusions = []string{"action_required", "cancelled", "failure", "neutral", "success", "skipped", "stale", "timed_out"}
)

type ghCheckRunBody struct {
	Output *struct {
		Title   *string `json:"title"`
		Summary *string `json:"summary"`
		Text    string  `json:"text"`
	} `json:"output"`
	Name        *string `json:"name"`
	HeadSHA     *string `json:"head_sha"`
	DetailsURL  *string `json:"details_url"`
	ExternalID  *string `json:"external_id"`
	Status      *string `json:"status"`
	Conclusion  *string `json:"conclusion"`
	StartedAt   *string `json:"started_at"`
	CompletedAt *string `json:"completed_at"`
}

// validate checks a check-run body; create requires name and head_sha.
func (b *ghCheckRunBody) validate(create bool) string {
	if create {
		if b.Name == nil || *b.Name == "" {
			return "name"
		}
		if b.HeadSHA == nil || *b.HeadSHA == "" {
			return "head_sha"
		}
	}
	if b.DetailsURL != nil && *b.DetailsURL != "" {
		u, err := url.Parse(*b.DetailsURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "details_url"
		}
	}
	if b.Output != nil && (b.Output.Title == nil || b.Output.Summary == nil || *b.Output.Title == "" || *b.Output.Summary == "") {
		return "output"
	}
	if b.Status != nil && !slices.Contains(ghCheckStatuses, *b.Status) {
		return "status"
	}
	if b.Conclusion != nil && *b.Conclusion != "" && !slices.Contains(ghCheckConclusions, *b.Conclusion) {
		return "conclusion"
	}
	if b.Status != nil && *b.Status == "completed" && (b.Conclusion == nil || *b.Conclusion == "") {
		return "conclusion"
	}
	return ""
}

func parseGHTime(v *string) (*time.Time, bool) {
	if v == nil || *v == "" {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, *v)
	if err != nil {
		return nil, false
	}
	return &t, true
}

// applyCheckRun applies body to cs. Caller holds s.mu.
func (s *Server) applyCheckRunLocked(cs *commitStatus, b *ghCheckRunBody) {
	now := s.now()
	if b.Name != nil {
		cs.context = *b.Name
		cs.name = *b.Name
	}
	if b.DetailsURL != nil {
		cs.targetURL = *b.DetailsURL
	}
	if b.ExternalID != nil {
		cs.externalID = *b.ExternalID
	}
	if b.Status != nil {
		cs.status = *b.Status
	}
	if b.Conclusion != nil && *b.Conclusion != "" {
		cs.conclusion = *b.Conclusion
		cs.status = "completed"
	}
	if cs.status == "" {
		cs.status = "queued"
	}
	if t, ok := parseGHTime(b.StartedAt); ok && t != nil {
		cs.startedAt = t
	}
	if t, ok := parseGHTime(b.CompletedAt); ok && t != nil {
		cs.completedAt = t
	}
	if cs.startedAt == nil {
		t := now
		cs.startedAt = &t
	}
	if cs.status == "completed" && cs.completedAt == nil {
		t := now
		cs.completedAt = &t
	}
	if b.Output != nil {
		cs.output = map[string]any{"title": *b.Output.Title, "summary": *b.Output.Summary, "text": b.Output.Text}
		if b.Output.Title != nil {
			cs.description = *b.Output.Title
		}
	}
	cs.state = cs.status
	cs.updatedAt = now
}

func (s *Server) ghCheckRunJSON(r *http.Request, rp *repo, cs *commitStatus) map[string]any {
	base := ghBase(r)
	var output map[string]any
	if cs.output != nil {
		output = map[string]any{
			"title":             cs.output["title"],
			"summary":           cs.output["summary"],
			"text":              cs.output["text"],
			"annotations_count": 0,
			"annotations_url":   base + "/api/v3/repos/" + rp.fullName() + "/check-runs/" + strconv.FormatInt(cs.id, 10) + "/annotations",
		}
	} else {
		output = map[string]any{"title": nil, "summary": nil, "text": nil, "annotations_count": 0}
	}
	var conclusion any
	if cs.conclusion != "" {
		conclusion = cs.conclusion
	}
	return map[string]any{
		"id":            cs.id,
		"node_id":       "CR_" + strconv.FormatInt(cs.id, 10),
		"head_sha":      cs.sha,
		"external_id":   cs.externalID,
		"name":          cs.name,
		"status":        cs.status,
		"conclusion":    conclusion,
		"details_url":   cs.targetURL,
		"started_at":    tsPtr(GitHub, cs.startedAt),
		"completed_at":  tsPtr(GitHub, cs.completedAt),
		"output":        output,
		"url":           base + "/api/v3/repos/" + rp.fullName() + "/check-runs/" + strconv.FormatInt(cs.id, 10),
		"html_url":      base + "/" + rp.fullName() + "/runs/" + strconv.FormatInt(cs.id, 10),
		"check_suite":   map[string]any{"id": cs.id},
		"app":           map[string]any{"id": cs.repoID, "slug": githubAppSlug},
		"pull_requests": []any{},
	}
}

func (s *Server) ghRequireApp(w http.ResponseWriter, rc *routeCtx) bool {
	if rc.pr == nil || rc.pr.installationID == 0 {
		writeProviderError(w, GitHub, http.StatusForbidden, "You must authenticate via a GitHub App.")
		return false
	}
	return true
}

func (s *Server) ghCreateCheckRun(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok || !s.ghRequireApp(w, rc) {
		return
	}
	var body ghCheckRunBody
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	if field := body.validate(true); field != "" {
		ghValidation(w, "Invalid request.\n\nInvalid "+field+".", map[string]any{"resource": "CheckRun", "field": field, "code": "invalid"})
		return
	}
	if _, ok := parseGHTime(body.StartedAt); !ok {
		ghValidation(w, "Invalid request.\n\nInvalid started_at.")
		return
	}
	if _, ok := parseGHTime(body.CompletedAt); !ok {
		ghValidation(w, "Invalid request.\n\nInvalid completed_at.")
		return
	}
	sha, ok := s.resolveCommit(rp.dir, *body.HeadSHA)
	if !ok || !strings.EqualFold(sha, *body.HeadSHA) {
		ghValidation(w, "No commit found for SHA: "+*body.HeadSHA)
		return
	}
	s.mu.Lock()
	now := s.now()
	cs := &commitStatus{id: s.nextIDLocked(), repoID: rp.id, kind: statusKindCheck, sha: sha, createdAt: now}
	s.applyCheckRunLocked(cs, &body)
	s.statuses = append(s.statuses, cs)
	out := s.ghCheckRunJSON(r, rp, cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// ghCheckRun finds a check run of rp by {id}. Caller holds s.mu.
func (s *Server) ghCheckRunLocked(rp *repo, rc *routeCtx) *commitStatus {
	id, err := strconv.ParseInt(rc.param("id"), 10, 64)
	if err != nil {
		return nil
	}
	for _, cs := range s.statuses {
		if cs.id == id && cs.repoID == rp.id && cs.kind == statusKindCheck {
			return cs
		}
	}
	return nil
}

func (s *Server) ghGetCheckRun(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	cs := s.ghCheckRunLocked(rp, rc)
	if cs == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	out := s.ghCheckRunJSON(r, rp, cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghUpdateCheckRun(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok || !s.ghRequireApp(w, rc) {
		return
	}
	var body ghCheckRunBody
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	body.HeadSHA = nil
	if field := body.validate(false); field != "" {
		ghValidation(w, "Invalid request.\n\nInvalid "+field+".", map[string]any{"resource": "CheckRun", "field": field, "code": "invalid"})
		return
	}
	if _, ok := parseGHTime(body.StartedAt); !ok {
		ghValidation(w, "Invalid request.\n\nInvalid started_at.")
		return
	}
	if _, ok := parseGHTime(body.CompletedAt); !ok {
		ghValidation(w, "Invalid request.\n\nInvalid completed_at.")
		return
	}
	s.mu.Lock()
	cs := s.ghCheckRunLocked(rp, rc)
	if cs == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	if body.Conclusion == nil && body.Status != nil && *body.Status != "completed" {
		cs.conclusion = ""
		cs.completedAt = nil
	}
	s.applyCheckRunLocked(cs, &body)
	out := s.ghCheckRunJSON(r, rp, cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghListCheckRuns(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("ref"))
	if !ok {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+rc.param("ref"))
		return
	}
	q := r.URL.Query()
	s.mu.Lock()
	var list []*commitStatus
	for _, cs := range s.statuses {
		if cs.repoID != rp.id || cs.kind != statusKindCheck || cs.sha != sha {
			continue
		}
		if n := q.Get("check_name"); n != "" && cs.name != n {
			continue
		}
		if st := q.Get("status"); st != "" && cs.status != st {
			continue
		}
		list = append(list, cs)
	}
	slices.Reverse(list)
	pw := paginate(w, r, len(list), pageParams{sizeParam: "per_page", defaultSize: 30, maxSize: 100, linkHeader: true})
	runs := []any{}
	for _, cs := range pageSlice(list, pw) {
		runs = append(runs, s.ghCheckRunJSON(r, rp, cs))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(list), "check_runs": runs})
}

// ---- commit statuses ----

func (s *Server) ghStatusJSON(r *http.Request, rp *repo, cs *commitStatus) map[string]any {
	return map[string]any{
		"id":          cs.id,
		"node_id":     "SC_" + strconv.FormatInt(cs.id, 10),
		"url":         ghBase(r) + "/api/v3/repos/" + rp.fullName() + "/statuses/" + cs.sha,
		"state":       cs.state,
		"description": cs.description,
		"target_url":  cs.targetURL,
		"context":     cs.context,
		"created_at":  ts(GitHub, cs.createdAt),
		"updated_at":  ts(GitHub, cs.updatedAt),
		"creator":     map[string]any{"login": cs.name, "type": "User"},
	}
}

func (s *Server) ghCreateStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeJSONBody(w, r, GitHub, &body) {
		return
	}
	switch body.State {
	case "error", "failure", "pending", "success":
	default:
		ghValidation(w, "Validation Failed", map[string]any{"resource": "Status", "field": "state", "code": "custom",
			"message": "state is not included in the list"})
		return
	}
	if body.Context == "" {
		body.Context = "default"
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("sha"))
	if !ok {
		ghValidation(w, "No commit found for SHA: "+rc.param("sha"))
		return
	}
	s.mu.Lock()
	now := s.now()
	cs := &commitStatus{
		id: s.nextIDLocked(), repoID: rp.id, kind: statusKindStatus, sha: sha, context: body.Context,
		state: body.State, description: body.Description, targetURL: body.TargetURL, name: rc.pr.name,
		createdAt: now, updatedAt: now,
	}
	s.statuses = append(s.statuses, cs)
	out := s.ghStatusJSON(r, rp, cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// ghStatusesOf returns the commit statuses (not check runs) of sha, newest first. Caller holds s.mu.
func (s *Server) ghStatusesOfLocked(rp *repo, sha string) []*commitStatus {
	var list []*commitStatus
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && cs.kind == statusKindStatus && cs.sha == sha {
			list = append(list, cs)
		}
	}
	slices.Reverse(list)
	return list
}

func (s *Server) ghCombinedStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("ref"))
	if !ok {
		ghNotFound(w)
		return
	}
	s.mu.Lock()
	seen := map[string]bool{}
	statuses := []any{}
	overall := "success"
	anyPending := false
	anyFail := false
	for _, cs := range s.ghStatusesOfLocked(rp, sha) {
		if seen[cs.context] {
			continue
		}
		seen[cs.context] = true
		statuses = append(statuses, s.ghStatusJSON(r, rp, cs))
		switch cs.state {
		case "error", "failure":
			anyFail = true
		case "pending":
			anyPending = true
		default:
		}
	}
	switch {
	case anyFail:
		overall = "failure"
	case anyPending || len(statuses) == 0:
		overall = "pending"
	default:
	}
	repoJSON := s.ghRepoJSONLocked(rp, ghBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"state":       overall,
		"sha":         sha,
		"total_count": len(statuses),
		"statuses":    statuses,
		"repository":  repoJSON,
	})
}

func (s *Server) ghListStatuses(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.ghRepo(w, r, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("ref"))
	if !ok {
		ghNotFound(w)
		return
	}
	s.mu.Lock()
	list := s.ghStatusesOfLocked(rp, sha)
	pw := paginate(w, r, len(list), pageParams{sizeParam: "per_page", defaultSize: 30, maxSize: 100, linkHeader: true})
	out := []any{}
	for _, cs := range pageSlice(list, pw) {
		out = append(out, s.ghStatusJSON(r, rp, cs))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}
