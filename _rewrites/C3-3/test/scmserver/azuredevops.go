package scmserver

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Azure DevOps resource location IDs (B-AZ1).
const (
	azLocPullRequestsRepo    = "9946fd70-0d40-406e-b686-b4744cbbcc37"
	azLocPullRequestByID     = "01a46dea-7d46-4d40-bc84-319e7c260d99"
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

// azLocations is the location list served by the OPTIONS discovery endpoint.
var azLocations = []struct {
	id, area, resource, template string
	resourceVersion              int
}{
	{azLocPullRequestsRepo, "git", "pullRequests", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}", 1},
	{azLocPullRequestByID, "git", "pullRequests", "{project}/_apis/git/pullRequests/{pullRequestId}", 1},
	{azLocPullRequestsProject, "git", "pullRequests", "{project}/_apis/git/pullrequests", 1},
	{azLocCommitStatuses, "git", "statuses", "{project}/_apis/git/repositories/{repositoryId}/commits/{commitId}/statuses", 1},
	{azLocPRLabels, "git", "pullRequestLabels", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/labels/{labelIdOrName}", 1},
	{azLocRepositories, "git", "repositories", "{project}/_apis/git/repositories/{repositoryId}", 1},
	{azLocPRIterations, "git", "pullRequestIterations", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/iterations/{iterationId}", 2},
	{azLocPRStatuses, "git", "pullRequestStatuses", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/statuses/{statusId}", 1},
	{azLocResourceAreas, "Location", "ResourceAreas", "_apis/{resource}/{areaId}", 1},
}

// registerAzure registers the Azure DevOps REST routes (B-AZ).
func (s *Server) registerAzure(mux *http.ServeMux) {
	p := AzureDevOps
	s.handle(mux, p, "OPTIONS /{org}/_apis", s.azOptions)
	s.handle(mux, p, "OPTIONS /{org}/_apis/{$}", s.azOptions)
	s.handle(mux, p, "GET /{org}/_apis/ResourceAreas", s.azResourceAreas)
	s.handle(mux, p, "GET /{org}/_apis/ResourceAreas/{areaId}", s.azResourceAreas)

	repoBase := "/{org}/{project}/_apis/git/repositories/{repo}"
	s.handle(mux, p, "GET "+repoBase, s.azRepoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		writeJSON(w, http.StatusOK, azureRepoJSON(rp, requestBase(r)))
	}))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests", s.azRepoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		s.azListPRs(w, r, []*repo{rp})
	}))
	s.handle(mux, p, "GET /{org}/{project}/_apis/git/pullrequests", s.azListProjectPRs)
	s.handle(mux, p, "GET /{org}/{project}/_apis/git/pullRequests", s.azListProjectPRs)
	s.handle(mux, p, "POST "+repoBase+"/pullRequests", s.azRepoHandler(s.azCreatePR))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests/{id}", s.azPRHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
		s.azWritePR(w, r, http.StatusOK, pr)
	}))
	s.handle(mux, p, "GET /{org}/{project}/_apis/git/pullRequests/{id}", s.azProjectPR)
	s.handle(mux, p, "GET /{org}/{project}/_apis/git/pullrequests/{id}", s.azProjectPR)
	s.handle(mux, p, "PATCH "+repoBase+"/pullRequests/{id}", s.azPRHandler(s.azUpdatePR))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests/{id}/labels", s.azPRHandler(s.azListLabels))
	s.handle(mux, p, "POST "+repoBase+"/pullRequests/{id}/labels", s.azPRHandler(s.azAddLabel))
	s.handle(mux, p, "DELETE "+repoBase+"/pullRequests/{id}/labels/{label}", s.azPRHandler(s.azRemoveLabel))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests/{id}/iterations", s.azPRHandler(s.azIterations))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests/{id}/iterations/{iteration}", s.azPRHandler(s.azIterations))
	s.handle(mux, p, "POST "+repoBase+"/pullRequests/{id}/statuses", s.azPRHandler(s.azCreatePRStatus))
	s.handle(mux, p, "GET "+repoBase+"/pullRequests/{id}/statuses", s.azPRHandler(s.azListPRStatuses))
	s.handle(mux, p, "POST "+repoBase+"/commits/{sha}/statuses", s.azRepoHandler(s.azCreateCommitStatus))
	s.handle(mux, p, "GET "+repoBase+"/commits/{sha}/statuses", s.azRepoHandler(s.azListCommitStatuses))
}

