package scmserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Azure DevOps resource location IDs and area IDs (B-AZ1).
const (
	azLocPullRequests        = "9946fd70-0d40-406e-b686-b4744cbbcc37"
	azLocPullRequestsByID    = "01a46dea-7d46-4d40-bc84-319e7c260d99"
	azLocPullRequestsProject = "a5d28130-9cd2-40fa-9f08-902e7daa9efb"
	azLocCommitStatuses      = "428dd4fb-fda5-4722-af02-9313b80305da"
	azLocPRLabels            = "f22387e3-984e-4c52-9c6d-fbb8f14c812d"
	azLocRepositories        = "225f7195-f9c7-4d14-ab28-a83f7ff77e1f"
	azLocPRIterations        = "d43911ee-6958-46b0-a42b-8445b8a0d004"
	azLocPRStatuses          = "b5f6bb4f-8d1e-4d79-8d11-4c9172c99c35"
	azLocResourceAreas       = "e81700f7-3be2-46de-8624-2eb35882fcaa"
	azAreaGit                = "4e080c62-fa21-4fbc-8fef-2a10a2b38049"
	azAreaCore               = "79134c72-4a58-4b42-976c-04e7115f32bf"
)

var azStatusStates = []string{"notSet", "pending", "succeeded", "failed", "error", "notApplicable"}

type azRepoHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerAzure(mux *http.ServeMux) {
	mux.HandleFunc("OPTIONS /{org}/_apis", s.azOptions)
	mux.HandleFunc("OPTIONS /{org}/_apis/", s.azOptions)
	mux.HandleFunc("GET /{org}/_apis/ResourceAreas", s.azResourceAreas)
	mux.HandleFunc("GET /{org}/_apis/ResourceAreas/{area}", s.azResourceAreas)

	const repoBase = "/{org}/{project}/_apis/git/repositories/{repo}"
	mux.HandleFunc("GET "+repoBase, s.azRepo(s.azGetRepo))
	mux.HandleFunc("GET "+repoBase+"/pullRequests", s.azRepo(s.azListPRs))
	mux.HandleFunc("POST "+repoBase+"/pullRequests", s.azRepo(s.azCreatePR))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}", s.azRepo(s.azGetPR))
	mux.HandleFunc("PATCH "+repoBase+"/pullRequests/{id}", s.azRepo(s.azUpdatePR))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}/labels", s.azRepo(s.azListLabels))
	mux.HandleFunc("POST "+repoBase+"/pullRequests/{id}/labels", s.azRepo(s.azAddLabel))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}/labels/{label}", s.azRepo(s.azGetLabel))
	mux.HandleFunc("DELETE "+repoBase+"/pullRequests/{id}/labels/{label}", s.azRepo(s.azDeleteLabel))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}/iterations", s.azRepo(s.azIterations))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}/iterations/{iteration}", s.azRepo(s.azIterations))
	mux.HandleFunc("POST "+repoBase+"/pullRequests/{id}/statuses", s.azRepo(s.azCreatePRStatus))
	mux.HandleFunc("GET "+repoBase+"/pullRequests/{id}/statuses", s.azRepo(s.azListPRStatuses))
	mux.HandleFunc("POST "+repoBase+"/commits/{sha}/statuses", s.azRepo(s.azCreateCommitStatus))
	mux.HandleFunc("GET "+repoBase+"/commits/{sha}/statuses", s.azRepo(s.azListCommitStatuses))
	mux.HandleFunc("GET /{org}/{project}/_apis/git/pullRequests/{id}", s.rest(AzureDevOps, s.azGetPRByProject))
	mux.HandleFunc("GET /{org}/{project}/_apis/git/pullRequests", s.rest(AzureDevOps, s.azListPRsByProject))
}

// ---- discovery ----

func azLocation(id, resource, template string, resourceVersion int) map[string]any {
	return map[string]any{
		"id":              id,
		"area":            "git",
		"resourceName":    resource,
		"routeTemplate":   template,
		"minVersion":      "1.0",
		"maxVersion":      "7.1",
		"releasedVersion": "7.1",
		"resourceVersion": resourceVersion,
	}
}

