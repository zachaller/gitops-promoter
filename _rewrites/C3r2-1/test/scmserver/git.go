package scmserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// identity is a git author or committer.
type identity struct {
	name  string
	email string
	when  time.Time
}

func defaultAuthor() identity {
	return identity{name: "scmserver", email: "scmserver@example.com"}
}

// botIdentity is the provider bot that commits previews and merges (B-PR4).
func botIdentity(p Provider) identity {
	switch p {
	case GitHub:
		return identity{name: "GitHub", email: "noreply@github.com"}
	case GitLab:
		return identity{name: "GitLab", email: "noreply@gitlab.com"}
	case AzureDevOps:
		return identity{name: "Azure DevOps", email: "noreply@dev.azure.com"}
	case BitbucketCloud:
		return identity{name: "Bitbucket", email: "noreply@bitbucket.org"}
	case Gitea:
		return identity{name: "Gitea", email: "noreply@gitea.io"}
	case Forgejo:
		return identity{name: "Forgejo", email: "noreply@forgejo.org"}
	case BitbucketDataCenter:
		return identity{name: "Bitbucket", email: "noreply@bitbucket.example.com"}
	}
	return defaultAuthor()
}

// principalIdentity is a principal acting as commit author (B-PR4).
func principalIdentity(p Provider, name string) identity {
	return identity{name: name, email: name + "@users.noreply." + string(p) + ".test"}
}

// gitBaseEnv returns the environment for git subprocesses: the inherited environment minus GIT_* variables,
// with system and global configuration disabled.
func gitBaseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
}

func identityEnv(author, committer identity) []string {
	at, ct := author.when, committer.when
	if at.IsZero() {
		at = time.Now()
	}
	if ct.IsZero() {
		ct = time.Now()
	}
	return []string{
		"GIT_AUTHOR_NAME=" + author.name,
		"GIT_AUTHOR_EMAIL=" + author.email,
		"GIT_AUTHOR_DATE=" + at.Format(time.RFC3339),
		"GIT_COMMITTER_NAME=" + committer.name,
		"GIT_COMMITTER_EMAIL=" + committer.email,
		"GIT_COMMITTER_DATE=" + ct.Format(time.RFC3339),
	}
}

// gitError is a failed git command.
type gitError struct {
	args     []string
	exitCode int
	stderr   string
	err      error
}

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = e.err.Error()
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.args, " "), msg)
}

func (e *gitError) Unwrap() error { return e.err }

// git runs git in dir (a bare repository; "" for none) with extra environment and stdin, returning stdout.
func (s *Server) git(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	full := args
	if dir != "" {
		full = append([]string{"--git-dir=" + dir}, args...)
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), "git", full...)
	cmd.Env = append(gitBaseEnv(), env...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		ge := &gitError{args: args, stderr: stderr.String(), err: err}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			ge.exitCode = exitErr.ExitCode()
		}
		return stdout.Bytes(), ge
	}
	return stdout.Bytes(), nil
}

func exitCode(err error) int {
	var ge *gitError
	if errors.As(err, &ge) {
		return ge.exitCode
	}
	return -1
}

