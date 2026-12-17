package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const ghPrefix = "/api/v3"

var hexColorRe = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

// registerGitHub registers the GitHub REST routes (B-GH).
func (s *Server) registerGitHub(mux *http.ServeMux) {
	p := GitHub
	// GitHub App (JWT) routes.
	s.handleApp(mux, "GET "+ghPrefix+"/app", s.ghGetApp)
	s.handleApp(mux, "GET "+ghPrefix+"/app/installations", s.ghListInstallations)
	s.handleApp(mux, "POST "+ghPrefix+"/app/installations/{id}/access_tokens", s.ghAccessToken)
	s.handleApp(mux, "GET "+ghPrefix+"/repos/{owner}/{repo}/installation", func(w http.ResponseWriter, r *http.Request, app *githubApp) {
		s.ghInstallationFor(w, r, app, r.PathValue("owner"))
	})
	s.handleApp(mux, "GET "+ghPrefix+"/orgs/{account}/installation", func(w http.ResponseWriter, r *http.Request, app *githubApp) {
		s.ghInstallationFor(w, r, app, r.PathValue("account"))
	})
	s.handleApp(mux, "GET "+ghPrefix+"/users/{account}/installation", func(w http.ResponseWriter, r *http.Request, app *githubApp) {
		s.ghInstallationFor(w, r, app, r.PathValue("account"))
	})

	// Token routes.
	s.handle(mux, p, "GET "+ghPrefix+"/user", func(w http.ResponseWriter, _ *http.Request, pr *principal) {
		writeJSON(w, http.StatusOK, ghUser(pr.name))
	})
	repoBase := ghPrefix + "/repos/{owner}/{repo}"
	s.handle(mux, p, "GET "+repoBase, s.ghRepoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		writeJSON(w, http.StatusOK, githubRepoJSON(rp, requestBase(r)))
	}))
	s.handle(mux, p, "GET "+repoBase+"/pulls", s.ghRepoHandler(s.ghListPulls))
	s.handle(mux, p, "POST "+repoBase+"/pulls", s.ghRepoHandler(s.ghCreatePull))
	s.handle(mux, p, "GET "+repoBase+"/pulls/{n}", s.ghPullHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pull *pullRequest) {
		s.ghWritePull(w, r, http.StatusOK, pull)
	}))
	s.handle(mux, p, "PATCH "+repoBase+"/pulls/{n}", s.ghPullHandler(s.ghEditPull))
	s.handle(mux, p, "GET "+repoBase+"/pulls/{n}/merge", s.ghPullHandler(func(w http.ResponseWriter, _ *http.Request, _ *principal, pull *pullRequest) {
		s.mu.Lock()
		merged := pull.state == stateMerged
		s.mu.Unlock()
		if merged {
			writeEmpty(w, http.StatusNoContent)
			return
		}
		writeProviderError(w, p, http.StatusNotFound, "Not Found")
	}))
	s.handle(mux, p, "PUT "+repoBase+"/pulls/{n}/merge", s.ghPullHandler(s.ghMergePull))
	s.handle(mux, p, "GET "+repoBase+"/labels", s.ghRepoHandler(s.ghListLabels))
	s.handle(mux, p, "POST "+repoBase+"/labels", s.ghRepoHandler(s.ghCreateLabel))
	s.handle(mux, p, "GET "+repoBase+"/issues/{n}/labels", s.ghPullHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pull *pullRequest) {
		s.mu.Lock()
		out := s.ghPRLabelsLocked(pull)
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
	}))
	s.handle(mux, p, "POST "+repoBase+"/issues/{n}/labels", s.ghPullHandler(s.ghAddLabels))
	s.handle(mux, p, "PUT "+repoBase+"/issues/{n}/labels", s.ghPullHandler(s.ghAddLabels))
	s.handle(mux, p, "DELETE "+repoBase+"/issues/{n}/labels/{name}", s.ghPullHandler(s.ghRemoveLabel))
	s.handle(mux, p, "POST "+repoBase+"/check-runs", s.ghRepoHandler(s.ghCreateCheckRun))
	s.handle(mux, p, "GET "+repoBase+"/check-runs/{id}", s.ghRepoHandler(s.ghGetCheckRun))
	s.handle(mux, p, "PATCH "+repoBase+"/check-runs/{id}", s.ghRepoHandler(s.ghUpdateCheckRun))
	s.handle(mux, p, "GET "+repoBase+"/commits/{ref}/check-runs", s.ghRepoHandler(s.ghListCheckRuns))
	s.handle(mux, p, "POST "+repoBase+"/statuses/{sha}", s.ghRepoHandler(s.ghCreateStatus))
	s.handle(mux, p, "GET "+repoBase+"/commits/{ref}/status", s.ghRepoHandler(s.ghCombinedStatus))
	s.handle(mux, p, "GET "+repoBase+"/commits/{ref}/statuses", s.ghRepoHandler(s.ghListStatuses))
}