func (s *Server) azOptions(w http.ResponseWriter, _ *http.Request) {
	const repo = "{project}/_apis/git/repositories/{repositoryId}"
	const pr = repo + "/pullRequests/{pullRequestId}"
	locs := []any{
		azLocation(azLocPullRequests, "pullRequests", repo+"/pullRequests/{pullRequestId}", 1),
		azLocation(azLocPullRequestsByID, "pullRequests", "{project}/_apis/git/pullRequests/{pullRequestId}", 1),
		azLocation(azLocPullRequestsProject, "pullRequests", "{project}/_apis/git/pullRequests", 1),
		azLocation(azLocCommitStatuses, "statuses", repo+"/commits/{commitId}/statuses", 1),
		azLocation(azLocPRLabels, "labels", pr+"/labels/{labelIdOrName}", 1),
		azLocation(azLocRepositories, "repositories", "{project}/_apis/git/repositories/{repositoryId}", 1),
		azLocation(azLocPRIterations, "iterations", pr+"/iterations/{iterationId}", 2),
		azLocation(azLocPRStatuses, "statuses", pr+"/statuses/{statusId}", 1),
		azLocation(azLocResourceAreas, "ResourceAreas", "_apis/{resource}/{areaId}", 1),
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(locs), "value": locs})
}

func (s *Server) azResourceAreas(w http.ResponseWriter, r *http.Request) {
	loc := baseURL(r) + "/" + r.PathValue("org") + "/"
	areas := []map[string]any{
		{"id": azAreaGit, "name": "git", "locationUrl": loc},
		{"id": azAreaCore, "name": "core", "locationUrl": loc},
	}
	if want := r.PathValue("area"); want != "" {
		for _, a := range areas {
			if strings.EqualFold(a["id"].(string), want) || strings.EqualFold(a["name"].(string), want) {
				writeJSON(w, http.StatusOK, a)
				return
			}
		}
		writeAzureError(w, http.StatusNotFound, fmt.Sprintf("The resource area %s was not found.", want), "ResourceAreaNotFoundException")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(areas), "value": areas})
}

// ---- helpers ----

func azCollection[T any](items []T) map[string]any {
	if items == nil {
		items = []T{}
	}
	return map[string]any{"count": len(items), "value": items}
}

func (s *Server) azFindRepo(org, project, repoParam string) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rp := range s.repos {
		if rp.provider != AzureDevOps || !strings.EqualFold(rp.owner, org) || !strings.EqualFold(rp.project, project) {
			continue
		}
		if strings.EqualFold(rp.name, repoParam) || strings.EqualFold(rp.uuid, repoParam) {
			return rp
		}
	}
	return nil
}

func (s *Server) azRepo(h azRepoHandler) http.HandlerFunc {
	return s.rest(AzureDevOps, func(w http.ResponseWriter, r *http.Request, pr principal) {
		repoParam := r.PathValue("repo")
		rp := s.azFindRepo(r.PathValue("org"), r.PathValue("project"), repoParam)
		if rp == nil {
			writeAzureError(w, http.StatusNotFound, fmt.Sprintf(
				"TF401019: The Git repository with name or identifier %s does not exist or you do not have permissions for the operation you are attempting.",
				repoParam), "GitRepositoryNotFoundException")
			return
		}
		h(w, r, pr, rp)
	})
}

func azPRNotFound(w http.ResponseWriter, id string) {
	writeAzureError(w, http.StatusNotFound,
		fmt.Sprintf("TF401180: The requested pull request was not found. Pull request ID: %s.", id),
		"GitPullRequestNotFoundException")
}

func (s *Server) azPR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	idParam := r.PathValue("id")
	n, err := strconv.Atoi(idParam)
	if err == nil {
		if id, ok := s.prIDByNumber(rp, n); ok {
			return id, true
		}
	}
	azPRNotFound(w, idParam)
	return 0, false
}

func azIterationNotFound(w http.ResponseWriter, id string) {
	writeAzureError(w, http.StatusNotFound,
		fmt.Sprintf("TF401181: The pull request iteration %s was not found.", id), "GitPullRequestIterationNotFoundException")
}

