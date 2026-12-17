package scmserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// ProviderInfo describes one provider listener.
type ProviderInfo struct {
	Address string `json:"address"` // Addr(p)
	Domain  string `json:"domain"`  // Domain(p)
	BaseURL string `json:"baseURL"` // "https://<PublicHost>:<port>"
}

// ServerInfo describes the server.
type ServerInfo struct {
	Providers map[Provider]ProviderInfo `json:"providers"`
	DataDir   string                    `json:"dataDir"`
}

// CreateRepoRequest creates a repository.
type CreateRepoRequest struct {
	Provider      Provider `json:"provider"`
	Owner         string   `json:"owner"`                   // GitHub/Gitea/Forgejo owner, GitLab namespace, Azure org, Bitbucket workspace, Bitbucket DC project key
	Project       string   `json:"project,omitempty"`       // Azure DevOps project (required there)
	Name          string   `json:"name"`                    //
	DefaultBranch string   `json:"defaultBranch,omitempty"` // default "main"
	Init          bool     `json:"init,omitempty"`          // create an initial commit on the default branch
}

// RepoInfo describes a repository.
type RepoInfo struct {
	CreatedAt     time.Time         `json:"createdAt"`
	Branches      map[string]string `json:"branches,omitempty"` // short branch name -> SHA
	Provider      Provider          `json:"provider"`
	Owner         string            `json:"owner"`
	Project       string            `json:"project,omitempty"`
	Name          string            `json:"name"`
	FullName      string            `json:"fullName"`
	DefaultBranch string            `json:"defaultBranch"`
	CloneURL      string            `json:"cloneURL"`
	UUID          string            `json:"uuid,omitempty"`
	ProjectUUID   string            `json:"projectUUID,omitempty"`
	ID            int64             `json:"id"`
}

// CommitRequest writes a commit to a branch.
type CommitRequest struct {
	Files       map[string]string `json:"files,omitempty"` // path -> content to write
	Notes       map[string]string `json:"notes,omitempty"` // notes ref -> note text for the new commit
	Branch      string            `json:"branch"`
	Parent      string            `json:"parent,omitempty"` // any revision; default: branch head, else default-branch head
	Message     string            `json:"message,omitempty"`
	AuthorName  string            `json:"authorName,omitempty"`
	AuthorEmail string            `json:"authorEmail,omitempty"`
	Delete      []string          `json:"delete,omitempty"` // paths to remove
	Orphan      bool              `json:"orphan,omitempty"` // no parent, empty starting tree
	Force       bool              `json:"force,omitempty"`  // allow a non-fast-forward branch move
}

// CommitResponse reports a branch update.
type CommitResponse struct {
	SHA    string `json:"sha"`
	Before string `json:"before"` // previous branch SHA, zero SHA when the branch is new
}

// BranchRequest points a branch at a commit.
type BranchRequest struct {
	SHA   string `json:"sha"`
	Force bool   `json:"force,omitempty"`
}