func azRepoNotFound(w http.ResponseWriter, name string) {
	writeAzureError(w, http.StatusNotFound,
		"TF401019: The Git repository with name or identifier "+name+
			" does not exist or you do not have permissions for the operation you are attempting.",
		"GitRepositoryNotFoundException")
}

func azPRNotFound(w http.ResponseWriter, id string) {
	writeAzureError(w, http.StatusNotFound,
		"TF401180: The requested pull request was not found. Pull request ID: "+id+".", "GitPullRequestNotFoundException")
}

// azFindRepo finds an Azure repository by name or UUID (case-insensitive).
func (s *Server) azFindRepo(org, project, nameOrID string) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.findRepoLocked(AzureDevOps, org, project, nameOrID); r != nil {
		return r
	}
	for _, r := range s.repos {
		if r.provider == AzureDevOps && strings.EqualFold(r.owner, org) && strings.EqualFold(r.uuid, nameOrID) &&
			(strings.EqualFold(r.project, project) || strings.EqualFold(r.projectUUID, project)) {
			return r
		}
	}
	return nil
}

func (s *Server) azRepoHandler(h func(http.ResponseWriter, *http.Request, *principal, *repo)) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		name := r.PathValue("repo")
		rp := s.azFindRepo(r.PathValue("org"), r.PathValue("project"), name)
		if rp == nil {
			azRepoNotFound(w, name)
			return
		}
		h(w, r, pr, rp)
	}
}

func (s *Server) azPRHandler(h func(http.ResponseWriter, *http.Request, *principal, *pullRequest)) authedHandler {
	return s.azRepoHandler(func(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
		id := r.PathValue("id")
		n, err := strconv.Atoi(id)
		var pr *pullRequest
		if err == nil {
			s.mu.Lock()
			pr = s.prByNumberLocked(rp, n)
			s.mu.Unlock()
		}
		if pr == nil {
			azPRNotFound(w, id)
			return
		}
		h(w, r, p, pr)
	})
}