// handleApp registers a GitHub App (JWT) route (B-GH2).
func (s *Server) handleApp(mux *http.ServeMux, pattern string, h func(http.ResponseWriter, *http.Request, *githubApp)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		app, err := s.verifyAppJWT(r)
		if err != nil {
			writeProviderError(w, GitHub, http.StatusUnauthorized, err.Error())
			return
		}
		pr := &principal{name: "promoter-app", key: "app:" + strconv.FormatInt(app.id, 10), appID: app.id}
		reqState(r).principal = pr.name
		if !s.applyRateLimit(w, GitHub, pr) {
			return
		}
		h(w, r, app)
	})
}

type ghRepoFunc func(http.ResponseWriter, *http.Request, *principal, *repo)

type ghPullFunc func(http.ResponseWriter, *http.Request, *principal, *pullRequest)

// ghRepoHandler resolves {owner}/{repo} for the principal (B-GH3).
func (s *Server) ghRepoHandler(h ghRepoFunc) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		owner := r.PathValue("owner")
		if pr.installationID != 0 && !strings.EqualFold(owner, pr.account) {
			writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
			return
		}
		rp := s.findRepo(GitHub, owner, "", r.PathValue("repo"))
		if rp == nil {
			writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
			return
		}
		h(w, r, pr, rp)
	}
}

// ghPullHandler resolves {n} within the repository.
func (s *Server) ghPullHandler(h ghPullFunc) authedHandler {
	return s.ghRepoHandler(func(w http.ResponseWriter, r *http.Request, pr *principal, rp *repo) {
		n, ok := pathInt(r, "n")
		var pull *pullRequest
		if ok {
			s.mu.Lock()
			pull = s.prByNumberLocked(rp, n)
			s.mu.Unlock()
		}
		if pull == nil {
			writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
			return
		}
		h(w, r, pr, pull)
	})
}

// ---- JSON ----

func ghUser(login string) obj {
	return obj{"login": login, "id": stableUserID("user:" + login), "type": "User", "site_admin": false}
}

// githubRepoJSON renders a GitHub repository.
func githubRepoJSON(r *repo, base string) obj {
	full := r.fullName()
	return obj{
		"id":             r.id,
		"node_id":        "R_" + strconv.FormatInt(r.id, 10),
		"name":           r.name,
		"full_name":      full,
		"owner":          obj{"login": r.owner, "id": stableUserID("user:" + r.owner), "type": "Organization"},
		"private":        false,
		"visibility":     "public",
		"html_url":       base + "/" + full,
		"url":            base + ghPrefix + "/repos/" + full,
		"clone_url":      base + "/" + full + ".git",
		"default_branch": r.defaultBranch,
		"created_at":     fmtTime(GitHub, r.createdAt),
	}
}

func ghLabelJSON(l *repoLabel, base string, r *repo) obj {
	return obj{
		"id":          l.id,
		"node_id":     "LA_" + strconv.FormatInt(l.id, 10),
		"url":         base + ghPrefix + "/repos/" + r.fullName() + "/labels/" + url.PathEscape(l.name),
		"name":        l.name,
		"color":       l.color,
		"description": l.description,
		"default":     false,
	}
}

// ghPRLabelsLocked renders the labels of a PR. Callers hold s.mu.
func (s *Server) ghPRLabelsLocked(pr *pullRequest) []obj {
	out := make([]obj, 0, len(pr.labels))
	for _, name := range pr.labels {
		if l := pr.repo.labelByName(name); l != nil {
			out = append(out, obj{"id": l.id, "name": l.name, "color": l.color, "description": l.description, "default": false})
		} else {
			out = append(out, obj{"id": 0, "name": name, "color": "ededed", "description": "", "default": false})
		}
	}
	return out
}