func azRepoAPIURL(base string, rp *repo) string {
	return fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s", base, rp.owner, rp.project, rp.uuid)
}

// azureRepoAPIURL is the API URL of rp (used in webhooks).
func azureRepoAPIURL(base string, rp *repo) string { return azRepoAPIURL(base, rp) }

func azProjectJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"id":    rp.projectUUID,
		"name":  rp.project,
		"state": "wellFormed",
		"url":   fmt.Sprintf("%s/%s/_apis/projects/%s", base, rp.owner, rp.projectUUID),
	}
}

func azureRepoJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"id":            rp.uuid,
		"name":          rp.name,
		"url":           azRepoAPIURL(base, rp),
		"project":       azProjectJSON(base, rp),
		"defaultBranch": "refs/heads/" + rp.defaultBranch,
		"remoteUrl":     cloneURL(base, rp),
		"webUrl":        cloneURL(base, rp),
		"size":          0,
	}
}

func azLabelID(id int64) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", id) }

func azLabelJSON(base string, rp *repo, l repoLabel) map[string]any {
	return map[string]any{
		"id":     azLabelID(l.id),
		"name":   l.name,
		"active": true,
		"url":    fmt.Sprintf("%s/%s/%s/_apis/git/tags/%s", base, rp.owner, rp.project, azLabelID(l.id)),
	}
}

func azIdentity(name string) map[string]any {
	return map[string]any{
		"displayName": name,
		"uniqueName":  name,
		"id":          fmt.Sprintf("00000000-0000-4000-9000-%012d", stableUserID(name)),
	}
}

func azMergeStatus(v prView) string {
	pr := v.pr
	if pr.completionFailure != "" {
		switch {
		case strings.HasPrefix(pr.completionFailure, "rejectedByPolicy"):
			return "rejectedByPolicy"
		case pr.conflicts:
			return "conflicts"
		default:
			return "failure"
		}
	}
	switch {
	case pr.state == stateMerged:
		return "succeeded"
	case pr.completion != nil || !v.known:
		return "queued"
	case pr.conflicts:
		return "conflicts"
	default:
		return "succeeded"
	}
}

// azurePRJSON renders a pull request (B-AZ3).
func azurePRJSON(base string, v prView, withLabels bool) map[string]any {
	pr, rp := v.pr, v.rp
	status := "active"
	switch pr.state {
	case stateClosed:
		status = "abandoned"
	case stateMerged:
		status = "completed"
	}
	m := map[string]any{
		"pullRequestId":         pr.number,
		"codeReviewId":          pr.number,
		"status":                status,
		"title":                 pr.title,
		"description":           pr.body,
		"sourceRefName":         "refs/heads/" + pr.source,
		"targetRefName":         "refs/heads/" + pr.target,
		"createdBy":             azIdentity(pr.author),
		"creationDate":          timeOrNil(pr.createdAt, layoutAzure),
		"repository":            azureRepoJSON(base, rp),
		"url":                   azRepoAPIURL(base, rp) + "/pullRequests/" + strconv.Itoa(pr.number),
		"lastMergeSourceCommit": map[string]any{"commitId": pr.headSHA},
		"lastMergeTargetCommit": map[string]any{"commitId": pr.baseSHA},
		"mergeStatus":           azMergeStatus(v),
		"isDraft":               false,
		"supportsIterations":    true,
		"mergeId":               fmt.Sprintf("00000000-0000-4000-a000-%012d", pr.id),
	}
	if pr.state != stateOpen {
		m["closedDate"] = timePtrOrNil(pr.closedAt, layoutAzure)
	}
	switch {
	case pr.state == stateMerged:
		m["lastMergeCommit"] = map[string]any{"commitId": pr.mergeCommitSHA}
	case v.known && pr.previewMergeSHA != "":
		m["lastMergeCommit"] = map[string]any{"commitId": pr.previewMergeSHA}
	}
	if pr.completionFailure != "" {
		m["mergeFailureMessage"] = pr.completionFailure
		m["mergeFailureType"] = "unknown"
	}
	if c := pr.completion; c != nil {
		m["completionQueueTime"] = timeOrNil(c.requested, layoutAzure)
		strategy := c.strategy
		if strategy == "" {
			strategy = "noFastForward"
		}
		m["completionOptions"] = map[string]any{
			"mergeStrategy":      strategy,
			"mergeCommitMessage": c.message,
			"deleteSourceBranch": c.deleteSource,
		}
		m["autoCompleteSetBy"] = azIdentity(c.author)
	}
	if withLabels {
		labels := []any{}
		for _, l := range v.labels {
			labels = append(labels, azLabelJSON(base, rp, l))
		}
		m["labels"] = labels
	}
	return m
}

