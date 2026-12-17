package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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
	DefaultBranch string   `json:"defaultBranch,omitempty"` // default "main" (forks: the parent's default branch)
	Init          bool     `json:"init,omitempty"`          // create an initial commit on the default branch; not with ForkOf
	ForkOf        int64    `json:"forkOf,omitempty"`        // ID of the GitHub repository to fork (B11a)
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
	ForkOf        int64             `json:"forkOf,omitempty"`   // parent repository ID, 0 when not a fork
	Archived      bool              `json:"archived,omitempty"` // B-ARCH
}

// CommitRequest creates a commit.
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

// CommitResponse is the result of a commit or branch move.
type CommitResponse struct {
	SHA    string `json:"sha"`
	Before string `json:"before"` // previous branch SHA, zero SHA when the branch is new
}

// BranchRequest points a branch at a commit.
type BranchRequest struct {
	SHA   string `json:"sha"`
	Force bool   `json:"force,omitempty"`
}

// PullRequestInfo describes a pull request.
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

// CommitStatusInfo describes a commit status.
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

// ProtectionRequest sets the required statuses of a branch.
type ProtectionRequest struct {
	RequiredStatuses []string `json:"requiredStatuses"` // empty removes protection
}

// ArchiveRequest archives or unarchives a repository (B-ARCH).
type ArchiveRequest struct {
	Archived bool `json:"archived"`
}

// ---- admin HTTP API (B16) ----

func adminJSON(w http.ResponseWriter, status int, v any) { writeJSON(w, status, v) }

func adminError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// adminErr maps an error to its admin status code.
func adminErr(w http.ResponseWriter, err error) {
	var br badRequestError
	var ce conflictError
	switch {
	case errors.As(err, &br):
		adminError(w, http.StatusBadRequest, err.Error())
	case errors.As(err, &ce):
		adminError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errNotFound):
		adminError(w, http.StatusNotFound, err.Error())
	default:
		adminError(w, http.StatusInternalServerError, err.Error())
	}
}

func adminDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	data, err := readBody(r)
	if err == nil && len(strings.TrimSpace(string(data))) > 0 {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
		return false
	}
	return true
}

func adminRepoID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid repository ID")
		return 0, false
	}
	return id, true
}

func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ca.pem", func(w http.ResponseWriter, _ *http.Request) {
		ca := s.CAPEM()
		if len(ca) == 0 {
			adminError(w, http.StatusNotFound, "CA not known")
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Header().Set("Content-Length", strconv.Itoa(len(ca)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ca)
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.Info())
	})
	mux.HandleFunc("POST /api/reset", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Reset(); err != nil {
			adminErr(w, err)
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
		adminJSON(w, http.StatusOK, s.listRepos())
	})
	mux.HandleFunc("POST /api/repos", func(w http.ResponseWriter, r *http.Request) {
		var req CreateRepoRequest
		if !adminDecode(w, r, &req) {
			return
		}
		info, err := s.CreateRepo(r.Context(), req)
		if err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, info)
	})
	mux.HandleFunc("GET /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		info, err := s.repoInfo(r.Context(), id)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		if err := s.deleteRepo(id); err != nil {
			adminErr(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/repos/{id}/commits", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req CommitRequest
		if !adminDecode(w, r, &req) {
			return
		}
		resp, err := s.Commit(r.Context(), id, req)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusCreated, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req BranchRequest
		if !adminDecode(w, r, &req) {
			return
		}
		resp, err := s.SetBranch(r.Context(), id, r.PathValue("branch"), req)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/protection/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req ProtectionRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.setProtection(id, r.PathValue("branch"), req.RequiredStatuses); err != nil {
			adminErr(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/repos/{id}/archived", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req ArchiveRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.setArchived(id, req.Archived); err != nil {
			adminErr(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos/{id}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		pr, ok := s.adminPR(w, r)
		if !ok {
			return
		}
		s.mu.Lock()
		info := s.prInfoLocked(pr)
		s.mu.Unlock()
		adminJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("POST /api/repos/{id}/pulls/{number}/actions", func(w http.ResponseWriter, r *http.Request) {
		pr, ok := s.adminPR(w, r)
		if !ok {
			return
		}
		var action PullRequestAction
		if !adminDecode(w, r, &action) {
			return
		}
		s.adminPRAction(w, r, pr, action)
	})
	mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		var repoID int64
		if v := r.URL.Query().Get("repo"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				adminError(w, http.StatusBadRequest, "invalid repository ID")
				return
			}
			repoID = id
		}
		state := r.URL.Query().Get("state")
		out := []PullRequestInfo{}
		for _, pr := range s.PullRequests(repoID) {
			if state == "" || pr.State == state {
				out = append(out, pr)
			}
		}
		adminJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/statuses", func(w http.ResponseWriter, r *http.Request) {
		var repoID int64
		if v := r.URL.Query().Get("repo"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				adminError(w, http.StatusBadRequest, "invalid repository ID")
				return
			}
			repoID = id
		}
		adminJSON(w, http.StatusOK, s.CommitStatuses(repoID, r.URL.Query().Get("sha")))
	})
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.Requests())
	})
	mux.HandleFunc("DELETE /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		s.clearRequests()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.behaviorsCopy())
	})
	mux.HandleFunc("PUT /api/behavior/{provider}", func(w http.ResponseWriter, r *http.Request) {
		p := Provider(r.PathValue("provider"))
		if !p.Valid() {
			adminError(w, http.StatusNotFound, fmt.Sprintf("unknown provider %q", p))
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
		s.resetBehaviors()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.Faults())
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
		adminJSON(w, http.StatusCreated, added)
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
		adminJSON(w, http.StatusOK, s.listWebhooks())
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
		adminJSON(w, http.StatusCreated, s.AddWebhook(sub))
	})
	mux.HandleFunc("GET /api/webhooks/deliveries", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.WebhookDeliveries())
	})
	mux.HandleFunc("DELETE /api/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.deleteWebhook(id) {
			adminError(w, http.StatusNotFound, "webhook not found")
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		adminError(w, http.StatusNotFound, "not found")
	})
	return mux
}