// githubPullLocked renders a GitHub pull request (B-GH7). Callers hold s.mu.
func (s *Server) githubPullLocked(pr *pullRequest, base string) obj {
	r := pr.repo
	full := r.fullName()
	now := s.now()
	repoJSON := githubRepoJSON(r, base)
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeable any
	mergeableState := "unknown"
	if pr.state == stateOpen && pr.mergeabilityKnown(now) {
		mergeable = !pr.conflicts
		missing, _ := s.requiredReportLocked(pr)
		switch {
		case pr.conflicts:
			mergeableState = "dirty"
		case len(missing) > 0:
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
	var mergedBy any
	if pr.state == stateMerged {
		mergedBy = ghUser(pr.author)
	}
	return obj{
		"id":                    pr.id,
		"node_id":               "PR_" + strconv.FormatInt(pr.id, 10),
		"number":                pr.number,
		"state":                 state,
		"locked":                false,
		"draft":                 false,
		"title":                 pr.title,
		"body":                  pr.body,
		"user":                  ghUser(pr.author),
		"labels":                s.ghPRLabelsLocked(pr),
		"created_at":            fmtTime(GitHub, pr.createdAt),
		"updated_at":            fmtTime(GitHub, pr.updatedAt),
		"closed_at":             fmtTimePtr(GitHub, pr.closedAt),
		"merged_at":             fmtTimePtr(GitHub, pr.mergedAt),
		"merged":                pr.state == stateMerged,
		"merged_by":             mergedBy,
		"mergeable":             mergeable,
		"mergeable_state":       mergeableState,
		"merge_commit_sha":      mergeSHA,
		"html_url":              base + "/" + full + "/pull/" + strconv.Itoa(pr.number),
		"url":                   base + ghPrefix + "/repos/" + full + "/pulls/" + strconv.Itoa(pr.number),
		"issue_url":             base + ghPrefix + "/repos/" + full + "/issues/" + strconv.Itoa(pr.number),
		"diff_url":              base + "/" + full + "/pull/" + strconv.Itoa(pr.number) + ".diff",
		"maintainer_can_modify": false,
		"head": obj{
			"label": r.owner + ":" + pr.source, "ref": pr.source, "sha": pr.headSHA, "repo": repoJSON,
			"user": obj{"login": r.owner},
		},
		"base": obj{
			"label": r.owner + ":" + pr.target, "ref": pr.target, "sha": pr.baseSHA, "repo": repoJSON,
			"user": obj{"login": r.owner},
		},
	}
}

func (s *Server) ghWritePull(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	s.mu.Lock()
	out := s.githubPullLocked(pr, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// ghValidation writes GitHub's 422 Validation Failed with one error.
func ghValidation(w http.ResponseWriter, resource, field, code, msg string) {
	e := obj{"resource": resource, "code": code}
	if field != "" {
		e["field"] = field
	}
	if msg != "" {
		e["message"] = msg
	}
	writeJSON(w, http.StatusUnprocessableEntity, obj{
		"message":           "Validation Failed",
		"errors":            []obj{e},
		"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
		"status":            "422",
	})
}

// ---- app routes ----

func (s *Server) ghInstallationJSON(app *githubApp, inst GitHubInstallation, base string) obj {
	return obj{
		"id":                   inst.ID,
		"app_id":               app.id,
		"app_slug":             "promoter-app",
		"client_id":            app.clientID,
		"account":              obj{"login": inst.Account, "id": stableUserID("user:" + inst.Account), "type": "Organization"},
		"target_type":          "Organization",
		"repository_selection": "all",
		"access_tokens_url":    base + ghPrefix + "/app/installations/" + strconv.FormatInt(inst.ID, 10) + "/access_tokens",
		"html_url":             base + "/settings/installations/" + strconv.FormatInt(inst.ID, 10),
		"permissions":          ghPermissions(),
		"events":               []string{},
	}
}

func ghPermissions() obj {
	return obj{"contents": "write", "pull_requests": "write", "checks": "write", "statuses": "write", "metadata": "read"}
}

func (s *Server) appInstallations(app *githubApp) []GitHubInstallation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.apps[app.id]; cur != nil {
		return append([]GitHubInstallation{}, cur.installations...)
	}
	return append([]GitHubInstallation{}, app.installations...)
}

func (s *Server) ghGetApp(w http.ResponseWriter, r *http.Request, app *githubApp) {
	base := requestBase(r)
	writeJSON(w, http.StatusOK, obj{
		"id":                  app.id,
		"slug":                "promoter-app",
		"name":                "promoter-app",
		"client_id":           app.clientID,
		"owner":               obj{"login": "scmserver", "type": "Organization"},
		"html_url":            base + "/apps/promoter-app",
		"permissions":         ghPermissions(),
		"events":              []string{},
		"installations_count": len(s.appInstallations(app)),
		"created_at":          fmtTime(GitHub, s.now()),
		"updated_at":          fmtTime(GitHub, s.now()),
	})
}

func (s *Server) ghListInstallations(w http.ResponseWriter, r *http.Request, app *githubApp) {
	insts := s.appInstallations(app)
	pg := parsePage(r, "per_page", 30, 100)
	out := make([]obj, 0, len(insts))
	for _, inst := range pageSlice(insts, pg) {
		out = append(out, s.ghInstallationJSON(app, inst, requestBase(r)))
	}
	setLinkHeader(w, r, pg, len(insts))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghAccessToken(w http.ResponseWriter, r *http.Request, app *githubApp) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		for _, inst := range s.appInstallations(app) {
			if inst.ID == id {
				token, expires := s.newInstallationToken(app, inst)
				writeJSON(w, http.StatusCreated, obj{
					"token":                token,
					"expires_at":           expires.UTC().Format(time.RFC3339),
					"permissions":          ghPermissions(),
					"repository_selection": "all",
				})
				return
			}
		}
	}
	writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
}

func (s *Server) ghInstallationFor(w http.ResponseWriter, r *http.Request, app *githubApp, account string) {
	for _, inst := range s.appInstallations(app) {
		if strings.EqualFold(inst.Account, account) {
			writeJSON(w, http.StatusOK, s.ghInstallationJSON(app, inst, requestBase(r)))
			return
		}
	}
	writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
}

// ---- pulls ----

func (s *Server) ghListPulls(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	head := q.Get("head")
	headBranch := ""
	if head != "" {
		owner, branch, found := strings.Cut(head, ":")
		if !found {
			branch, owner = head, rp.owner
		}
		if !strings.EqualFold(owner, rp.owner) {
			headBranch = "\x00" // matches nothing
		} else {
			headBranch = branch
		}
	}
	baseBranch := q.Get("base")
	base := requestBase(r)
	pg := parsePage(r, "per_page", 30, 100)

	s.mu.Lock()
	var matched []*pullRequest
	for _, pr := range reverse(s.listablePRsLocked(rp)) {
		switch state {
		case "open":
			if pr.state != stateOpen {
				continue
			}
		case "closed":
			if pr.state == stateOpen {
				continue
			}
		}
		if head != "" && pr.source != headBranch {
			continue
		}
		if baseBranch != "" && pr.target != baseBranch {
			continue
		}
		matched = append(matched, pr)
	}
	out := make([]obj, 0, len(matched))
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.githubPullLocked(pr, base))
	}
	s.mu.Unlock()
	setLinkHeader(w, r, pg, len(matched))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreatePull(w http.ResponseWriter, r *http.Request, pr *principal, rp *repo) {
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
	}
	if !decodeProviderBody(w, r, GitHub, &body) {
		return
	}
	switch {
	case body.Title == "":
		ghValidation(w, "PullRequest", "title", "missing_field", "")
		return
	case body.Head == "":
		ghValidation(w, "PullRequest", "head", "missing_field", "")
		return
	case body.Base == "":
		ghValidation(w, "PullRequest", "base", "missing_field", "")
		return
	}
	head := body.Head
	if owner, branch, found := strings.Cut(head, ":"); found {
		if !strings.EqualFold(owner, rp.owner) {
			ghValidation(w, "PullRequest", "head", "invalid", "")
			return
		}
		head = branch
	}
	headSHA := s.branchSHA(rp.dir, head)
	if headSHA == "" {
		ghValidation(w, "PullRequest", "head", "invalid", "")
		return
	}
	baseSHA := s.branchSHA(rp.dir, body.Base)
	if baseSHA == "" {
		ghValidation(w, "PullRequest", "base", "invalid", "")
		return
	}
	if s.isAncestor(rp.dir, headSHA, baseSHA) {
		ghValidation(w, "PullRequest", "", "custom", "No commits between "+body.Base+" and "+head)
		return
	}
	created, err := s.createPR(rp, pr.name, body.Title, body.Body, head, body.Base, nil)
	if err != nil {
		ghValidation(w, "PullRequest", "", "custom", "A pull request already exists for "+rp.owner+":"+head+".")
		return
	}
	w.Header().Set("Location", requestBase(r)+ghPrefix+"/repos/"+rp.fullName()+"/pulls/"+strconv.Itoa(created.number))
	s.ghWritePull(w, r, http.StatusCreated, created)
}