// resolveCommit resolves rev to a full commit SHA.
func (s *Server) resolveCommit(ctx context.Context, dir, rev string) (string, bool) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", false
	}
	out, err := s.git(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// branchSHA returns the tip of a branch.
func (s *Server) branchSHA(ctx context.Context, dir, branch string) (string, bool) {
	if branch == "" {
		return "", false
	}
	out, err := s.git(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// refs returns every ref of the repository (full name -> SHA).
func (s *Server) refs(ctx context.Context, dir string) (map[string]string, error) {
	out, err := s.git(ctx, dir, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		sha, name, ok := strings.Cut(line, " ")
		if ok {
			refs[name] = sha
		}
	}
	return refs, nil
}

// branches returns short branch name -> SHA.
func (s *Server) branches(ctx context.Context, dir string) (map[string]string, error) {
	refs, err := s.refs(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, sha := range refs {
		if b, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			out[b] = sha
		}
	}
	return out, nil
}

// isAncestor reports whether a is an ancestor of (or equal to) b.
func (s *Server) isAncestor(ctx context.Context, dir, a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	_, err := s.git(ctx, dir, nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// updateRef moves ref to newSHA when it currently points at oldSHA (zero SHA = must not exist).
func (s *Server) updateRef(ctx context.Context, dir, ref, newSHA, oldSHA string) error {
	args := []string{"update-ref", ref, newSHA}
	if oldSHA != "" {
		args = append(args, oldSHA)
	}
	_, err := s.git(ctx, dir, nil, nil, args...)
	return err
}

// deleteRef deletes ref if it exists.
func (s *Server) deleteRef(ctx context.Context, dir, ref string) {
	_, _ = s.git(ctx, dir, nil, nil, "update-ref", "-d", ref)
}

// mergeTree computes the merged tree of base and head; conflict reports a merge conflict.
func (s *Server) mergeTree(ctx context.Context, dir, base, head string) (tree string, conflict bool, err error) {
	out, err := s.git(ctx, dir, nil, nil, "merge-tree", "--write-tree", "--no-messages", base, head)
	if err != nil {
		if exitCode(err) == 1 {
			return "", true, nil
		}
		return "", false, err
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]), false, nil
}

// commitTree creates a commit object.
func (s *Server) commitTree(ctx context.Context, dir, tree string, parents []string, message string, author, committer identity) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-F", "-")
	out, err := s.git(ctx, dir, identityEnv(author, committer), []byte(message), args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// writeCommit creates a commit starting from parent's tree (or an empty tree) with files written and paths
// deleted. It does not move any ref.
func (s *Server) writeCommit(ctx context.Context, dir, parent string, orphan bool, files map[string]string, deletes []string,
	message string, author, committer identity,
) (string, error) {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	index := filepath.Join(dir, "scmserver-index-"+hex.EncodeToString(buf))
	defer func() { _ = os.Remove(index) }()
	env := []string{"GIT_INDEX_FILE=" + index}
	if parent != "" && !orphan {
		if _, err := s.git(ctx, dir, env, nil, "read-tree", parent); err != nil {
			return "", err
		}
	} else if _, err := s.git(ctx, dir, env, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	var info strings.Builder
	if len(deletes) > 0 {
		out, err := s.git(ctx, dir, env, nil, "ls-files", "-z")
		if err != nil {
			return "", err
		}
		for _, path := range strings.Split(string(out), "\x00") {
			if path == "" {
				continue
			}
			for _, d := range deletes {
				d = strings.Trim(d, "/")
				if d != "" && (path == d || strings.HasPrefix(path, d+"/")) {
					fmt.Fprintf(&info, "0 %s\t%s\n", zeroSHA, path)
					break
				}
			}
		}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		out, err := s.git(ctx, dir, nil, []byte(files[p]), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "100644 %s\t%s\n", strings.TrimSpace(string(out)), strings.Trim(p, "/"))
	}
	if info.Len() > 0 {
		if _, err := s.git(ctx, dir, env, []byte(info.String()), "update-index", "--add", "--index-info"); err != nil {
			return "", err
		}
	}
	out, err := s.git(ctx, dir, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	var parents []string
	if parent != "" && !orphan {
		parents = []string{parent}
	}
	return s.commitTree(ctx, dir, strings.TrimSpace(string(out)), parents, message, author, committer)
}

// treeOf returns the tree of a commit.
func (s *Server) treeOf(ctx context.Context, dir, commit string) (string, error) {
	out, err := s.git(ctx, dir, nil, nil, "rev-parse", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitCommit is a commit read for webhook payloads and commit APIs.
type gitCommit struct {
	sha            string
	authorName     string
	authorEmail    string
	authorDate     time.Time
	committerName  string
	committerEmail string
	committerDate  time.Time
	message        string
	parents        []string
}

const logFormat = "%H%x00%an%x00%ae%x00%aI%x00%cn%x00%ce%x00%cI%x00%P%x00%B%x1e"

func parseLog(out []byte) []gitCommit {
	var commits []gitCommit
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x00", 9)
		if len(f) < 9 {
			continue
		}
		c := gitCommit{sha: f[0], authorName: f[1], authorEmail: f[2], committerName: f[4], committerEmail: f[5], message: strings.TrimRight(f[8], "\n")}
		c.authorDate, _ = time.Parse(time.RFC3339, f[3])
		c.committerDate, _ = time.Parse(time.RFC3339, f[6])
		if f[7] != "" {
			c.parents = strings.Fields(f[7])
		}
		commits = append(commits, c)
	}
	return commits
}

// readCommit reads one commit.
func (s *Server) readCommit(ctx context.Context, dir, sha string) (gitCommit, bool) {
	out, err := s.git(ctx, dir, nil, nil, "log", "-1", "--format="+logFormat, sha)
	if err != nil {
		return gitCommit{}, false
	}
	commits := parseLog(out)
	if len(commits) == 0 {
		return gitCommit{}, false
	}
	return commits[0], true
}

// commitsBetween returns up to limit commits of before..after, newest first.
func (s *Server) commitsBetween(ctx context.Context, dir, before, after string, limit int) []gitCommit {
	if after == "" || after == zeroSHA {
		return nil
	}
	rng := after
	if before != "" && before != zeroSHA {
		rng = before + ".." + after
	}
	out, err := s.git(ctx, dir, nil, nil, "log", fmt.Sprintf("-n%d", limit), "--format="+logFormat, rng)
	if err != nil {
		return nil
	}
	return parseLog(out)
}

// ---- git smart HTTP (B-GIT) ----

// gitRepoPath extracts the repository lookup key and the path inside it from a git URL path.
func (s *Server) gitRepoFromPath(p Provider, path string) (owner, project, name, rest string, ok bool) {
	var prefix string
	for _, suffix := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack", "/HEAD"} {
		if strings.HasSuffix(path, suffix) {
			prefix = strings.TrimSuffix(path, suffix)
			rest = suffix
			break
		}
	}
	prefix = strings.TrimSuffix(strings.Trim(prefix, "/"), ".git")
	segs := strings.Split(prefix, "/")
	switch p {
	case AzureDevOps:
		if len(segs) != 4 || !strings.EqualFold(segs[2], "_git") {
			return "", "", "", "", false
		}
		return segs[0], segs[1], segs[3], rest, true
	case BitbucketDataCenter:
		if len(segs) != 3 || segs[0] != "scm" {
			return "", "", "", "", false
		}
		return segs[1], "", segs[2], rest, true
	default:
		i := strings.LastIndex(prefix, "/")
		if i <= 0 || i == len(prefix)-1 {
			return "", "", "", "", false
		}
		return prefix[:i], "", prefix[i+1:], rest, true
	}
}

// serveGit serves git smart HTTP (B-GIT1, B-GIT2, B-AUTH4, B-ARCH6).
func (s *Server) serveGit(p Provider, w http.ResponseWriter, r *http.Request, st *reqState) {
	pr := s.authenticateGit(p, r)
	if pr == nil {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm="%s"`, p))
		writeText(w, http.StatusUnauthorized, "authentication required")
		return
	}
	st.principal = pr.name
	owner, project, name, rest, ok := s.gitRepoFromPath(p, r.URL.Path)
	var rp *repo
	if ok {
		rp = s.findRepo(p, owner, project, name)
	}
	if rp != nil && pr.installationID != 0 && !strings.EqualFold(pr.account, rp.owner) {
		rp = nil
	}
	if rp == nil {
		writeText(w, http.StatusNotFound, "repository not found")
		return
	}
	s.mu.Lock()
	archived := rp.archived
	relPath := rp.relPath
	dir := rp.dir
	s.mu.Unlock()
	receive := rest == "/git-receive-pack" || (rest == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack")
	if receive && archived {
		writeText(w, http.StatusForbidden, "repository is archived")
		return
	}
	env := append(gitBaseEnv(),
		"GIT_PROJECT_ROOT="+s.dataDir,
		"GIT_HTTP_EXPORT_ALL=1",
		"REMOTE_USER="+pr.name,
	)
	if proto := r.Header.Get("Git-Protocol"); proto != "" {
		env = append(env, "GIT_PROTOCOL="+proto)
	}
	h := &cgi.Handler{
		Path: gitPath(),
		Args: []string{"http-backend"},
		Dir:  s.dataDir,
		Env:  env,
	}
	// PATH_INFO is derived by cgi.Handler from the URL path minus Root; rewrite the request path.
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + relPath + rest
	r2.URL.RawPath = ""
	r2.RequestURI = r2.URL.RequestURI()
	r2.Body = r.Body

	if rest != "/git-receive-pack" {
		h.ServeHTTP(w, r2)
		return
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	ctx := context.WithoutCancel(r.Context())
	before, err := s.refs(ctx, dir)
	if err != nil {
		writeText(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.ServeHTTP(w, r2)
	after, err := s.refs(ctx, dir)
	if err != nil {
		return
	}
	s.processRefChangesLocked(ctx, rp, diffRefs(before, after), pr.name)
}

func gitPath() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	return "git"
}

// refChange is one changed ref.
type refChange struct {
	ref    string
	before string
	after  string
}

func diffRefs(before, after map[string]string) []refChange {
	var changes []refChange
	for ref, old := range before {
		if nw, ok := after[ref]; !ok {
			changes = append(changes, refChange{ref: ref, before: old, after: zeroSHA})
		} else if nw != old {
			changes = append(changes, refChange{ref: ref, before: old, after: nw})
		}
	}
	for ref, nw := range after {
		if _, ok := before[ref]; !ok {
			changes = append(changes, refChange{ref: ref, before: zeroSHA, after: nw})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].ref < changes[j].ref })
	return changes
}