func (s *Server) azWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		azPRNotFound(w, "")
		return
	}
	writeJSON(w, status, azurePRJSON(baseURL(r), v, true))
}

// ---- repositories and pull requests ----

func (s *Server) azGetRepo(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, azureRepoJSON(baseURL(r), rp))
}

// azFilterPRs filters and pages PRs for list endpoints (newest first).
func (s *Server) azListViews(r *http.Request, repos []*repo) []prView {
	q := r.URL.Query()
	status := q.Get("searchCriteria.status")
	src, tgt := q.Get("searchCriteria.sourceRefName"), q.Get("searchCriteria.targetRefName")
	s.mu.Lock()
	defer s.mu.Unlock()
	var views []prView
	for _, rp := range repos {
		for _, pr := range s.listVisibleLocked(rp) {
			switch strings.ToLower(status) {
			case "", "active", "notset":
				if pr.state != stateOpen {
					continue
				}
			case "abandoned":
				if pr.state != stateClosed {
					continue
				}
			case "completed":
				if pr.state != stateMerged {
					continue
				}
			case "all":
			default:
				continue
			}
			if src != "" && !strings.EqualFold("refs/heads/"+pr.source, src) {
				continue
			}
			if tgt != "" && !strings.EqualFold("refs/heads/"+pr.target, tgt) {
				continue
			}
			views = append(views, s.viewLocked(rp, pr))
		}
	}
	sort.SliceStable(views, func(i, j int) bool { return views[i].pr.id > views[j].pr.id })
	skip := queryInt(r, "$skip", 0)
	top := queryInt(r, "$top", 101)
	if skip < 0 {
		skip = 0
	}
	if skip > len(views) {
		skip = len(views)
	}
	views = views[skip:]
	if top >= 0 && top < len(views) {
		views = views[:top]
	}
	return views
}

func (s *Server) azListPRs(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	out := []any{}
	for _, v := range s.azListViews(r, []*repo{rp}) {
		out = append(out, azurePRJSON(baseURL(r), v, false))
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}

func (s *Server) azProjectRepos(org, project string) []*repo {
	var out []*repo
	for _, rp := range s.sortedRepos() {
		if rp.provider == AzureDevOps && strings.EqualFold(rp.owner, org) && strings.EqualFold(rp.project, project) {
			out = append(out, rp)
		}
	}
	return out
}

func (s *Server) azListPRsByProject(w http.ResponseWriter, r *http.Request, _ principal) {
	out := []any{}
	for _, v := range s.azListViews(r, s.azProjectRepos(r.PathValue("org"), r.PathValue("project"))) {
		out = append(out, azurePRJSON(baseURL(r), v, false))
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}

func (s *Server) azGetPRByProject(w http.ResponseWriter, r *http.Request, _ principal) {
	idParam := r.PathValue("id")
	n, err := strconv.Atoi(idParam)
	if err == nil {
		for _, rp := range s.azProjectRepos(r.PathValue("org"), r.PathValue("project")) {
			if id, ok := s.prIDByNumber(rp, n); ok {
				s.azWritePR(w, r, rp, id, http.StatusOK)
				return
			}
		}
	}
	azPRNotFound(w, idParam)
}

func (s *Server) azGetPR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	s.azWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) azCreatePR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		SourceRefName string `json:"sourceRefName"`
		TargetRefName string `json:"targetRefName"`
		Title         string `json:"title"`
		Description   string `json:"description"`
		Labels        []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if !decodeBody(w, r, AzureDevOps, &body) {
		return
	}
	src := strings.TrimPrefix(body.SourceRefName, "refs/heads/")
	tgt := strings.TrimPrefix(body.TargetRefName, "refs/heads/")
	ctx := r.Context()
	_, ok1 := branchSHA(ctx, rp.dir, src)
	_, ok2 := branchSHA(ctx, rp.dir, tgt)
	if src == "" || tgt == "" || !ok1 || !ok2 {
		writeAzureError(w, http.StatusBadRequest,
			"TF401398: The pull request cannot be activated because the source and/or the target branch no longer exists, or the requested refs are not branches",
			"InvalidArgumentValueException")
		return
	}
	if src == tgt {
		writeAzureError(w, http.StatusBadRequest, "TF401196: The source and target refs are the same.", "InvalidArgumentValueException")
		return
	}
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, src, tgt); existing != nil {
		n := existing.number
		s.mu.Unlock()
		writeAzureError(w, http.StatusConflict, fmt.Sprintf(
			"TF401179: An active pull request for the source and target branch already exists. Pull request ID: %d.", n),
			"GitPullRequestExistsException")
		return
	}
	var labels []string
	for _, l := range body.Labels {
		if l.Name == "" {
			continue
		}
		lbl := s.ensureLabelLocked(rp, l.Name, "")
		if !slices.Contains(labels, lbl.name) {
			labels = append(labels, lbl.name)
		}
	}
	s.mu.Unlock()
	id := s.createPR(ctx, rp, createPROptions{
		title: body.Title, body: body.Description, source: src, target: tgt, author: pr.name, labels: labels,
	})
	s.azWritePR(w, r, rp, id, http.StatusCreated)
}