// PullRequestInfo is the server-side state of a pull request.
type PullRequestInfo struct {
	CreatedAt             time.Time               `json:"createdAt"`
	UpdatedAt             time.Time               `json:"updatedAt"`
	ClosedAt              *time.Time              `json:"closedAt,omitempty"`
	MergedAt              *time.Time              `json:"mergedAt,omitempty"`
	CompletionRequestedAt *time.Time              `json:"completionRequestedAt,omitempty"`
	Provider              Provider                `json:"provider"`
	Repo                  string                  `json:"repo"`  // fullName
	State                 string                  `json:"state"` // "open" | "closed" | "merged"
	Title                 string                  `json:"title"`
	Body                  string                  `json:"body"`
	Source                string                  `json:"source"`
	Target                string                  `json:"target"`
	Author                string                  `json:"author"`
	HeadSHA               string                  `json:"headSHA"`
	BaseSHA               string                  `json:"baseSHA"`
	MergeCommitSHA        string                  `json:"mergeCommitSHA,omitempty"`
	SquashCommitSHA       string                  `json:"squashCommitSHA,omitempty"`
	PreviewMergeSHA       string                  `json:"previewMergeSHA,omitempty"`
	CompletionFailure     string                  `json:"completionFailure,omitempty"`
	Labels                []string                `json:"labels"` // never null
	Statuses              []PullRequestStatusInfo `json:"statuses,omitempty"`
	Iterations            int                     `json:"iterations,omitempty"`
	ID                    int64                   `json:"id"`
	RepoID                int64                   `json:"repoID"`
	Number                int                     `json:"number"`
	Conflicts             bool                    `json:"conflicts"`
	MergeabilityKnown     bool                    `json:"mergeabilityKnown"`
	CompletionQueued      bool                    `json:"completionQueued"`
	AsyncMergePending     bool                    `json:"asyncMergePending"`
	HiddenFromLists       bool                    `json:"hiddenFromLists"`
	Squashed              bool                    `json:"squashed"`
}

// PullRequestStatusInfo is an Azure DevOps pull request status.
type PullRequestStatusInfo struct {
	Context     string `json:"context"`
	Genre       string `json:"genre,omitempty"`
	State       string `json:"state"`
	IterationID int    `json:"iterationID,omitempty"`
}

