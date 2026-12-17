package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// giteaRoutes registers the Gitea/Forgejo REST API (B-GT) for provider p.
func (s *Server) giteaRoutes(rt *router, p Provider) {
	const repoP = "/api/v1/repos/{owner}/{repo}"
	rt.handle(http.MethodGet, "/api/v1/version", authNone, func(w http.ResponseWriter, _ *http.Request, _ *routeCtx) {
		version := "1.22.0"
		if p == Forgejo {
			version = "9.0.0+gitea-1.22.0"
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": version})
	})
	rt.handle(http.MethodGet, "/api/v1/user", authToken, s.gtGetUser)
	rt.handle(http.MethodGet, repoP, authToken, s.gtGetRepo)
	rt.handle(http.MethodGet, repoP+"/pulls", authToken, s.gtListPulls)
	rt.handle(http.MethodPost, repoP+"/pulls", authToken, s.gtCreatePull)
	rt.handle(http.MethodGet, repoP+"/pulls/{index}", authToken, s.gtGetPull)
	rt.handle(http.MethodPatch, repoP+"/pulls/{index}", authToken, s.gtEditPull)
	rt.handle(http.MethodGet, repoP+"/pulls/{index}/merge", authToken, s.gtIsMerged)
	rt.handle(http.MethodPost, repoP+"/pulls/{index}/merge", authToken, s.gtMergePull)
	rt.handle(http.MethodGet, repoP+"/labels", authToken, s.gtListLabels)
	rt.handle(http.MethodPost, repoP+"/labels", authToken, s.gtCreateLabel)
	rt.handle(http.MethodGet, repoP+"/issues/{index}/labels", authToken, s.gtListIssueLabels)
	rt.handle(http.MethodPost, repoP+"/issues/{index}/labels", authToken, s.gtAddIssueLabels)
	rt.handle(http.MethodDelete, repoP+"/issues/{index}/labels/{id}", authToken, s.gtRemoveIssueLabel)
	rt.handle(http.MethodPost, repoP+"/statuses/{sha}", authToken, s.gtCreateStatus)
	rt.handle(http.MethodGet, repoP+"/statuses/{sha}", authToken, s.gtListStatuses("sha"))
	rt.handle(http.MethodGet, repoP+"/commits/{ref}/statuses", authToken, s.gtListStatuses("ref"))
	rt.handle(http.MethodGet, repoP+"/commits/{ref}/status", authToken, s.gtCombinedStatus)
}

const gtNotFound = "The target couldn't be found."

func gtError(w http.ResponseWriter, p Provider, status int, msg string) {
	writeProviderError(w, p, status, msg)
}

func (s *Server) gtGetUser(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":        stableUserID(rc.pr.key),
		"login":     rc.pr.name,
		"username":  rc.pr.name,
		"full_name": rc.pr.name,
		"email":     rc.pr.name + "@users.noreply." + string(rc.p) + ".test",
	})
}

func gtRepoJSON(r *repo, base string) map[string]any {
	return map[string]any{
		"id":             r.id,
		"name":           r.name,
		"full_name":      r.fullName(),
		"owner":          map[string]any{"id": stableUserID("user:" + r.owner), "login": r.owner, "username": r.owner},
		"private":        false,
		"fork":           false,
		"empty":          false,
		"archived":       r.archived,
		"html_url":       base + "/" + r.fullName(),
		"clone_url":      cloneURL(r, base),
		"default_branch": r.defaultBranch,
		"created_at":     ts(r.provider, r.createdAt),
		"permissions":    map[string]any{"admin": true, "push": true, "pull": true},
	}
}

func (s *Server) gtRepo(w http.ResponseWriter, rc *routeCtx) (*repo, bool) {
	s.mu.Lock()
	rp := s.findRepoLocked(rc.p, rc.param("owner"), "", rc.param("repo"))
	s.mu.Unlock()
	if rp == nil {
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return nil, false
	}
	return rp, true
}

func (s *Server) gtPR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("index"))
	if err == nil {
		s.mu.Lock()
		pr := s.prByNumberLocked(rp.id, n)
		s.mu.Unlock()
		if pr != nil {
			return pr.id, true
		}
	}
	gtError(w, rc.p, http.StatusNotFound, gtNotFound)
	return 0, false
}