// azUpdatePR implements B-AZ5.
func (s *Server) azUpdatePR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Status                *string `json:"status"`
		Title                 *string `json:"title"`
		Description           *string `json:"description"`
		LastMergeSourceCommit *struct {
			CommitID string `json:"commitId"`
		} `json:"lastMergeSourceCommit"`
		CompletionOptions *struct {
			MergeStrategy      string `json:"mergeStrategy"`
			MergeCommitMessage string `json:"mergeCommitMessage"`
			DeleteSourceBranch bool   `json:"deleteSourceBranch"`
		} `json:"completionOptions"`
	}
	if !decodeBody(w, r, AzureDevOps, &body) {
		return
	}
	ctx := r.Context()
	status := ""
	if body.Status != nil {
		status = *body.Status
	}
	switch status {
	case "", "abandoned", "active", "completed":
	default:
		writeAzureError(w, http.StatusBadRequest, "Invalid pull request status: "+status, "InvalidArgumentValueException")
		return
	}

	s.mu.Lock()
	p, ok := s.prs[id]
	if !ok {
		s.mu.Unlock()
		azPRNotFound(w, r.PathValue("id"))
		return
	}
	state := p.state
	head := p.headSHA
	s.mu.Unlock()

	// Validate the status transition before changing anything.
	switch status {
	case "abandoned":
		if state == stateMerged {
			writeAzureError(w, http.StatusBadRequest,
				"TF401171: The pull request cannot be abandoned because it has already been completed.", "InvalidArgumentValueException")
			return
		}
	case "active":
		if state == stateMerged {
			writeAzureError(w, http.StatusBadRequest,
				"TF401171: The pull request cannot be reactivated because it has already been completed.", "InvalidArgumentValueException")
			return
		}
	case "completed":
		if state != stateOpen {
			writeAzureError(w, http.StatusBadRequest,
				"TF401181: The pull request cannot be completed because it is not active.", "InvalidArgumentValueException")
			return
		}
		if body.LastMergeSourceCommit == nil || body.LastMergeSourceCommit.CommitID == "" {
			writeAzureError(w, http.StatusBadRequest,
				"The lastMergeSourceCommit is required to complete a pull request.", "InvalidArgumentValueException")
			return
		}
		if !strings.EqualFold(body.LastMergeSourceCommit.CommitID, head) {
			writeAzureError(w, http.StatusConflict, fmt.Sprintf(
				"The pull request could not be completed because the source branch has been updated. The last merge source commit is %s.", head),
				"GitPullRequestStaleException")
			return
		}
		strategy := "noFastForward"
		if body.CompletionOptions != nil && body.CompletionOptions.MergeStrategy != "" {
			strategy = body.CompletionOptions.MergeStrategy
		}
		switch strategy {
		case "noFastForward", "squash":
		case "rebase", "rebaseMerge":
			writeAzureError(w, http.StatusBadRequest,
				fmt.Sprintf("The merge strategy %s is not supported.", strategy), "InvalidArgumentValueException")
			return
		default:
			writeAzureError(w, http.StatusBadRequest,
				fmt.Sprintf("Invalid merge strategy: %s", strategy), "InvalidArgumentValueException")
			return
		}
	}

	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		changed := false
		if body.Title != nil && *body.Title != p.title {
			p.title = *body.Title
			changed = true
		}
		if body.Description != nil && *body.Description != p.body {
			p.body = *body.Description
			changed = true
		}
		if changed {
			p.updatedAt = s.now()
		}
	}
	s.mu.Unlock()

	switch status {
	case "abandoned":
		if state == stateOpen {
			_ = s.closePR(ctx, rp, id)
		}
	case "active":
		if state == stateClosed {
			_ = s.reopenPR(ctx, rp, id)
		}
	case "completed":
		s.mu.Lock()
		p, ok := s.prs[id]
		if !ok || !p.isOpen() {
			s.mu.Unlock()
			writeAzureError(w, http.StatusBadRequest,
				"TF401181: The pull request cannot be completed because it is not active.", "InvalidArgumentValueException")
			return
		}
		b := s.behaviorLocked(AzureDevOps)
		if !b.AzureAsyncCompletionFailures {
			if p.mergeabilityKnown(s.now()) && p.conflicts {
				s.mu.Unlock()
				writeAzureError(w, http.StatusBadRequest,
					"The pull request cannot be completed because it has merge conflicts.", "InvalidArgumentValueException")
				return
			}
			if missing := s.missingRequiredLocked(rp, p); len(missing) > 0 {
				s.mu.Unlock()
				parts := make([]string, len(missing))
				for i, m := range missing {
					parts[i] = "status " + m
				}
				writeAzureError(w, http.StatusBadRequest, fmt.Sprintf(
					"The pull request cannot be completed because the following required policies are not met: %s.",
					strings.Join(parts, ", ")), "InvalidArgumentValueException")
				return
			}
		}
		now := s.now()
		c := &completion{
			requested:    now,
			due:          now.Add(b.CompletionDelay.Duration),
			author:       pr.name,
			strategy:     "noFastForward",
			expectedHead: body.LastMergeSourceCommit.CommitID,
		}
		if o := body.CompletionOptions; o != nil {
			if o.MergeStrategy != "" {
				c.strategy = o.MergeStrategy
			}
			c.message = o.MergeCommitMessage
			c.deleteSource = o.DeleteSourceBranch
		}
		p.completion = c
		requested := now
		p.completionRequestedAt = &requested
		p.completionFailure = ""
		p.updatedAt = now
		s.mu.Unlock()
	}
	s.azWritePR(w, r, rp, id, http.StatusOK)
}