// adminPR resolves the {id}/{number} path values.
func (s *Server) adminPR(w http.ResponseWriter, r *http.Request) (*pullRequest, bool) {
	id, ok := adminRepoID(w, r)
	if !ok {
		return nil, false
	}
	number, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid pull request number")
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rp, err := s.repoByIDLocked(id)
	if err != nil {
		adminError(w, http.StatusNotFound, err.Error())
		return nil, false
	}
	pr := rp.findPR(number)
	if pr == nil {
		adminError(w, http.StatusNotFound, "pull request not found")
		return nil, false
	}
	return pr, true
}

// adminPRAction applies an out-of-band PR action (B17).
func (s *Server) adminPRAction(w http.ResponseWriter, r *http.Request, pr *pullRequest, a PullRequestAction) {
	ctx := r.Context()
	respond := func() {
		s.mu.Lock()
		info := s.prInfoLocked(pr)
		s.mu.Unlock()
		adminJSON(w, http.StatusOK, info)
	}
	switch a.Action {
	case "merge":
		_, err := s.landMerge(ctx, pr, landOpts{author: "admin", squash: a.Squash, mergeMessage: a.Message, squashMessage: a.Message})
		if err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
		respond()
	case "close":
		if err := s.closePR(pr); err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
		respond()
	case "reopen":
		if err := s.reopenPR(ctx, pr); err != nil {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
		respond()
	case "set-labels":
		s.mu.Lock()
		pr.labels = append([]string{}, a.Labels...)
		pr.updatedAt = s.now()
		s.mu.Unlock()
		respond()
	case "hide":
		s.mu.Lock()
		pr.hiddenUntil = hiddenForever
		s.mu.Unlock()
		respond()
	case "show":
		s.mu.Lock()
		pr.hiddenUntil = time.Time{}
		s.mu.Unlock()
		respond()
	case "complete-now":
		s.mu.Lock()
		queued := pr.completion != nil
		if queued {
			pr.completion.due = s.now()
		}
		s.mu.Unlock()
		if !queued {
			adminError(w, http.StatusConflict, "no completion is queued")
			return
		}
		s.landCompletion(ctx, pr)
		respond()
	case "fail-completion":
		s.mu.Lock()
		queued := pr.completion != nil
		if queued {
			msg := a.Message
			if msg == "" {
				msg = "The merge failed."
			}
			pr.completion = nil
			pr.completionFailure = msg
			pr.updatedAt = s.now()
		}
		s.mu.Unlock()
		if !queued {
			adminError(w, http.StatusConflict, "no completion is queued")
			return
		}
		respond()
	case "delete":
		pr.repo.gitMu.Lock()
		s.mu.Lock()
		pr.deleted = true
		s.mu.Unlock()
		pr.repo.gitMu.Unlock()
		writeEmpty(w, http.StatusNoContent)
	default:
		adminError(w, http.StatusBadRequest, fmt.Sprintf("unknown action %q", a.Action))
	}
}