// PullRequestAction changes a pull request out of band.
type PullRequestAction struct {
	Action  string   `json:"action"` // merge|close|reopen|set-labels|hide|show|complete-now|fail-completion|delete
	Message string   `json:"message,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	Squash  bool     `json:"squash,omitempty"`
}

// CommitStatusInfo is one commit status, build status or check run.
type CommitStatusInfo struct {
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Repo        string    `json:"repo"`
	SHA         string    `json:"sha"`
	Context     string    `json:"context"`
	State       string    `json:"state"` // provider-native vocabulary
	Description string    `json:"description,omitempty"`
	TargetURL   string    `json:"targetURL,omitempty"`
	Status      string    `json:"status,omitempty"`     // GitHub check runs
	Conclusion  string    `json:"conclusion,omitempty"` // GitHub check runs
	ID          int64     `json:"id"`
	RepoID      int64     `json:"repoID"`
}

// ProtectionRequest requires statuses on a branch.
type ProtectionRequest struct {
	RequiredStatuses []string `json:"requiredStatuses"` // empty removes protection
}

// hiddenForever is the hiddenUntil of the admin hide action.
var hiddenForever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func adminError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func adminErr(w http.ResponseWriter, err error) {
	adminError(w, httpStatusOf(err), err.Error())
}

// adminDecode decodes a JSON body, answering 400 on failure.
func adminDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
		return false
	}
	if len(data) == 0 {
		return true
	}
	if err := json.Unmarshal(data, v); err != nil {
		adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
		return false
	}
	return true
}

// adminRepo resolves the {id} path value.
func (s *Server) adminRepo(w http.ResponseWriter, r *http.Request) (*repo, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid repository ID")
		return nil, false
	}
	rp, err := s.repoByID(id)
	if err != nil {
		adminErr(w, err)
		return nil, false
	}
	return rp, true
}

// adminHandler serves the plain HTTP admin API (B16).
func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ca.pem", func(w http.ResponseWriter, _ *http.Request) {
		ca := s.CAPEM()
		if len(ca) == 0 {
			adminError(w, http.StatusNotFound, "CA not known")
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		writeRaw(w, http.StatusOK, ca)
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Info())
	})
	mux.HandleFunc("POST /api/reset", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Reset(); err != nil {
			adminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/credentials", func(w http.ResponseWriter, r *http.Request) {
		var c Credential
		if !adminDecode(w, r, &c) {
			return
		}
		if err := s.AddCredential(c); err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/github/apps", func(w http.ResponseWriter, r *http.Request) {
		var req RegisterGitHubAppRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.RegisterGitHubApp(req); err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, _ *http.Request) {
		out := []RepoInfo{}
		for _, rp := range s.sortedRepos() {
			out = append(out, s.repoInfo(rp))
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /api/repos", func(w http.ResponseWriter, r *http.Request) {
		var req CreateRepoRequest
		if !adminDecode(w, r, &req) {
			return
		}
		info, err := s.CreateRepo(r.Context(), req)
		if err != nil {
			adminErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, info)
	})
	mux.HandleFunc("GET /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		if rp, ok := s.adminRepo(w, r); ok {
			writeJSON(w, http.StatusOK, s.repoInfo(rp))
		}
	})
	mux.HandleFunc("DELETE /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		rp, ok := s.adminRepo(w, r)
		if !ok {
			return
		}
		if err := s.deleteRepo(rp.id); err != nil {
			adminErr(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/repos/{id}/commits", func(w http.ResponseWriter, r *http.Request) {
		rp, ok := s.adminRepo(w, r)
		if !ok {
			return
		}
		var req CommitRequest
		if !adminDecode(w, r, &req) {
			return
		}
		res, err := s.Commit(context.WithoutCancel(r.Context()), rp.id, req)
		if err != nil {
			adminErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	})
	mux.HandleFunc("PUT /api/repos/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		rp, ok := s.adminRepo(w, r)
		if !ok {
			return
		}
		var req BranchRequest
		if !adminDecode(w, r, &req) {
			return
		}
		res, err := s.SetBranch(context.WithoutCancel(r.Context()), rp.id, r.PathValue("branch"), req)
		if err != nil {
			adminErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("PUT /api/repos/{id}/protection/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		rp, ok := s.adminRepo(w, r)
		if !ok {
			return
		}
		var req ProtectionRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.setProtection(rp.id, r.PathValue("branch"), req.RequiredStatuses); err != nil {
			adminErr(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos/{id}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		rp, ok := s.adminRepo(w, r)
		if !ok {
			return
		}
		info, ok := s.adminPRInfo(rp, r.PathValue("number"))
		if !ok {
			adminError(w, http.StatusNotFound, "pull request not found")
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("POST /api/repos/{id}/pulls/{number}/actions", s.adminPRAction)
	mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		repoID, ok := adminRepoQuery(w, r)
		if !ok {
			return
		}
		state := r.URL.Query().Get("state")
		out := []PullRequestInfo{}
		for _, pr := range s.PullRequests(repoID) {
			if state == "" || pr.State == state {
				out = append(out, pr)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/statuses", func(w http.ResponseWriter, r *http.Request) {
		repoID, ok := adminRepoQuery(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.CommitStatuses(repoID, r.URL.Query().Get("sha")))
	})
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Requests())
	})
	mux.HandleFunc("DELETE /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		s.clearRequests()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		out := map[Provider]Behavior{}
		for _, p := range AllProviders {
			out[p] = s.Behavior(p)
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("PUT /api/behavior/{provider}", func(w http.ResponseWriter, r *http.Request) {
		p := Provider(r.PathValue("provider"))
		if !p.Valid() {
			adminError(w, http.StatusNotFound, "unknown provider "+strconv.Quote(string(p)))
			return
		}
		b := s.Behavior(p)
		if !adminDecode(w, r, &b) {
			return
		}
		s.SetBehavior(p, b)
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.resetBehaviorLocked()
		s.mu.Unlock()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Faults())
	})
	mux.HandleFunc("POST /api/faults", func(w http.ResponseWriter, r *http.Request) {
		var rule FaultRule
		if !adminDecode(w, r, &rule) {
			return
		}
		added, err := s.AddFault(rule)
		if err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, added)
	})
	mux.HandleFunc("DELETE /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		s.ClearFaults()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/faults/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.deleteFault(id) {
			adminError(w, http.StatusNotFound, "fault not found")
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/webhooks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.webhookSubscriptions())
	})
	mux.HandleFunc("POST /api/webhooks", func(w http.ResponseWriter, r *http.Request) {
		var sub WebhookSubscription
		if !adminDecode(w, r, &sub) {
			return
		}
		if !sub.Provider.Valid() || sub.URL == "" {
			adminError(w, http.StatusBadRequest, "a valid provider and url are required")
			return
		}
		writeJSON(w, http.StatusCreated, s.AddWebhook(sub))
	})
	mux.HandleFunc("DELETE /api/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.deleteWebhook(id) {
			adminError(w, http.StatusNotFound, "webhook not found")
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/webhooks/deliveries", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.WebhookDeliveries())
	})
	return mux
}

// adminRepoQuery parses the optional repo query parameter (0 = all).
func adminRepoQuery(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.URL.Query().Get("repo")
	if v == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid repository ID")
		return 0, false
	}
	return id, true
}

// adminPRInfo returns the admin view of PR number of rp.
func (s *Server) adminPRInfo(rp *repo, number string) (PullRequestInfo, bool) {
	n, err := strconv.Atoi(number)
	if err != nil {
		return PullRequestInfo{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.prByNumberLocked(rp, n)
	if pr == nil {
		return PullRequestInfo{}, false
	}
	return s.prInfoLocked(rp, pr), true
}

// adminPRAction applies an out-of-band PR action (B17).
func (s *Server) adminPRAction(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.adminRepo(w, r)
	if !ok {
		return
	}
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		adminError(w, http.StatusNotFound, "pull request not found")
		return
	}
	var action PullRequestAction
	if !adminDecode(w, r, &action) {
		return
	}
	s.mu.Lock()
	pr := s.prByNumberLocked(rp, n)
	var prID int64
	if pr != nil {
		prID = pr.id
	}
	s.mu.Unlock()
	if pr == nil {
		adminError(w, http.StatusNotFound, "pull request not found")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	switch action.Action {
	case "merge":
		if _, err := s.landMerge(ctx, rp, prID, mergeOptions{
			author: "admin", message: action.Message, squash: action.Squash, messageFinal: action.Message != "",
		}); err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
	case "close":
		if err := s.closePR(ctx, rp, prID); err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
	case "reopen":
		if err := s.reopenPR(ctx, rp, prID); err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
	case "set-labels":
		s.mu.Lock()
		if pr, ok := s.prs[prID]; ok {
			pr.labels = slices.Clone(action.Labels)
			if pr.labels == nil {
				pr.labels = []string{}
			}
			pr.updatedAt = s.now()
		}
		s.mu.Unlock()
	case "hide", "show":
		s.mu.Lock()
		if pr, ok := s.prs[prID]; ok {
			if action.Action == "hide" {
				pr.hiddenUntil = hiddenForever
			} else {
				pr.hiddenUntil = time.Time{}
			}
		}
		s.mu.Unlock()
	case "complete-now", "fail-completion":
		s.mu.Lock()
		queued := false
		if pr, ok := s.prs[prID]; ok && pr.completion != nil {
			queued = true
			if action.Action == "fail-completion" {
				msg := action.Message
				if msg == "" {
					msg = "The merge failed."
				}
				pr.completionFailure = msg
				pr.completion = nil
				pr.updatedAt = s.now()
			}
		}
		s.mu.Unlock()
		if !queued {
			adminError(w, http.StatusConflict, "no completion is queued")
			return
		}
		if action.Action == "complete-now" {
			s.landCompletion(ctx, rp, prID)
		}
	case "delete":
		s.deletePR(prID)
		writeEmpty(w, http.StatusNoContent)
		return
	default:
		adminError(w, http.StatusBadRequest, "unknown action "+strconv.Quote(action.Action))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok = s.prs[prID]
	if !ok {
		adminError(w, http.StatusNotFound, "pull request not found")
		return
	}
	writeJSON(w, http.StatusOK, s.prInfoLocked(rp, pr))
}