// landCompletion lands a queued Azure DevOps completion (B-AZ9).
func (s *Server) landCompletion(ctx context.Context, rp *repo, prID int64) {
	s.mu.Lock()
	p, ok := s.prs[prID]
	if !ok || !p.isOpen() || p.completion == nil {
		s.mu.Unlock()
		return
	}
	c := *p.completion
	missing := s.missingRequiredLocked(rp, p)
	s.mu.Unlock()

	fail := func(msg string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if p, ok := s.prs[prID]; ok && p.isOpen() && p.completion != nil && p.completion.requested.Equal(c.requested) {
			p.completionFailure = msg
			p.completion = nil
			p.updatedAt = s.now()
		}
	}
	if len(missing) > 0 {
		fail(fmt.Sprintf("rejectedByPolicy: required statuses %s have not succeeded", strings.Join(missing, ", ")))
		return
	}
	_, err := s.landMerge(ctx, rp, prID, mergeOptions{
		author: c.author, message: c.message, expectedHead: c.expectedHead, squash: c.strategy == "squash",
	})
	switch {
	case err == nil:
	case errors.Is(err, errMergeConflict):
		fail("The pull request cannot be completed because it has merge conflicts.")
	case errors.Is(err, errHeadMismatch):
		fail("The source branch was updated after completion was requested.")
	case errors.Is(err, errNotOpen):
	default:
		fail(err.Error())
	}
}