// azProjectRepos returns the repositories of an organization's project.
func (s *Server) azProjectRepos(org, project string) []*repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*repo
	for _, r := range s.reposSortedLocked() {
		if r.provider == AzureDevOps && strings.EqualFold(r.owner, org) &&
			(strings.EqualFold(r.project, project) || strings.EqualFold(r.projectUUID, project)) {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) azProjectPR(w http.ResponseWriter, r *http.Request, _ *principal) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(id)
	if err == nil {
		repos := s.azProjectRepos(r.PathValue("org"), r.PathValue("project"))
		s.mu.Lock()
		for _, rp := range repos {
			if pr := s.prByNumberLocked(rp, n); pr != nil {
				out := s.azurePRLocked(pr, requestBase(r), true)
				s.mu.Unlock()
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
		s.mu.Unlock()
	}
	azPRNotFound(w, id)
}

// ---- discovery ----

func (s *Server) azOptions(w http.ResponseWriter, _ *http.Request, _ *principal) {
	value := make([]obj, 0, len(azLocations))
	for _, l := range azLocations {
		value = append(value, obj{
			"id":              l.id,
			"area":            l.area,
			"resourceName":    l.resource,
			"routeTemplate":   l.template,
			"minVersion":      "1.0",
			"maxVersion":      "7.1",
			"releasedVersion": "7.1",
			"resourceVersion": l.resourceVersion,
		})
	}
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}

func (s *Server) azResourceAreas(w http.ResponseWriter, r *http.Request, _ *principal) {
	locationURL := requestBase(r) + "/" + r.PathValue("org") + "/"
	areas := []obj{
		{"id": azAreaGit, "name": "git", "locationUrl": locationURL},
		{"id": azAreaCore, "name": "core", "locationUrl": locationURL},
	}
	if id := r.PathValue("areaId"); id != "" {
		for _, a := range areas {
			if strings.EqualFold(a["id"].(string), id) || strings.EqualFold(a["name"].(string), id) {
				writeJSON(w, http.StatusOK, a)
				return
			}
		}
		writeAzureError(w, http.StatusNotFound, "The resource area "+id+" was not found.", "")
		return
	}
	writeJSON(w, http.StatusOK, obj{"count": len(areas), "value": areas})
}

// ---- JSON ----

// azureIdentity renders an identity reference.
func azureIdentity(name string) obj {
	return obj{
		"id":          uuid.NewSHA1(uuid.NameSpaceOID, []byte("identity:"+name)).String(),
		"displayName": name,
		"uniqueName":  name,
	}
}

func azureProjectJSON(r *repo, base string) obj {
	return obj{
		"id":         r.projectUUID,
		"name":       r.project,
		"state":      "wellFormed",
		"visibility": "private",
		"url":        base + "/" + r.owner + "/_apis/projects/" + r.projectUUID,
	}
}

// azureRepoJSON renders an Azure DevOps repository.
func azureRepoJSON(r *repo, base string) obj {
	web := base + "/" + r.owner + "/" + r.project + "/_git/" + r.name
	return obj{
		"id":            r.uuid,
		"name":          r.name,
		"url":           base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid,
		"project":       azureProjectJSON(r, base),
		"defaultBranch": "refs/heads/" + r.defaultBranch,
		"remoteUrl":     web,
		"webUrl":        web,
		"size":          0,
	}
}

func azLabelID(n int64) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// azLabelIDLocked returns the stable GUID of a label name. Callers hold s.mu.
func (s *Server) azLabelIDLocked(name string) string {
	key := strings.ToLower(name)
	n, ok := s.labelGUIDs[key]
	if !ok {
		n = s.newID()
		s.labelGUIDs[key] = n
	}
	return azLabelID(n)
}

func (s *Server) azLabelsLocked(pr *pullRequest) []obj {
	out := make([]obj, 0, len(pr.labels))
	for _, l := range pr.labels {
		out = append(out, obj{"id": s.azLabelIDLocked(l), "name": l, "active": true})
	}
	return out
}

// azMergeStatusLocked returns the PR's mergeStatus (B-AZ3). Callers hold s.mu.
func (s *Server) azMergeStatusLocked(pr *pullRequest) string {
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
	case pr.completion != nil || !pr.mergeabilityKnown(s.now()):
		return "queued"
	case pr.conflicts:
		return "conflicts"
	}
	return "succeeded"
}

// azurePRLocked renders an Azure DevOps pull request (B-AZ3). Callers hold s.mu.
func (s *Server) azurePRLocked(pr *pullRequest, base string, withLabels bool) obj {
	r := pr.repo
	status := "active"
	switch pr.state {
	case stateClosed:
		status = "abandoned"
	case stateMerged:
		status = "completed"
	}
	out := obj{
		"pullRequestId":         pr.number,
		"codeReviewId":          pr.number,
		"status":                status,
		"title":                 pr.title,
		"description":           pr.body,
		"sourceRefName":         "refs/heads/" + pr.source,
		"targetRefName":         "refs/heads/" + pr.target,
		"createdBy":             azureIdentity(pr.author),
		"creationDate":          fmtTime(AzureDevOps, pr.createdAt),
		"repository":            azureRepoJSON(r, base),
		"url":                   base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid + "/pullRequests/" + strconv.Itoa(pr.number),
		"lastMergeSourceCommit": obj{"commitId": pr.headSHA},
		"lastMergeTargetCommit": obj{"commitId": pr.baseSHA},
		"mergeStatus":           s.azMergeStatusLocked(pr),
		"mergeId":               uuid.NewSHA1(uuid.NameSpaceOID, []byte("merge:"+strconv.FormatInt(pr.id, 10))).String(),
		"isDraft":               false,
		"supportsIterations":    true,
		"reviewers":             []obj{},
	}
	if pr.state != stateOpen {
		out["closedDate"] = fmtTimePtr(AzureDevOps, pr.closedAt)
	}
	switch {
	case pr.state == stateMerged:
		out["lastMergeCommit"] = obj{"commitId": pr.mergeCommitSHA}
	case pr.mergeabilityKnown(s.now()) && pr.previewMergeSHA != "":
		out["lastMergeCommit"] = obj{"commitId": pr.previewMergeSHA}
	}
	if pr.completionFailure != "" {
		out["mergeFailureMessage"] = pr.completionFailure
		out["mergeFailureType"] = "unknown"
	}
	if pr.completion != nil {
		out["completionQueueTime"] = fmtTimePtr(AzureDevOps, pr.completionRequestedAt)
		out["completionOptions"] = pr.completion.options
	}
	if pr.state == stateMerged && pr.mergedAt != nil {
		out["closedBy"] = azureIdentity(pr.author)
	}
	if withLabels {
		out["labels"] = s.azLabelsLocked(pr)
	}
	return out
}

func (s *Server) azWritePR(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	s.mu.Lock()
	out := s.azurePRLocked(pr, requestBase(r), true)
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// ---- pull requests ----

func (s *Server) azListProjectPRs(w http.ResponseWriter, r *http.Request, _ *principal) {
	s.azListPRs(w, r, s.azProjectRepos(r.PathValue("org"), r.PathValue("project")))
}

func (s *Server) azListPRs(w http.ResponseWriter, r *http.Request, repos []*repo) {
	q := r.URL.Query()
	status := strings.ToLower(q.Get("searchCriteria.status"))
	source := q.Get("searchCriteria.sourceRefName")
	target := q.Get("searchCriteria.targetRefName")
	skip, _ := strconv.Atoi(q.Get("$skip"))
	top, err := strconv.Atoi(q.Get("$top"))
	if err != nil || top <= 0 {
		top = 101
	}
	skip = max(skip, 0)
	base := requestBase(r)
	s.mu.Lock()
	var matched []*pullRequest
	for _, rp := range repos {
		for _, pr := range s.listablePRsLocked(rp) {
			switch status {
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
			}
			if source != "" && "refs/heads/"+pr.source != source {
				continue
			}
			if target != "" && "refs/heads/"+pr.target != target {
				continue
			}
			matched = append(matched, pr)
		}
	}
	// Newest first.
	for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
		matched[i], matched[j] = matched[j], matched[i]
	}
	value := []obj{}
	for i := skip; i < len(matched) && len(value) < top; i++ {
		value = append(value, s.azurePRLocked(matched[i], base, false))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}

func (s *Server) azCreatePR(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		SourceRefName string `json:"sourceRefName"`
		TargetRefName string `json:"targetRefName"`
		Title         string `json:"title"`
		Description   string `json:"description"`
		Labels        []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if !decodeProviderBody(w, r, AzureDevOps, &body) {
		return
	}
	source := strings.TrimPrefix(body.SourceRefName, "refs/heads/")
	target := strings.TrimPrefix(body.TargetRefName, "refs/heads/")
	if source == "" || target == "" || s.branchSHA(rp.dir, source) == "" || s.branchSHA(rp.dir, target) == "" {
		writeAzureError(w, http.StatusBadRequest,
			"TF401398: The pull request cannot be activated because the source and/or the target branch no longer exists, or the requested refs are not branches",
			"GitPullRequestCannotBeActivated")
		return
	}
	if source == target {
		writeAzureError(w, http.StatusBadRequest, "TF401196: The source and target refs are the same.", "GitPullRequestSameSourceAndTargetException")
		return
	}
	var labels []string
	for _, l := range body.Labels {
		if l.Name != "" && !containsString(labels, l.Name) {
			labels = append(labels, l.Name)
		}
	}
	pr, err := s.createPR(rp, p.name, body.Title, body.Description, source, target, labels)
	if err != nil {
		var dup *duplicatePRError
		if errors.As(err, &dup) {
			s.mu.Lock()
			n := dup.existing.number
			s.mu.Unlock()
			writeAzureError(w, http.StatusConflict,
				"TF401179: An active pull request for the source and target branch already exists. Pull request ID: "+strconv.Itoa(n)+".",
				"GitPullRequestExistsException")
			return
		}
		writeAzureError(w, http.StatusInternalServerError, err.Error(), "")
		return
	}
	s.azWritePR(w, r, http.StatusCreated, pr)
}

func (s *Server) azUpdatePR(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	var body struct {
		Status                *string `json:"status"`
		Title                 *string `json:"title"`
		Description           *string `json:"description"`
		LastMergeSourceCommit *struct {
			CommitID *string `json:"commitId"`
		} `json:"lastMergeSourceCommit"`
		CompletionOptions map[string]any `json:"completionOptions"`
	}
	if !decodeProviderBody(w, r, AzureDevOps, &body) {
		return
	}
	s.mu.Lock()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
		pr.updatedAt = s.now()
	}
	if body.Description != nil {
		pr.body = *body.Description
		pr.updatedAt = s.now()
	}
	state := pr.state
	s.mu.Unlock()

	if body.Status != nil {
		switch *body.Status {
		case "abandoned":
			if state == stateMerged {
				writeAzureError(w, http.StatusBadRequest, "TF401181: The pull request has already been completed and cannot be abandoned.", "InvalidArgumentValueException")
				return
			}
			if state == stateOpen {
				_ = s.closePR(pr, p.name)
			}
		case "active":
			if state == stateMerged {
				writeAzureError(w, http.StatusBadRequest, "The pull request has already been completed and cannot be reactivated.", "InvalidArgumentValueException")
				return
			}
			if state == stateClosed {
				if err := s.reopenPR(pr, p.name); err != nil {
					writeAzureError(w, http.StatusConflict, err.Error(), "")
					return
				}
			}
		case "completed":
			if !s.azQueueCompletion(w, p, pr, body.LastMergeSourceCommit != nil && body.LastMergeSourceCommit.CommitID != nil,
				func() string {
					if body.LastMergeSourceCommit != nil && body.LastMergeSourceCommit.CommitID != nil {
						return *body.LastMergeSourceCommit.CommitID
					}
					return ""
				}(), body.CompletionOptions) {
				return
			}
		default:
			writeAzureError(w, http.StatusBadRequest, "Invalid pull request status: "+*body.Status, "InvalidArgumentValueException")
			return
		}
	}
	s.azWritePR(w, r, http.StatusOK, pr)
}

// azQueueCompletion validates and queues a completion (B-AZ5). It writes the error and returns false on failure.
func (s *Server) azQueueCompletion(w http.ResponseWriter, p *principal, pr *pullRequest, hasSource bool, sourceCommit string, options map[string]any) bool {
	s.mu.Lock()
	open := pr.state == stateOpen
	s.mu.Unlock()
	if !open {
		writeAzureError(w, http.StatusBadRequest, "TF401181: The pull request is not active and cannot be completed.", "InvalidArgumentValueException")
		return false
	}
	if !hasSource || sourceCommit == "" {
		writeAzureError(w, http.StatusBadRequest, "The lastMergeSourceCommit must be supplied to complete a pull request.", "InvalidArgumentValueException")
		return false
	}
	s.refresh(pr)
	s.mu.Lock()
	head := pr.headSHA
	s.mu.Unlock()
	if !strings.EqualFold(sourceCommit, head) {
		writeAzureError(w, http.StatusConflict,
			"The pull request could not be completed because the source branch has been updated. The last merge source commit is "+head+".",
			"GitPullRequestStaleException")
		return false
	}
	strategy := "noFastForward"
	if v, ok := options["mergeStrategy"].(string); ok && v != "" {
		strategy = v
	}
	squash := false
	switch strategy {
	case "noFastForward":
	case "squash":
		squash = true
	case "rebase", "rebaseMerge":
		writeAzureError(w, http.StatusBadRequest, "The merge strategy "+strategy+" is not supported by this server.", "InvalidArgumentValueException")
		return false
	default:
		writeAzureError(w, http.StatusBadRequest, "Invalid merge strategy: "+strategy, "InvalidArgumentValueException")
		return false
	}
	if sq, ok := options["squashMerge"].(bool); ok && sq && strategy == "noFastForward" {
		if _, explicit := options["mergeStrategy"]; !explicit {
			squash = true
		}
	}
	message, _ := options["mergeCommitMessage"].(string)

	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.behaviorLocked(AzureDevOps)
	if !b.AzureAsyncCompletionFailures {
		if pr.mergeabilityKnown(now) && pr.conflicts {
			writeAzureError(w, http.StatusBadRequest, "The pull request cannot be completed because it has merge conflicts.", "InvalidArgumentValueException")
			return false
		}
		if missing, _ := s.requiredReportLocked(pr); len(missing) > 0 {
			parts := make([]string, len(missing))
			for i, m := range missing {
				parts[i] = "status " + m
			}
			writeAzureError(w, http.StatusBadRequest,
				"The pull request cannot be completed because the following required policies are not met: "+strings.Join(parts, ", ")+".",
				"InvalidArgumentValueException")
			return false
		}
	}
	opts := obj{}
	for k, v := range options {
		opts[k] = v
	}
	opts["mergeStrategy"] = strategy
	pr.completionRequestedAt = timePtr(now)
	pr.completion = &completion{
		due:          now.Add(b.CompletionDelay.Duration),
		options:      opts,
		author:       p.name,
		message:      message,
		expectedHead: sourceCommit,
		squash:       squash,
	}
	pr.completionFailure = ""
	pr.updatedAt = now
	return true
}

// landCompletion lands pr's queued completion, recording a failure on the PR (B-AZ9).
func (s *Server) landCompletion(pr *pullRequest) {
	s.mu.Lock()
	c := pr.completion
	if c == nil || pr.state != stateOpen {
		s.mu.Unlock()
		return
	}
	missing, _ := s.requiredReportLocked(pr)
	mergeMsg, squashMsg := defaultMergeMessages(pr, c.message)
	s.mu.Unlock()

	fail := func(msg string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if pr.completion == c && pr.state == stateOpen {
			pr.completion = nil
			pr.completionFailure = msg
			pr.updatedAt = s.now()
		}
	}
	if len(missing) > 0 {
		fail("rejectedByPolicy: required statuses " + strings.Join(missing, ", ") + " have not succeeded")
		return
	}
	err := s.landMerge(pr, mergeOptions{
		author: c.author, mergeMsg: mergeMsg, squashMsg: squashMsg, expectedHead: c.expectedHead, squash: c.squash,
	})
	if err == nil {
		return
	}
	var hm *headMismatchError
	switch {
	case errors.As(err, &hm):
		fail("The source branch was updated after completion was requested.")
	case errors.Is(err, errMergeConflict):
		fail("The pull request cannot be completed because it has merge conflicts.")
	default:
		fail(err.Error())
	}
}

// runDueCompletions lands every queued Azure completion that is due.
func (s *Server) runDueCompletions() {
	now := s.now()
	s.mu.Lock()
	var due []*pullRequest
	for _, pr := range s.prs {
		if pr.completion != nil && pr.state == stateOpen && !now.Before(pr.completion.due) {
			due = append(due, pr)
		}
	}
	s.mu.Unlock()
	for _, pr := range due {
		s.landCompletion(pr)
	}
}

// ---- labels (B-AZ7) ----

func (s *Server) azListLabels(w http.ResponseWriter, _ *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	value := s.azLabelsLocked(pr)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}

func (s *Server) azAddLabel(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	var body struct {
		Name string `json:"name"`
	}
	if !decodeProviderBody(w, r, AzureDevOps, &body) {
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeAzureError(w, http.StatusBadRequest, "The label name cannot be empty.", "InvalidArgumentValueException")
		return
	}
	s.mu.Lock()
	name := body.Name
	found := false
	for _, l := range pr.labels {
		if strings.EqualFold(l, name) {
			name, found = l, true
			break
		}
	}
	if !found {
		pr.labels = append(pr.labels, name)
		pr.updatedAt = s.now()
	}
	out := obj{"id": s.azLabelIDLocked(name), "name": name, "active": true}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) azRemoveLabel(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	x := r.PathValue("label")
	s.mu.Lock()
	idx := -1
	for i, l := range pr.labels {
		if strings.EqualFold(l, x) || strings.EqualFold(s.azLabelIDLocked(l), x) {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		writeAzureError(w, http.StatusNotFound, "The label "+x+" was not found on the pull request.", "WebApiTagNotFoundException")
		return
	}
	pr.labels = append(pr.labels[:idx:idx], pr.labels[idx+1:]...)
	pr.updatedAt = s.now()
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

// ---- iterations ----

func azIterationJSON(it iteration, author string) obj {
	return obj{
		"id":              it.id,
		"sourceRefCommit": obj{"commitId": it.source},
		"targetRefCommit": obj{"commitId": it.target},
		"commonRefCommit": obj{"commitId": it.target},
		"reason":          it.reason,
		"createdDate":     fmtTime(AzureDevOps, it.created),
		"updatedDate":     fmtTime(AzureDevOps, it.created),
		"author":          azureIdentity(author),
	}
}

func azIterationNotFound(w http.ResponseWriter, id string) {
	writeAzureError(w, http.StatusNotFound,
		"TF401181: The requested pull request iteration was not found. Iteration ID: "+id+".", "GitPullRequestIterationNotFoundException")
}

func (s *Server) azIterations(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := r.PathValue("iteration"); id != "" {
		n, err := strconv.Atoi(id)
		if err != nil || n < 1 || n > len(pr.iterations) {
			azIterationNotFound(w, id)
			return
		}
		writeJSON(w, http.StatusOK, azIterationJSON(pr.iterations[n-1], pr.author))
		return
	}
	value := make([]obj, 0, len(pr.iterations))
	for _, it := range pr.iterations {
		value = append(value, azIterationJSON(it, pr.author))
	}
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}

// ---- statuses (B-AZ6, B-AZ8) ----

var azStates = []string{"notSet", "pending", "succeeded", "failed", "error", "notApplicable"}

// azState normalizes a status state; ok is false when it is not valid.
func azState(v string) (string, bool) {
	for _, s := range azStates {
		if strings.EqualFold(s, v) {
			return s, true
		}
	}
	return "", false
}

type azStatusBody struct {
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
	IterationID *int `json:"iterationId"`
}

func azContext(name, genre string) obj {
	c := obj{"name": name}
	if genre != "" {
		c["genre"] = genre
	}
	return c
}

func azCommitStatusJSON(cs *commitStatus) obj {
	return obj{
		"id":           cs.id,
		"state":        cs.state,
		"description":  cs.description,
		"targetUrl":    cs.targetURL,
		"context":      azContext(cs.context, cs.genre),
		"creationDate": fmtTime(AzureDevOps, cs.createdAt),
		"updatedDate":  fmtTime(AzureDevOps, cs.updatedAt),
		"createdBy":    azureIdentity(cs.author),
	}
}

func (s *Server) azCreateCommitStatus(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body azStatusBody
	if !decodeProviderBody(w, r, AzureDevOps, &body) {
		return
	}
	state, ok := azState(body.State)
	if !ok {
		writeAzureError(w, http.StatusBadRequest, "Invalid status state: "+body.State, "InvalidArgumentValueException")
		return
	}
	if body.Context.Name == "" {
		writeAzureError(w, http.StatusBadRequest, "The status context name must be specified.", "InvalidArgumentValueException")
		return
	}
	shaParam := r.PathValue("sha")
	sha := s.resolveCommit(rp.dir, shaParam)
	if sha == "" {
		writeAzureError(w, http.StatusNotFound, "TF401175: The commit "+shaParam+" does not exist.", "GitCommitDoesNotExistException")
		return
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: body.Context.Name, genre: body.Context.Genre, state: state,
		description: body.Description, targetURL: body.TargetURL, author: p.name,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	out := azCommitStatusJSON(cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) azListCommitStatuses(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	shaParam := r.PathValue("sha")
	sha := s.resolveCommit(rp.dir, shaParam)
	if sha == "" {
		writeAzureError(w, http.StatusNotFound, "TF401175: The commit "+shaParam+" does not exist.", "GitCommitDoesNotExistException")
		return
	}
	s.mu.Lock()
	list := reverse(s.statusesLocked(rp.id, sha))
	value := make([]obj, 0, len(list))
	for _, cs := range list {
		value = append(value, azCommitStatusJSON(cs))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}

func azPRStatusJSON(st *prStatus) obj {
	out := obj{
		"id":           st.id,
		"state":        st.state,
		"description":  st.description,
		"targetUrl":    st.targetURL,
		"context":      azContext(st.context, st.genre),
		"creationDate": fmtTime(AzureDevOps, st.createdAt),
		"updatedDate":  fmtTime(AzureDevOps, st.updatedAt),
		"createdBy":    azureIdentity(st.author),
	}
	if st.iterationID > 0 {
		out["iterationId"] = st.iterationID
	}
	return out
}

func (s *Server) azCreatePRStatus(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	var body azStatusBody
	if !decodeProviderBody(w, r, AzureDevOps, &body) {
		return
	}
	state, ok := azState(body.State)
	if !ok {
		writeAzureError(w, http.StatusBadRequest, "Invalid status state: "+body.State, "InvalidArgumentValueException")
		return
	}
	if body.Context.Name == "" {
		writeAzureError(w, http.StatusBadRequest, "The status context name must be specified.", "InvalidArgumentValueException")
		return
	}
	now := s.now()
	s.mu.Lock()
	iterationID := 0
	if body.IterationID != nil {
		iterationID = *body.IterationID
		if iterationID < 1 || iterationID > len(pr.iterations) {
			s.mu.Unlock()
			azIterationNotFound(w, strconv.Itoa(iterationID))
			return
		}
	}
	st := &prStatus{
		createdAt: now, updatedAt: now, context: body.Context.Name, genre: body.Context.Genre, state: state,
		description: body.Description, targetURL: body.TargetURL, author: p.name,
		id: len(pr.statuses) + 1, iterationID: iterationID,
	}
	pr.statuses = append(pr.statuses, st)
	pr.updatedAt = now
	out := azPRStatusJSON(st)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) azListPRStatuses(w http.ResponseWriter, _ *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	value := make([]obj, 0, len(pr.statuses))
	for _, st := range pr.statuses {
		value = append(value, azPRStatusJSON(st))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, obj{"count": len(value), "value": value})
}
