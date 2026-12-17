package scmserver

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	minGitMajor = 2
	minGitMinor = 38
)

var gitVersionRe = regexp.MustCompile(`(\d+)\.(\d+)`)

// checkGit verifies git is on PATH and new enough; it returns the git binary path.
func checkGit() (string, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return "", errors.New("git is required on PATH")
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return "", fmt.Errorf("run git version: %w", err)
	}
	m := gitVersionRe.FindStringSubmatch(string(out))
	if m == nil {
		return "", fmt.Errorf("git %d.%d or newer is required, found %s.%s", minGitMajor, minGitMinor, "?", "?")
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return "", fmt.Errorf("git %d.%d or newer is required, found %s.%s", minGitMajor, minGitMinor, m[1], m[2])
	}
	return path, nil
}

// gitBaseEnv isolates git subprocesses from the user's configuration.
func gitBaseEnv() []string {
	env := os.Environ()
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
}

// gitError is a failed git command.
type gitError struct {
	args     []string
	stderr   string
	exitCode int
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.args, " "), e.exitCode, strings.TrimSpace(e.stderr))
}

// gitExitCode returns the exit code of a gitError, or -1.
func gitExitCode(err error) int {
	var ge *gitError
	if errors.As(err, &ge) {
		return ge.exitCode
	}
	return -1
}

// runGit runs git in dir and returns its trimmed stdout.
func (s *Server) runGit(dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.Command(s.gitPath, args...)
	cmd.Dir = dir
	cmd.Env = append(gitBaseEnv(), env...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return strings.TrimSpace(stdout.String()), &gitError{args: args, stderr: stderr.String() + " " + err.Error(), exitCode: code}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// initBareRepo creates a bare repository at dir with HEAD on defaultBranch.
func (s *Server) initBareRepo(dir, defaultBranch string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return fmt.Errorf("create repository directory: %w", err)
	}
	if _, err := s.runGit(filepath.Dir(dir), nil, nil, "init", "--bare", "--quiet", "--initial-branch="+defaultBranch, dir); err != nil {
		return err
	}
	settings := [][2]string{
		{"http.receivepack", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"uploadpack.allowFilter", "true"},
		{"receive.advertisePushOptions", "true"},
		{"gc.auto", "0"},
		{"receive.autogc", "false"},
		{"core.logAllRefUpdates", "false"},
	}
	for _, kv := range settings {
		if _, err := s.runGit(dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	if _, err := s.runGit(dir, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch); err != nil {
		return err
	}
	return nil
}

// resolveCommit resolves rev to a full commit SHA, or "" when it does not exist.
func (s *Server) resolveCommit(dir, rev string) string {
	if rev == "" {
		return ""
	}
	out, err := s.runGit(dir, nil, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return out
}

// branchSHA returns the tip of a branch or "".
func (s *Server) branchSHA(dir, branch string) string {
	if branch == "" {
		return ""
	}
	return s.resolveCommit(dir, "refs/heads/"+branch)
}

// listRefs returns every ref under refs/heads and refs/tags (full name -> SHA).
func (s *Server) listRefs(dir string) map[string]string {
	out, err := s.runGit(dir, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
	refs := map[string]string{}
	if err != nil {
		return refs
	}
	for line := range strings.SplitSeq(out, "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok {
			refs[name] = sha
		}
	}
	return refs
}

// branches returns the branches of a repository (short name -> SHA).
func (s *Server) branches(dir string) map[string]string {
	out := map[string]string{}
	for ref, sha := range s.listRefs(dir) {
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			out[name] = sha
		}
	}
	return out
}

// refChange is a ref update; old or new is zeroSHA for creation or deletion.
type refChange struct {
	ref string
	old string
	new string
}

// diffRefs computes the changes between two ref snapshots, sorted by ref.
func diffRefs(before, after map[string]string) []refChange {
	var out []refChange
	for ref, sha := range after {
		if old, ok := before[ref]; !ok {
			out = append(out, refChange{ref: ref, old: zeroSHA, new: sha})
		} else if old != sha {
			out = append(out, refChange{ref: ref, old: old, new: sha})
		}
	}
	for ref, old := range before {
		if _, ok := after[ref]; !ok {
			out = append(out, refChange{ref: ref, old: old, new: zeroSHA})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ref < out[j].ref })
	return out
}

// identity is a git author or committer.
type identity struct {
	name  string
	email string
}

func identityEnv(author, committer identity) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + author.name,
		"GIT_AUTHOR_EMAIL=" + author.email,
		"GIT_COMMITTER_NAME=" + committer.name,
		"GIT_COMMITTER_EMAIL=" + committer.email,
	}
}

// commitTree creates a commit object.
func (s *Server) commitTree(dir, tree string, parents []string, message string, author, committer identity) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-F", "-")
	return s.runGit(dir, identityEnv(author, committer), strings.NewReader(message), args...)
}