// ---- labels (B-AZ7) ----

func (s *Server) azListLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	v, _ := s.view(rp, id)
	out := []any{}
	for _, l := range v.labels {
		out = append(out, azLabelJSON(baseURL(r), rp, l))
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}

func (s *Server) azAddLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !decodeBody(w, r, AzureDevOps, &body) {
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeAzureError(w, http.StatusBadRequest, "The label name cannot be empty.", "InvalidArgumentValueException")
		return
	}
	s.mu.Lock()
	l := s.ensureLabelLocked(rp, body.Name, "")
	if p, ok := s.prs[id]; ok && !slices.Contains(p.labels, l.name) {
		p.labels = append(p.labels, l.name)
		p.updatedAt = s.now()
	}
	lc := *l
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, azLabelJSON(baseURL(r), rp, lc))
}

// azPRLabel finds the label of PR id by name or ID.
func (s *Server) azPRLabelLocked(rp *repo, p *pullRequest, key string) (int, *repoLabel) {
	for i, name := range p.labels {
		l := findLabelLocked(rp, name)
		if strings.EqualFold(name, key) || (l != nil && strings.EqualFold(azLabelID(l.id), key)) {
			if l == nil {
				l = &repoLabel{name: name}
			}
			return i, l
		}
	}
	return -1, nil
}

func (s *Server) azGetLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	key := r.PathValue("label")
	s.mu.Lock()
	idx, l := -1, (*repoLabel)(nil)
	if p, ok := s.prs[id]; ok {
		idx, l = s.azPRLabelLocked(rp, p, key)
	}
	var lc repoLabel
	if l != nil {
		lc = *l
	}
	s.mu.Unlock()
	if idx < 0 {
		writeAzureError(w, http.StatusNotFound, fmt.Sprintf("The label %s was not found on the pull request.", key), "WebApiTagNotFoundException")
		return
	}
	writeJSON(w, http.StatusOK, azLabelJSON(baseURL(r), rp, lc))
}

func (s *Server) azDeleteLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	key := r.PathValue("label")
	s.mu.Lock()
	idx := -1
	if p, ok := s.prs[id]; ok {
		idx, _ = s.azPRLabelLocked(rp, p, key)
		if idx >= 0 {
			p.labels = slices.Delete(p.labels, idx, idx+1)
			p.updatedAt = s.now()
		}
	}
	s.mu.Unlock()
	if idx < 0 {
		writeAzureError(w, http.StatusNotFound, fmt.Sprintf("The label %s was not found on the pull request.", key), "WebApiTagNotFoundException")
		return
	}
	writeEmpty(w, http.StatusNoContent)
}

// ---- iterations ----

func azIterationJSON(it iteration) map[string]any {
	return map[string]any{
		"id":              it.id,
		"sourceRefCommit": map[string]any{"commitId": it.source},
		"targetRefCommit": map[string]any{"commitId": it.target},
		"commonRefCommit": map[string]any{"commitId": it.target},
		"reason":          it.reason,
		"createdDate":     timeOrNil(it.created, layoutAzure),
		"updatedDate":     timeOrNil(it.created, layoutAzure),
		"hasMoreCommits":  false,
	}
}