func (s *Server) ghEditPull(w http.ResponseWriter, r *http.Request, p *principal, pull *pullRequest) {
	data, err := readBody(r)
	if err != nil {
		writeProviderError(w, GitHub, http.StatusBadRequest, err.Error())
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &body); err != nil {
			writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
			return
		}
	}
	if body.State != nil && *body.State != "open" && *body.State != "closed" {
		ghValidation(w, "PullRequest", "state", "invalid", "")
		return
	}
	if body.Base != nil && *body.Base != "" && s.branchSHA(pull.repo.dir, *body.Base) == "" {
		ghValidation(w, "PullRequest", "base", "invalid", "")
		return
	}
	s.mu.Lock()
	if body.State != nil && *body.State == "open" && pull.state == stateMerged {
		s.mu.Unlock()
		ghValidation(w, "PullRequest", "state", "custom", "state cannot be changed. The pull request has been merged.")
		return
	}
	if body.Title != nil {
		pull.title = *body.Title
	}
	if body.Body != nil {
		pull.body = *body.Body
	}
	pull.updatedAt = s.now()
	state := pull.state
	s.mu.Unlock()

	if body.Base != nil && *body.Base != "" && state == stateOpen {
		s.retarget(pull, *body.Base)
	}
	if body.State != nil {
		switch {
		case *body.State == "closed" && state == stateOpen:
			_ = s.closePR(pull, p.name)
		case *body.State == "open" && state == stateClosed:
			if err := s.reopenPR(pull, p.name); err != nil {
				ghValidation(w, "PullRequest", "state", "custom", err.Error())
				return
			}
		}
	}
	s.ghWritePull(w, r, http.StatusOK, pull)
}