func (s *Server) gtArchivedError(w http.ResponseWriter, rp *repo) bool {
	s.mu.Lock()
	archived := rp.archived
	id, full := rp.id, rp.fullName()
	s.mu.Unlock()
	if archived {
		gtError(w, rp.provider, http.StatusLocked, fmt.Sprintf("<Repository %d:%s> is archived", id, full))
		return true
	}
	return false
}

func gtLabelJSON(l *repoLabel, base string, r *repo) map[string]any {
	return map[string]any{
		"id":          l.id,
		"name":        l.name,
		"color":       l.color,
		"description": l.description,
		"url":         base + "/api/v1/repos/" + r.fullName() + "/labels/" + strconv.FormatInt(l.id, 10),
		"exclusive":   false,
		"is_archived": false,
	}
}

// gtPRLabelsLocked renders a PR's labels. Caller holds s.mu.
func gtPRLabelsLocked(r *repo, pr *pullRequest, base string) []any {
	out := make([]any, 0, len(pr.labels))
	for _, name := range pr.labels {
		l := findLabelLocked(r, name)
		if l == nil {
			l = &repoLabel{name: name, color: "ededed"}
		}
		out = append(out, gtLabelJSON(l, base, r))
	}
	return out
}

// gtPullJSONLocked renders a Gitea/Forgejo pull request (B-GT4). Caller holds s.mu.
func (s *Server) gtPullJSONLocked(r *repo, pr *pullRequest, base string) map[string]any {
	repoJSON := gtRepoJSON(r, base)
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
	}
	n := strconv.Itoa(pr.number)
	return map[string]any{
		"id":               pr.id,
		"number":           pr.number,
		"title":            pr.title,
		"body":             pr.body,
		"state":            state,
		"merged":           pr.state == stateMerged,
		"merged_at":        tsPtr(r.provider, pr.mergedAt),
		"closed_at":        tsPtr(r.provider, pr.closedAt),
		"created_at":       ts(r.provider, pr.createdAt),
		"updated_at":       ts(r.provider, pr.updatedAt),
		"mergeable":        pr.state == stateOpen && s.mergeabilityKnownLocked(pr) && !pr.conflicts,
		"merge_commit_sha": mergeSHA,
		"user":             map[string]any{"id": stableUserID("user:" + pr.author), "login": pr.author, "username": pr.author},
		"labels":           gtPRLabelsLocked(r, pr, base),
		"html_url":         base + "/" + r.fullName() + "/pulls/" + n,
		"url":              base + "/" + r.fullName() + "/pulls/" + n,
		"diff_url":         base + "/" + r.fullName() + "/pulls/" + n + ".diff",
		"patch_url":        base + "/" + r.fullName() + "/pulls/" + n + ".patch",
		"head": map[string]any{
			"label":   pr.source,
			"ref":     "refs/pull/" + n + "/head",
			"sha":     pr.headSHA,
			"repo_id": r.id,
			"repo":    repoJSON,
		},
		"base": map[string]any{
			"label":   pr.target,
			"ref":     pr.target,
			"sha":     pr.baseSHA,
			"repo_id": r.id,
			"repo":    repoJSON,
		},
	}
}