func (s *Server) azIterations(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	snap := s.prSnapshot(id)
	if snap == nil {
		azPRNotFound(w, r.PathValue("id"))
		return
	}
	if itParam := r.PathValue("iteration"); itParam != "" {
		n, err := strconv.Atoi(itParam)
		if err != nil || n < 1 || n > len(snap.iterations) {
			azIterationNotFound(w, itParam)
			return
		}
		writeJSON(w, http.StatusOK, azIterationJSON(snap.iterations[n-1]))
		return
	}
	out := []any{}
	for _, it := range snap.iterations {
		out = append(out, azIterationJSON(it))
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}

// ---- statuses ----

type azStatusBody struct {
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     *struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
	IterationID int `json:"iterationId"`
}

func azPRStatusJSON(st prStatus) map[string]any {
	m := map[string]any{
		"id":           st.id,
		"state":        st.state,
		"description":  st.description,
		"context":      map[string]any{"name": st.context, "genre": st.genre},
		"targetUrl":    st.targetURL,
		"creationDate": timeOrNil(st.created, layoutAzure),
		"updatedDate":  timeOrNil(st.created, layoutAzure),
	}
	if st.iterationID > 0 {
		m["iterationId"] = st.iterationID
	}
	return m
}

func (s *Server) azCreatePRStatus(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	var body azStatusBody
	if !decodeBody(w, r, AzureDevOps, &body) {
		return
	}
	if !slices.Contains(azStatusStates, body.State) {
		writeAzureError(w, http.StatusBadRequest, "Invalid status state: "+body.State, "InvalidArgumentValueException")
		return
	}
	if body.Context == nil || body.Context.Name == "" {
		writeAzureError(w, http.StatusBadRequest, "The status context name cannot be empty.", "InvalidArgumentValueException")
		return
	}
	s.mu.Lock()
	p, ok := s.prs[id]
	if !ok {
		s.mu.Unlock()
		azPRNotFound(w, r.PathValue("id"))
		return
	}
	if body.IterationID != 0 && (body.IterationID < 1 || body.IterationID > len(p.iterations)) {
		s.mu.Unlock()
		azIterationNotFound(w, strconv.Itoa(body.IterationID))
		return
	}
	st := prStatus{
		id:          s.newIDLocked(),
		created:     s.now(),
		context:     body.Context.Name,
		genre:       body.Context.Genre,
		state:       body.State,
		description: body.Description,
		targetURL:   body.TargetURL,
		iterationID: body.IterationID,
	}
	p.prStatuses = append(p.prStatuses, st)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, azPRStatusJSON(st))
}

func (s *Server) azListPRStatuses(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.azPR(w, r, rp)
	if !ok {
		return
	}
	snap := s.prSnapshot(id)
	out := []any{}
	if snap != nil {
		for _, st := range snap.prStatuses {
			out = append(out, azPRStatusJSON(st))
		}
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}

func azCommitStatusJSON(cs commitStatus) map[string]any {
	return map[string]any{
		"id":           cs.id,
		"state":        cs.state,
		"description":  cs.description,
		"context":      map[string]any{"name": cs.context, "genre": cs.genre},
		"targetUrl":    cs.targetURL,
		"creationDate": timeOrNil(cs.createdAt, layoutAzure),
		"updatedDate":  timeOrNil(cs.updatedAt, layoutAzure),
		"createdBy":    azIdentity(cs.name),
	}
}

func (s *Server) azCreateCommitStatus(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body azStatusBody
	if !decodeBody(w, r, AzureDevOps, &body) {
		return
	}
	if !slices.Contains(azStatusStates, body.State) {
		writeAzureError(w, http.StatusBadRequest, "Invalid status state: "+body.State, "InvalidArgumentValueException")
		return
	}
	if body.Context == nil || body.Context.Name == "" {
		writeAzureError(w, http.StatusBadRequest, "The status context name cannot be empty.", "InvalidArgumentValueException")
		return
	}
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		writeAzureError(w, http.StatusNotFound, fmt.Sprintf("TF401175: The commit %s does not exist.", shaParam), "GitCommitNotFoundException")
		return
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: body.Context.Name, genre: body.Context.Genre, state: body.State,
		description: body.Description, targetURL: body.TargetURL, name: pr.name,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, azCommitStatusJSON(c))
}

func (s *Server) azListCommitStatuses(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		writeAzureError(w, http.StatusNotFound, fmt.Sprintf("TF401175: The commit %s does not exist.", shaParam), "GitCommitNotFoundException")
		return
	}
	s.mu.Lock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		list = append(list, *cs)
	}
	s.mu.Unlock()
	slices.Reverse(list)
	out := []any{}
	for _, cs := range list {
		out = append(out, azCommitStatusJSON(cs))
	}
	writeJSON(w, http.StatusOK, azCollection(out))
}