// requiredMessage renders GitHub's missing-required-status message.
func ghRequiredMessage(missing []string, total int) string {
	if len(missing) == 1 {
		return `Required status check "` + missing[0] + `" is expected.`
	}
	return fmt.Sprintf("%d of %d required status checks are expected.", len(missing), total)
}

func (s *Server) ghMergePull(w http.ResponseWriter, r *http.Request, p *principal, pull *pullRequest) {
	var body struct {
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
	}
	if !decodeProviderBody(w, r, GitHub, &body) {
		return
	}
	squash := false
	switch body.MergeMethod {
	case "", "merge":
	case "squash":
		squash = true
	case "rebase":
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Rebase merges are not allowed on this repository.")
		return
	default:
		ghValidation(w, "PullRequest", "merge_method", "invalid", "")
		return
	}
	s.mu.Lock()
	if pull.state != stateOpen {
		s.mu.Unlock()
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	missing, _ := s.requiredReportLocked(pull)
	total := len(pull.repo.protection[pull.target])
	mergeMsg, squashMsg := defaultMergeMessages(pull, body.CommitMessage)
	if body.CommitTitle != "" {
		rest := body.CommitMessage
		if rest == "" {
			rest = pull.title
		}
		mergeMsg = body.CommitTitle + "\n\n" + rest
		squashMsg = mergeMsg
	}
	s.mu.Unlock()
	if len(missing) > 0 {
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, ghRequiredMessage(missing, total))
		return
	}
	err := s.landMerge(pull, mergeOptions{author: p.name, mergeMsg: mergeMsg, squashMsg: squashMsg, expectedHead: body.SHA, squash: squash})
	if err != nil {
		var hm *headMismatchError
		switch {
		case errors.As(err, &hm):
			writeProviderError(w, GitHub, http.StatusConflict, "Head branch was modified. Review and try the merge again.")
		case errors.Is(err, errMergeConflict):
			writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Merge conflict")
		default:
			writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		}
		return
	}
	s.mu.Lock()
	sha := pull.mergeCommitSHA
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"sha": sha, "merged": true, "message": "Pull Request successfully merged"})
}

// ---- labels ----