func (s *Server) gtWritePull(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		gtError(w, rp.provider, http.StatusNotFound, gtNotFound)
		return
	}
	out := s.gtPullJSONLocked(rp, pr, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

func (s *Server) gtGetRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := gtRepoJSON(rp, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtListPulls(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	s.mu.Lock()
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
		default:
		}
		list = append(list, pr)
	}
	slices.Reverse(list)
	pw := paginate(w, r, len(list), pageParams{sizeParam: "limit", defaultSize: 30, maxSize: 50, linkHeader: true, totalCount: true})
	out := []any{}
	base := baseURLFromRequest(r)
	for _, pr := range pageSlice(list, pw) {
		out = append(out, s.gtPullJSONLocked(rp, pr, base))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtCreatePull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	if s.gtArchivedError(w, rp) {
		return
	}
	var body struct {
		Title  string  `json:"title"`
		Head   string  `json:"head"`
		Base   string  `json:"base"`
		Body   string  `json:"body"`
		Labels []int64 `json:"labels"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	head := body.Head
	if _, branch, found := strings.Cut(head, ":"); found {
		head = branch
	}
	if body.Title == "" {
		gtError(w, rc.p, http.StatusUnprocessableEntity, "[Title]: Required")
		return
	}
	_, okHead := s.branchSHA(rp.dir, head)
	_, okBase := s.branchSHA(rp.dir, body.Base)
	if head == "" || body.Base == "" || !okHead || !okBase {
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return
	}
	if head == body.Base {
		gtError(w, rc.p, http.StatusUnprocessableEntity, "Invalid PullRequest: There are no changes between the head and the base")
		return
	}
	s.mu.Lock()
	var labels []string
	for _, id := range body.Labels {
		for _, l := range rp.labels {
			if l.id == id && !slices.Contains(labels, l.name) {
				labels = append(labels, l.name)
			}
		}
	}
	s.mu.Unlock()
	created, existing, _ := s.createPR(rp, body.Title, body.Body, head, body.Base, rc.pr.name, labels, nil)
	if existing != nil {
		s.mu.Lock()
		msg := fmt.Sprintf("pull request already exists for these targets [id: %d, issue_id: %d, head_repo_id: %d, base_repo_id: %d, head_branch: %s, base_branch: %s]",
			existing.id, existing.number, rp.id, rp.id, existing.source, existing.target)
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusConflict, msg)
		return
	}
	s.gtWritePull(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) gtGetPull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	s.gtWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) gtEditPull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	if body.Base != nil && *body.Base != "" {
		if _, ok := s.branchSHA(rp.dir, *body.Base); !ok {
			gtError(w, rc.p, http.StatusNotFound, gtNotFound)
			return
		}
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return
	}
	if body.State != nil && *body.State != "" && pr.state == stateMerged {
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusPreconditionFailed, "cannot change state of this pull request, it was already merged")
		return
	}
	now := s.now()
	if body.Title != nil && *body.Title != "" {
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
			_ = s.closePR(rp, id, rc.pr.name)
		case *body.State == "open" && state == stateClosed:
			_ = s.reopenPR(rp, id, rc.pr.name)
		default:
		}
	}
	if retarget {
		s.refreshPR(rp, id)
	}
	s.gtWritePull(w, r, rp, id, http.StatusCreated)
}

func (s *Server) gtIsMerged(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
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
	writeEmpty(w, http.StatusNotFound)
}

func (s *Server) gtMergePull(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	if s.gtArchivedError(w, rp) {
		return
	}
	var body struct {
		Do           string `json:"Do"`
		Title        string `json:"MergeTitleField"`
		Message      string `json:"MergeMessageField"`
		HeadCommitID string `json:"head_commit_id"`
		ForceMerge   bool   `json:"force_merge"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	switch body.Do {
	case "", "merge", "squash":
	case "rebase", "rebase-merge", "fast-forward-only", "manually-merged":
		gtError(w, rc.p, http.StatusMethodNotAllowed, "The merge style "+body.Do+" is not allowed")
		return
	default:
		gtError(w, rc.p, http.StatusUnprocessableEntity, "[Do]: Invalid merge style")
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return
	}
	switch pr.state {
	case stateMerged:
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		return
	case stateClosed:
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return
	default:
	}
	if !s.mergeabilityKnownLocked(pr) || pr.conflicts {
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusMethodNotAllowed, "Please try again later")
		return
	}
	missing := s.missingRequiredLocked(rp, pr)
	forced := body.ForceMerge && strings.EqualFold(rc.pr.name, rp.owner)
	head := pr.headSHA
	s.mu.Unlock()
	if len(missing) > 0 && !forced {
		gtError(w, rc.p, http.StatusMethodNotAllowed, "Not all required status checks successful")
		return
	}
	if body.HeadCommitID != "" && !strings.EqualFold(body.HeadCommitID, head) {
		gtError(w, rc.p, http.StatusConflict, "head out of date")
		return
	}
	o := mergeOpts{author: rc.pr.name, squash: body.Do == "squash", expectedHead: body.HeadCommitID, req: body.Message}
	if body.Title != "" {
		o.override = body.Title
		if body.Message != "" {
			o.override += "\n\n" + body.Message
		}
	}
	if _, err := s.landMerge(rp, id, o); err != nil {
		var hm *headMismatchError
		switch {
		case errors.Is(err, errMergeConflict):
			gtError(w, rc.p, http.StatusConflict, "Merge conflicts")
		case errors.As(err, &hm):
			gtError(w, rc.p, http.StatusConflict, "head out of date")
		case errors.Is(err, errPRNotOpen):
			gtError(w, rc.p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		default:
			gtError(w, rc.p, http.StatusMethodNotAllowed, err.Error())
		}
		return
	}
	writeEmpty(w, http.StatusOK)
}

// ---- labels ----

var gtColorRe = regexp.MustCompile(`^#?([0-9a-fA-F]{6}|[0-9a-fA-F]{3})$`)

func (s *Server) gtListLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	labels := append([]*repoLabel(nil), rp.labels...)
	pw := paginate(w, r, len(labels), pageParams{sizeParam: "limit", defaultSize: 30, maxSize: 50, totalCount: true})
	out := []any{}
	for _, l := range pageSlice(labels, pw) {
		out = append(out, gtLabelJSON(l, baseURLFromRequest(r), rp))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtCreateLabel(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	if body.Name == "" {
		gtError(w, rc.p, http.StatusUnprocessableEntity, "[Name]: Required")
		return
	}
	if !gtColorRe.MatchString(body.Color) {
		gtError(w, rc.p, http.StatusUnprocessableEntity, "bad color code")
		return
	}
	s.mu.Lock()
	l := &repoLabel{id: s.nextIDLocked(), name: body.Name, color: strings.TrimPrefix(body.Color, "#"), description: body.Description}
	rp.labels = append(rp.labels, l)
	out := gtLabelJSON(l, baseURLFromRequest(r), rp)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) gtWriteIssueLabels(w http.ResponseWriter, r *http.Request, rp *repo, id int64) {
	s.mu.Lock()
	out := []any{}
	if pr := s.prs[id]; pr != nil {
		out = gtPRLabelsLocked(rp, pr, baseURLFromRequest(r))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtListIssueLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	s.gtWriteIssueLabels(w, r, rp, id)
}

func (s *Server) gtAddIssueLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Labels []json.RawMessage `json:"labels"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr != nil {
		for _, raw := range body.Labels {
			var l *repoLabel
			var n int64
			var name string
			if json.Unmarshal(raw, &n) == nil {
				for _, cand := range rp.labels {
					if cand.id == n {
						l = cand
						break
					}
				}
			} else if json.Unmarshal(raw, &name) == nil {
				if v, err := strconv.ParseInt(name, 10, 64); err == nil {
					for _, cand := range rp.labels {
						if cand.id == v {
							l = cand
							break
						}
					}
				}
				if l == nil {
					l = findLabelLocked(rp, name)
				}
			}
			if l != nil && !slices.Contains(pr.labels, l.name) {
				pr.labels = append(pr.labels, l.name)
				pr.updatedAt = s.now()
			}
		}
	}
	s.mu.Unlock()
	s.gtWriteIssueLabels(w, r, rp, id)
}

func (s *Server) gtRemoveIssueLabel(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.gtPR(w, rp, rc)
	if !ok {
		return
	}
	labelID, err := strconv.ParseInt(rc.param("id"), 10, 64)
	s.mu.Lock()
	var l *repoLabel
	if err == nil {
		for _, cand := range rp.labels {
			if cand.id == labelID {
				l = cand
				break
			}
		}
	}
	if l == nil {
		s.mu.Unlock()
		gtError(w, rc.p, http.StatusUnprocessableEntity, "label does not exist [id: "+rc.param("id")+"]")
		return
	}
	if pr := s.prs[id]; pr != nil {
		if idx := slices.Index(pr.labels, l.name); idx >= 0 {
			pr.labels = slices.Delete(pr.labels, idx, idx+1)
			pr.updatedAt = s.now()
		}
	}
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

// ---- commit statuses (B-GT3) ----

var gtStatusStates = []string{"pending", "success", "error", "failure", "warning"}

func gtStatusJSON(r *repo, cs *commitStatus, base string) map[string]any {
	return map[string]any{
		"id":          cs.id,
		"status":      cs.state,
		"target_url":  cs.targetURL,
		"description": cs.description,
		"context":     cs.context,
		"created_at":  ts(r.provider, cs.createdAt),
		"updated_at":  ts(r.provider, cs.updatedAt),
		"url":         base + "/api/v1/repos/" + r.fullName() + "/statuses/" + cs.sha,
		"creator":     map[string]any{"login": cs.name, "id": stableUserID("user:" + cs.name)},
	}
}

func (s *Server) gtCreateStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeJSONBody(w, r, rc.p, &body) {
		return
	}
	if !slices.Contains(gtStatusStates, body.State) {
		gtError(w, rc.p, http.StatusUnprocessableEntity, "[State]: Invalid commit status state")
		return
	}
	shaParam := rc.param("sha")
	sha, ok := s.resolveCommit(rp.dir, shaParam)
	if !ok {
		if rc.p == Forgejo {
			gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		} else {
			gtError(w, rc.p, http.StatusInternalServerError, "CreateCommitStatus: GetCommit: object does not exist [id: "+shaParam+", rel_path: ]")
		}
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
	out := gtStatusJSON(rp, cs, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// gtStatusesLocked returns a commit's statuses oldest first. Caller holds s.mu.
func (s *Server) gtStatusesLocked(rp *repo, sha string) []*commitStatus {
	var list []*commitStatus
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && cs.kind == statusKindStatus && cs.sha == sha {
			list = append(list, cs)
		}
	}
	return list
}

func (s *Server) gtListStatuses(param string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
		rp, ok := s.gtRepo(w, rc)
		if !ok {
			return
		}
		sha, ok := s.resolveCommit(rp.dir, rc.param(param))
		if !ok {
			gtError(w, rc.p, http.StatusNotFound, gtNotFound)
			return
		}
		s.mu.Lock()
		list := s.gtStatusesLocked(rp, sha)
		switch r.URL.Query().Get("sort") {
		case "recentupdate", "highestindex":
			slices.Reverse(list)
		default:
		}
		pw := paginate(w, r, len(list), pageParams{sizeParam: "limit", defaultSize: 30, maxSize: 50, linkHeader: true, totalCount: true})
		out := []any{}
		for _, cs := range pageSlice(list, pw) {
			out = append(out, gtStatusJSON(rp, cs, baseURLFromRequest(r)))
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
	}
}

// gtStateRank orders states from best to worst.
var gtStateRank = map[string]int{"success": 0, "pending": 1, "warning": 2, "failure": 3, "error": 4}

func (s *Server) gtCombinedStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.gtRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("ref"))
	if !ok {
		gtError(w, rc.p, http.StatusNotFound, gtNotFound)
		return
	}
	s.mu.Lock()
	list := s.gtStatusesLocked(rp, sha)
	if len(list) == 0 {
		s.mu.Unlock()
		writeEmpty(w, http.StatusOK)
		return
	}
	latest := map[string]*commitStatus{}
	var order []string
	for _, cs := range list {
		if _, seen := latest[cs.context]; !seen {
			order = append(order, cs.context)
		}
		latest[cs.context] = cs
	}
	worst := "success"
	statuses := []any{}
	base := baseURLFromRequest(r)
	for _, ctx := range order {
		cs := latest[ctx]
		statuses = append(statuses, gtStatusJSON(rp, cs, base))
		if gtStateRank[cs.state] > gtStateRank[worst] {
			worst = cs.state
		}
	}
	repoJSON := gtRepoJSON(rp, base)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"state":       worst,
		"sha":         sha,
		"total_count": len(statuses),
		"statuses":    statuses,
		"repository":  repoJSON,
	})
}