// buildTree writes a tree starting from parent's tree (or an empty tree) with files written and paths deleted.
func (s *Server) buildTree(dir, parent string, files map[string]string, deletes []string) (string, error) {
	index := filepath.Join(dir, "scmserver-index-"+uuid.NewString())
	defer os.Remove(index) //nolint:errcheck // best-effort cleanup of a temporary index
	env := []string{"GIT_INDEX_FILE=" + index}
	if parent != "" {
		if _, err := s.runGit(dir, env, nil, "read-tree", parent); err != nil {
			return "", err
		}
	} else if _, err := s.runGit(dir, env, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
		blob, err := s.runGit(dir, nil, strings.NewReader(files[p]), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		if _, err := s.runGit(dir, env, nil, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+clean); err != nil {
			return "", err
		}
	}
	for _, p := range deletes {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
		if _, err := s.runGit(dir, env, nil, "update-index", "--force-remove", "--", clean); err != nil {
			return "", err
		}
	}
	return s.runGit(dir, env, nil, "write-tree")
}

// updateRef points ref at sha; old, when not empty, guards the previous value (zeroSHA = must not exist).
func (s *Server) updateRef(dir, ref, sha, old string) error {
	args := []string{"update-ref", ref, sha}
	if old != "" {
		args = append(args, old)
	}
	_, err := s.runGit(dir, nil, nil, args...)
	return err
}

// deleteRef deletes a ref if it exists.
func (s *Server) deleteRef(dir, ref string) {
	if s.resolveCommit(dir, ref) == "" {
		return
	}
	_, _ = s.runGit(dir, nil, nil, "update-ref", "-d", ref)
}

// isAncestor reports whether a is an ancestor of (or equal to) b.
func (s *Server) isAncestor(dir, a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	_, err := s.runGit(dir, nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// mergeTree computes the merged tree of base and head; conflict is true when they conflict.
func (s *Server) mergeTree(dir, base, head string) (tree string, conflict bool, err error) {
	out, err := s.runGit(dir, nil, nil, "merge-tree", "--write-tree", "--no-messages", base, head)
	if err != nil {
		if gitExitCode(err) == 1 {
			return "", true, nil
		}
		return "", false, err
	}
	tree, _, _ = strings.Cut(out, "\n")
	return strings.TrimSpace(tree), false, nil
}

// treeOf returns the tree of a commit.
func (s *Server) treeOf(dir, commit string) string {
	out, err := s.runGit(dir, nil, nil, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
	if err != nil {
		return ""
	}
	return out
}

// gitCommit is a commit as rendered in webhook payloads and REST responses.
type gitCommit struct {
	date        time.Time
	sha         string
	authorName  string
	authorEmail string
	message     string
	parents     []string
}

// logCommits returns up to limit commits reachable from after but not before, newest first.
func (s *Server) logCommits(dir, before, after string, limit int) []gitCommit {
	if after == "" || after == zeroSHA {
		return nil
	}
	rng := after
	if before != "" && before != zeroSHA && s.resolveCommit(dir, before) != "" {
		rng = before + ".." + after
	}
	out, err := s.runGit(dir, nil, nil, "log", "-n", strconv.Itoa(limit), "--format=%H%x00%P%x00%an%x00%ae%x00%aI%x00%B%x1e", rng)
	if err != nil {
		return nil
	}
	var commits []gitCommit
	for rec := range strings.SplitSeq(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		f := strings.SplitN(rec, "\x00", 6)
		if len(f) < 6 {
			continue
		}
		date, _ := time.Parse(time.RFC3339, f[4])
		commits = append(commits, gitCommit{
			sha: f[0], parents: strings.Fields(f[1]), authorName: f[2], authorEmail: f[3], date: date,
			message: strings.TrimRight(f[5], "\n"),
		})
	}
	return commits
}

// commitInfo returns a single commit, or false when it does not exist.
func (s *Server) commitInfo(dir, rev string) (gitCommit, bool) {
	sha := s.resolveCommit(dir, rev)
	if sha == "" {
		return gitCommit{}, false
	}
	commits := s.logCommits(dir, "", sha, 1)
	if len(commits) == 0 {
		return gitCommit{}, false
	}
	return commits[0], true
}

// firstMergeOnPath returns the first merge commit on the ancestry path head..tip, or "".
func (s *Server) firstMergeOnPath(dir, head, tip string) string {
	out, err := s.runGit(dir, nil, nil, "rev-list", "--ancestry-path", "--merges", "--reverse", head+".."+tip)
	if err != nil || out == "" {
		return ""
	}
	first, _, _ := strings.Cut(out, "\n")
	return strings.TrimSpace(first)
}

// addNote attaches a note under refs/notes/<ref> to sha.
func (s *Server) addNote(dir, ref, text, sha string) error {
	_, err := s.runGit(dir, identityEnv(defaultAuthor, defaultAuthor), nil, "notes", "--ref", ref, "add", "-f", "-m", text, sha)
	return err
}

// defaultAuthor is the author of admin commits without an explicit author.
var defaultAuthor = identity{name: "scmserver", email: "scmserver@example.com"}

// gitSuffixes are the URL suffixes served by git http-backend.
var gitSuffixes = []string{"/info/refs", "/git-upload-pack", "/git-receive-pack", "/HEAD"}

// splitGitPath splits a git smart HTTP path into the repository prefix and the service suffix.
func splitGitPath(path string) (prefix, suffix string, ok bool) {
	for _, sfx := range gitSuffixes {
		if p, found := strings.CutSuffix(path, sfx); found && strings.Trim(p, "/") != "" {
			return strings.Trim(p, "/"), sfx, true
		}
	}
	return "", "", false
}

// gitRepoFromPrefix finds the repository a git URL prefix names.
func (s *Server) gitRepoFromPrefix(p Provider, prefix string) *repo {
	prefix = strings.TrimSuffix(prefix, ".git")
	switch p {
	case AzureDevOps:
		parts := strings.Split(prefix, "/")
		if len(parts) != 4 || !strings.EqualFold(parts[2], "_git") {
			return nil
		}
		return s.findRepo(p, parts[0], parts[1], parts[3])
	case BitbucketDataCenter:
		parts := strings.Split(prefix, "/")
		if len(parts) != 3 || parts[0] != "scm" {
			return nil
		}
		return s.findRepo(p, parts[1], "", parts[2])
	default:
		i := strings.LastIndex(prefix, "/")
		if i <= 0 {
			return nil
		}
		return s.findRepo(p, prefix[:i], "", prefix[i+1:])
	}
}

// serveGit serves git smart HTTP for p.
func (s *Server) serveGit(w http.ResponseWriter, r *http.Request, p Provider, prefix, suffix string, rec *requestState) {
	rec.git = true
	pr, ok := s.gitPrincipal(p, r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="`+string(p)+`"`)
		writeText(w, http.StatusUnauthorized, "authentication required")
		return
	}
	rec.principal = pr.name
	rp := s.gitRepoFromPrefix(p, prefix)
	if rp == nil {
		writeText(w, http.StatusNotFound, "repository not found")
		return
	}
	push := suffix == "/git-receive-pack"
	var before map[string]string
	if push {
		rp.gitMu.Lock()
		defer rp.gitMu.Unlock()
		before = s.listRefs(rp.dir)
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + rp.rel + suffix
	r2.URL.RawPath = ""
	h := &cgi.Handler{
		Path: s.gitPath,
		Args: []string{"http-backend"},
		Dir:  s.dataDir,
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.dataDir,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=" + pr.name,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
		},
		InheritEnv: []string{"PATH", "HOME", "LANG", "TMPDIR"},
		Logger:     log.New(io.Discard, "", 0),
		Stderr:     io.Discard,
	}
	h.ServeHTTP(w, r2)
	if push {
		changes := diffRefs(before, s.listRefs(rp.dir))
		if len(changes) > 0 {
			s.processRefChanges(rp, changes, pr.name)
		}
	}
}