func (s *Server) ghListLabels(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	pg := parsePage(r, "per_page", 30, 100)
	base := requestBase(r)
	s.mu.Lock()
	labels := append([]*repoLabel{}, rp.labels...)
	out := make([]obj, 0, len(labels))
	for _, l := range pageSlice(labels, pg) {
		out = append(out, ghLabelJSON(l, base, rp))
	}
	s.mu.Unlock()
	setLinkHeader(w, r, pg, len(labels))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreateLabel(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeProviderBody(w, r, GitHub, &body) {
		return
	}
	if body.Name == "" {
		ghValidation(w, "Label", "name", "missing_field", "")
		return
	}
	color := strings.TrimPrefix(body.Color, "#")
	if color == "" {
		color = "ededed"
	}
	if !hexColorRe.MatchString(color) {
		ghValidation(w, "Label", "color", "invalid", "")
		return
	}
	s.mu.Lock()
	for _, l := range rp.labels {
		if strings.EqualFold(l.name, body.Name) {
			s.mu.Unlock()
			ghValidation(w, "Label", "name", "already_exists", "")
			return
		}
	}
	l := &repoLabel{createdAt: s.now(), name: body.Name, color: strings.ToLower(color), description: body.Description, id: s.newID()}
	rp.labels = append(rp.labels, l)
	out := ghLabelJSON(l, requestBase(r), rp)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// ensureLabelLocked returns the repository label with name, creating it with color when missing. Callers hold s.mu.
func (s *Server) ensureLabelLocked(rp *repo, name, color string) *repoLabel {
	if l := rp.labelByName(name); l != nil {
		return l
	}
	l := &repoLabel{createdAt: s.now(), name: name, color: color, id: s.newID()}
	rp.labels = append(rp.labels, l)
	return l
}

func (s *Server) ghAddLabels(w http.ResponseWriter, r *http.Request, _ *principal, pull *pullRequest) {
	data, err := readBody(r)
	if err != nil {
		writeProviderError(w, GitHub, http.StatusBadRequest, err.Error())
		return
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		var wrapped struct {
			Labels []string `json:"labels"`
		}
		if err2 := json.Unmarshal(data, &wrapped); err2 != nil {
			writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
			return
		}
		names = wrapped.Labels
	}
	s.mu.Lock()
	replace := r.Method == http.MethodPut
	if replace {
		pull.labels = []string{}
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		s.ensureLabelLocked(pull.repo, name, "ededed")
		if !containsString(pull.labels, name) {
			pull.labels = append(pull.labels, name)
		}
	}
	pull.updatedAt = s.now()
	out := s.ghPRLabelsLocked(pull)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghRemoveLabel(w http.ResponseWriter, r *http.Request, _ *principal, pull *pullRequest) {
	name := r.PathValue("name")
	s.mu.Lock()
	idx := -1
	for i, l := range pull.labels {
		if l == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		writeProviderError(w, GitHub, http.StatusNotFound, "Label does not exist")
		return
	}
	pull.labels = append(pull.labels[:idx:idx], pull.labels[idx+1:]...)
	pull.updatedAt = s.now()
	out := s.ghPRLabelsLocked(pull)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---- check runs (B-GH6) ----

var (
	ghCheckStatuses    = []string{"queued", "in_progress", "completed", "waiting", "requested", "pending"}
	ghCheckConclusions = []string{"action_required", "cancelled", "failure", "neutral", "success", "skipped", "stale", "timed_out"}
)

func ghCheckRunJSON(cs *commitStatus, rp *repo, base string) obj {
	var detailsURL any
	if cs.targetURL != "" {
		detailsURL = cs.targetURL
	}
	var conclusion any
	if cs.conclusion != "" {
		conclusion = cs.conclusion
	}
	output := cs.output
	if output == nil {
		output = obj{"title": nil, "summary": nil, "text": nil, "annotations_count": 0}
	}
	return obj{
		"id":           cs.id,
		"node_id":      "CR_" + strconv.FormatInt(cs.id, 10),
		"head_sha":     cs.sha,
		"name":         cs.name,
		"status":       cs.status,
		"conclusion":   conclusion,
		"details_url":  detailsURL,
		"external_id":  cs.externalID,
		"started_at":   fmtTimePtr(GitHub, cs.startedAt),
		"completed_at": fmtTimePtr(GitHub, cs.completedAt),
		"output":       output,
		"url":          base + ghPrefix + "/repos/" + rp.fullName() + "/check-runs/" + strconv.FormatInt(cs.id, 10),
		"html_url":     base + "/" + rp.fullName() + "/runs/" + strconv.FormatInt(cs.id, 10),
		"app":          obj{"slug": "promoter-app", "name": "promoter-app"},
	}
}

// ghCheckRunBody is the create/update body of a check run.
type ghCheckRunBody struct {
	Name        *string         `json:"name"`
	HeadSHA     *string         `json:"head_sha"`
	DetailsURL  *string         `json:"details_url"`
	ExternalID  *string         `json:"external_id"`
	Status      *string         `json:"status"`
	Conclusion  *string         `json:"conclusion"`
	StartedAt   *time.Time      `json:"started_at"`
	CompletedAt *time.Time      `json:"completed_at"`
	Output      json.RawMessage `json:"output"`
}

// applyCheckRun validates body and applies it to cs. It returns a validation message on failure.
func applyCheckRun(cs *commitStatus, body ghCheckRunBody, now time.Time) string {
	if body.Name != nil {
		if *body.Name == "" {
			return "name"
		}
		cs.name, cs.context = *body.Name, *body.Name
	}
	if body.DetailsURL != nil && *body.DetailsURL != "" {
		u, err := url.Parse(*body.DetailsURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "details_url"
		}
	}
	if body.DetailsURL != nil {
		cs.targetURL = *body.DetailsURL
	}
	if body.ExternalID != nil {
		cs.externalID = *body.ExternalID
	}
	if len(body.Output) > 0 && string(body.Output) != "null" {
		var out map[string]any
		if err := json.Unmarshal(body.Output, &out); err != nil {
			return "output"
		}
		title, _ := out["title"].(string)
		summary, _ := out["summary"].(string)
		if title == "" || summary == "" {
			return "output"
		}
		cs.output = out
	}
	if body.Status != nil {
		if !containsString(ghCheckStatuses, *body.Status) {
			return "status"
		}
		cs.status = *body.Status
	}
	if body.Conclusion != nil && *body.Conclusion != "" {
		if !containsString(ghCheckConclusions, *body.Conclusion) {
			return "conclusion"
		}
		cs.conclusion = *body.Conclusion
		cs.status = "completed"
	}
	if cs.status == "" {
		cs.status = "queued"
	}
	if cs.status == "completed" && cs.conclusion == "" {
		return "conclusion"
	}
	if cs.status != "completed" {
		cs.conclusion = ""
	}
	if body.StartedAt != nil {
		cs.startedAt = timePtr(body.StartedAt.UTC())
	} else if cs.startedAt == nil {
		cs.startedAt = timePtr(now.UTC())
	}
	if body.CompletedAt != nil {
		cs.completedAt = timePtr(body.CompletedAt.UTC())
	} else if cs.status == "completed" && cs.completedAt == nil {
		cs.completedAt = timePtr(now.UTC())
	}
	cs.state = cs.status
	return ""
}

func ghRequireApp(w http.ResponseWriter, p *principal) bool {
	if p.installationID == 0 {
		writeProviderError(w, GitHub, http.StatusForbidden, "You must authenticate via a GitHub App.")
		return false
	}
	return true
}

func decodeCheckRun(w http.ResponseWriter, r *http.Request) (ghCheckRunBody, bool) {
	var body ghCheckRunBody
	data, err := readBody(r)
	if err != nil {
		writeProviderError(w, GitHub, http.StatusBadRequest, err.Error())
		return body, false
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return body, true
	}
	if err := json.Unmarshal(data, &body); err != nil {
		writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return body, false
	}
	return body, true
}

func (s *Server) ghCreateCheckRun(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	if !ghRequireApp(w, p) {
		return
	}
	body, ok := decodeCheckRun(w, r)
	if !ok {
		return
	}
	if body.Name == nil || *body.Name == "" {
		ghValidation(w, "CheckRun", "name", "missing_field", "")
		return
	}
	if body.HeadSHA == nil || *body.HeadSHA == "" {
		ghValidation(w, "CheckRun", "head_sha", "missing_field", "")
		return
	}
	sha := s.resolveCommit(rp.dir, *body.HeadSHA)
	if sha == "" || !strings.EqualFold(sha, *body.HeadSHA) {
		ghValidation(w, "CheckRun", "head_sha", "invalid", "No commit found for SHA: "+*body.HeadSHA)
		return
	}
	cs := &commitStatus{repoID: rp.id, sha: sha, checkRun: true, author: p.name}
	if field := applyCheckRun(cs, body, s.now()); field != "" {
		ghValidation(w, "CheckRun", field, "invalid", "")
		return
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	out := ghCheckRunJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) ghCheckRunByID(w http.ResponseWriter, r *http.Request, rp *repo) *commitStatus {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var cs *commitStatus
	if err == nil {
		s.mu.Lock()
		cs = s.statusByIDLocked(rp.id, id)
		s.mu.Unlock()
	}
	if cs == nil || !cs.checkRun {
		writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
		return nil
	}
	return cs
}

func (s *Server) ghGetCheckRun(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	cs := s.ghCheckRunByID(w, r, rp)
	if cs == nil {
		return
	}
	s.mu.Lock()
	out := ghCheckRunJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghUpdateCheckRun(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	if !ghRequireApp(w, p) {
		return
	}
	cs := s.ghCheckRunByID(w, r, rp)
	if cs == nil {
		return
	}
	body, ok := decodeCheckRun(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	updated := *cs
	if field := applyCheckRun(&updated, body, s.now()); field != "" {
		s.mu.Unlock()
		ghValidation(w, "CheckRun", field, "invalid", "")
		return
	}
	updated.updatedAt = s.now()
	*cs = updated
	out := ghCheckRunJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghResolveRef(w http.ResponseWriter, rp *repo, ref string) (string, bool) {
	sha := s.resolveCommit(rp.dir, ref)
	if sha == "" {
		sha = s.branchSHA(rp.dir, ref)
	}
	if sha == "" {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+ref)
		return "", false
	}
	return sha, true
}

func (s *Server) ghListCheckRuns(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha, ok := s.ghResolveRef(w, rp, r.PathValue("ref"))
	if !ok {
		return
	}
	name := r.URL.Query().Get("check_name")
	base := requestBase(r)
	s.mu.Lock()
	runs := []obj{}
	for _, cs := range reverse(s.statusesLocked(rp.id, sha)) {
		if cs.checkRun && (name == "" || cs.name == name) {
			runs = append(runs, ghCheckRunJSON(cs, rp, base))
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"total_count": len(runs), "check_runs": runs})
}

// ---- commit statuses ----

func ghStatusJSON(cs *commitStatus, rp *repo, base string) obj {
	var target any
	if cs.targetURL != "" {
		target = cs.targetURL
	}
	return obj{
		"id":          cs.id,
		"node_id":     "SC_" + strconv.FormatInt(cs.id, 10),
		"url":         base + ghPrefix + "/repos/" + rp.fullName() + "/statuses/" + cs.sha,
		"state":       cs.state,
		"description": cs.description,
		"target_url":  target,
		"context":     cs.context,
		"created_at":  fmtTime(GitHub, cs.createdAt),
		"updated_at":  fmtTime(GitHub, cs.updatedAt),
		"creator":     ghUser(cs.author),
	}
}

func (s *Server) ghCreateStatus(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeProviderBody(w, r, GitHub, &body) {
		return
	}
	switch body.State {
	case "error", "failure", "pending", "success":
	default:
		ghValidation(w, "Status", "state", "invalid", "")
		return
	}
	shaParam := r.PathValue("sha")
	sha := s.resolveCommit(rp.dir, shaParam)
	if sha == "" {
		ghValidation(w, "Status", "sha", "invalid", "No commit found for SHA: "+shaParam)
		return
	}
	if body.Context == "" {
		body.Context = "default"
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: body.Context, state: body.State, description: body.Description,
		targetURL: body.TargetURL, author: p.name,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	out := ghStatusJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) ghListStatuses(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha, ok := s.ghResolveRef(w, rp, r.PathValue("ref"))
	if !ok {
		return
	}
	base := requestBase(r)
	pg := parsePage(r, "per_page", 30, 100)
	s.mu.Lock()
	var list []*commitStatus
	for _, cs := range reverse(s.statusesLocked(rp.id, sha)) {
		if !cs.checkRun {
			list = append(list, cs)
		}
	}
	out := make([]obj, 0, len(list))
	for _, cs := range pageSlice(list, pg) {
		out = append(out, ghStatusJSON(cs, rp, base))
	}
	s.mu.Unlock()
	setLinkHeader(w, r, pg, len(list))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCombinedStatus(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha, ok := s.ghResolveRef(w, rp, r.PathValue("ref"))
	if !ok {
		return
	}
	base := requestBase(r)
	s.mu.Lock()
	latest := map[string]*commitStatus{}
	var order []string
	for _, cs := range s.statusesLocked(rp.id, sha) {
		if cs.checkRun {
			continue
		}
		if _, seen := latest[cs.context]; !seen {
			order = append(order, cs.context)
		}
		if prev := latest[cs.context]; prev == nil || !cs.updatedAt.Before(prev.updatedAt) {
			latest[cs.context] = cs
		}
	}
	statuses := make([]obj, 0, len(order))
	state := "success"
	if len(order) == 0 {
		state = "pending"
	}
	anyFailure, anyPending := false, false
	for _, ctx := range order {
		cs := latest[ctx]
		statuses = append(statuses, ghStatusJSON(cs, rp, base))
		switch cs.state {
		case "error", "failure":
			anyFailure = true
		case "pending":
			anyPending = true
		}
	}
	switch {
	case anyFailure:
		state = "failure"
	case anyPending:
		state = "pending"
	}
	out := obj{
		"state":       state,
		"statuses":    statuses,
		"sha":         sha,
		"total_count": len(statuses),
		"repository":  githubRepoJSON(rp, base),
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}
