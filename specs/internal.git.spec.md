---
specmd: 1
id: internal.git
title: Git CLI operations on per-identity bare partial clones
package: github.com/argoproj-labs/gitops-promoter/internal/git
dir: internal/git
implements:
  - internal/git/git.go
  - internal/git/catfile.go
generated: []
tests:
  - internal/git/catfile_test.go
  - internal/git/concurrency_test.go
  - internal/git/export_test.go
  - internal/git/git_test.go
  - internal/git/notes_test.go
  - internal/git/restore_test.go
test_cmd: go test ./internal/git/
depends_on:
  - api.v1alpha1
  - internal.metrics
  - internal.scms
  - internal.types.constants
  - internal.utils.gitpaths
---

## Purpose

All git access of the promoter. The package shells out to the `git` CLI (never a Go git library)
against a **bare partial clone** that is private to one caller *identity* (usually a
ChangeTransferPolicy's `namespace/name`). It resolves branch tips, reads commit metadata,
trailers and `hydrator.metadata` files, detects merge conflicts, builds "ours" merges, reads and
writes two git-notes refs (hydrator metadata and promotion history), and implements the
RestoreActiveCommit restore. Used by the ChangeTransferPolicy, ChangeTransferPolicyHistory,
GitCommitStatus, RestoreActiveCommit controllers and the web server.

## Concepts

- **gap**: the `scms.GitOperationsProvider` passed in. `gap.GetGitHttpsRepoUrl(*repo)` is the remote
  URL (in tests: a local path, a `file://` URL, or an arbitrary string). `GetUser`/`GetToken` supply
  credentials. It MAY also implement `scms.GitHTTPHeaderProvider`.
- **clone**: a bare repository in a fresh temp directory, registered in [[internal.utils.gitpaths]]
  under `gitpaths.Key{RepoURL: gap.GetGitHttpsRepoUrl(*repo), Identity: identity}`.
- **tracking ref** of branch `B`: `refs/remotes/origin/B` (`TrackingRef(B)`). **branch ref**: `refs/heads/B`.
  Every git command that reads a branch of the clone (rev-parse, merge-tree, commit-tree, read-tree,
  ls-tree, tree lookups) MUST name it by the **full** tracking ref, never the short `origin/B`: git
  resolves `origin/B` to a tag `refs/tags/origin/B` before the remote-tracking ref, and anyone who can
  push a tag could create one. Fetches never bring tags into the clone (`--no-tags`).
- **remote snapshot**: per-instance map full-ref-name → remote SHA (`""` = probed and absent),
  filled by `SnapshotRemoteRefs`.
- **local ref cache**: per-instance map full-ref-name → local SHA (`""` = absent).
- **commit cache / blob cache / history-note cache**: per-instance maps (an instance lives for one
  reconcile). Commit and note caches are keyed by the **lowercase** SHA; the blob cache by the request
  string `<rev>:<path>`.
- **promotion trailers** of a commit: its history note if that parses to a non-empty map, otherwise its
  commit-message trailers (see B44).
- **restore commit**: a commit carrying `Promoter-restored-from` (constant
  `constants.TrailerRestoredFrom`).

## API

```go
package git

import (
	"context"
	"io"
	"regexp"
	"time"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// EnvironmentOperations operates on one identity's clone. Not safe for concurrent use within an
// identity (callers serialize); distinct identities are independent. Fields are unexported (gap,
// repo, identity, and the per-instance caches listed in Concepts).
type EnvironmentOperations struct{ /* unexported fields only */ }

// HydratorMetadata is an alias (not a new type) of v1alpha1.HydratorMetadata.
type HydratorMetadata = v1alpha1.HydratorMetadata

const HydratorNotesRef = "refs/notes/hydrator.metadata"
const PromoterHistoryNotesRef = "refs/notes/promoter.history"

// MaxHydratorNoteFirstParentWalk is the default maxAncestors for FindMatchingHydratorNote.
const MaxHydratorNoteFirstParentWalk = 32

// NewEnvironmentOperations returns an instance with empty caches. Does no I/O (B1).
func NewEnvironmentOperations(gitRepo *v1alpha1.GitRepository, gap scms.GitOperationsProvider, identity string) *EnvironmentOperations

func (g *EnvironmentOperations) ClonePath() string                       // B2
func (g *EnvironmentOperations) CloneRepo(ctx context.Context) error     // B3–B6
func (g *EnvironmentOperations) RemoveClone() error                      // B7

func (g *EnvironmentOperations) SnapshotRemoteRefs(ctx context.Context, branches ...string) error // B10
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) // B12
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error // B11

func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) // B20
func (g *EnvironmentOperations) GetShaMetadataFromGit(ctx context.Context, sha string) (v1alpha1.CommitShaState, error)              // B18
func (g *EnvironmentOperations) GetTrailers(ctx context.Context, sha string) (map[string][]string, error)                         // B19
func (g *EnvironmentOperations) LoadCommits(ctx context.Context, shas ...string) error                                            // B16
func (g *EnvironmentOperations) LoadCommitAndMetadataBlobs(ctx context.Context, activePath string, shas ...string) error           // B21
func (g *EnvironmentOperations) LoadHistoryNotes(ctx context.Context, shas ...string) error                                       // B33

func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error)                 // B24
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error               // B26
func (g *EnvironmentOperations) MergeWithOursStrategyForPath(ctx context.Context, proposedBranch, activeBranch, activePath string) error // B27
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error)        // B28
func (g *EnvironmentOperations) CommitIsAncestor(ctx context.Context, ancestor, descendant string) (bool, error)                    // B29
func (g *EnvironmentOperations) GetCommitParents(ctx context.Context, sha string) ([]string, error)                                // B30
func (g *EnvironmentOperations) CommitExists(ctx context.Context, sha string) bool                                                 // B31

func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error                                                             // B34
func (g *EnvironmentOperations) PromotionHistoryNotesMatchSnapshot(ctx context.Context) (bool, error)                             // B36
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error)                       // B37
func (g *EnvironmentOperations) FindMatchingHydratorNote(ctx context.Context, startSha, expectedDrySha string, maxAncestors int) (*HydratorMetadata, error) // B38
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error)                      // B39
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error                // B40

func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) // B45–B55
func (g *EnvironmentOperations) CommitIsRestore(ctx context.Context, sha string) (bool, error)                                    // B56
func (g *EnvironmentOperations) RestoreBlockState(ctx context.Context, sha, activePath string) (RestoreBlock, error)              // B57
func (g *EnvironmentOperations) UnblockRestore(ctx context.Context, restoreSha string, at time.Time) (bool, error)                 // B58

// TrackingRef returns "refs/remotes/origin/" + branch, the full name of the clone's remote-tracking ref
// for branch (see Concepts). Callers pass it to GetRevListFirstParent.
func TrackingRef(branch string) string

// SanitizeReferences clears invalid Sha / RepoURL fields of hydrator.metadata references in place and
// returns the same slice (B59).
func SanitizeReferences(ctx context.Context, refs []v1alpha1.RevisionReference) []v1alpha1.RevisionReference

// LsRemote resolves branch names to SHAs with one `git ls-remote` of their full ref names (B13). Uses no clone.
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error)

// AddTrailerToCommitMessage appends "key: value" with `git interpret-trailers` (B42). Uses no clone.
func AddTrailerToCommitMessage(ctx context.Context, commitMessage, trailerKey, trailerValue string) (string, error)

// ParseTrailersFromMessage parses trailers with `git interpret-trailers --only-trailers` (B43). Uses no clone.
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error)

// MalformedHydratorMetadataError: a hydrator.metadata blob exists but is not valid JSON (B20).
type MalformedHydratorMetadataError struct {
	Err error
	// Revision is the revision the blob was read from (the sha argument as given).
	Revision string
	// Path is the blob path, e.g. "hydrator.metadata" or "apps/x/hydrator.metadata".
	Path string
}

func (e *MalformedHydratorMetadataError) Error() string // E3
func (e *MalformedHydratorMetadataError) Unwrap() error // returns Err

// RestoreResult is what RestoreActiveBranch observed and wrote (B45–B55).
type RestoreResult struct {
	ActiveSha     string
	BlockedDrySha string
	Unchanged     bool
}

// RestoreBlock is what RestoreBlockState observed (B57).
type RestoreBlock struct {
	BlockedDrySha string
	RestoredFrom  string
	IsRestore     bool
	Unblocked     bool
}

// RestoreAlreadyReleasedError: the active tip already restores TargetSha and its history note
// already carries Promoter-restore-unblocked-at (B53). Returned as a pointer.
type RestoreAlreadyReleasedError struct {
	ActiveTip string
	TargetSha string
}

func (e *RestoreAlreadyReleasedError) Error() string // E8

// ---- unexported identifiers that the held-out export_test.go aliases (exact names and types) ----

// gitBin is the path of the git executable from exec.LookPath("git"); panics if git is not found.
// All git subprocesses run this path. It MUST be set by the variable's own initializer
// (e.g. `var gitBin = mustLookPathGit()`), NOT inside an init() func: the held-out
// export_test.go copies it with `var GitBin = gitBin`, and Go initializes package-level
// variables before running init() funcs, so an init()-assigned value would be seen as "".
var gitBin string = mustLookPathGit()

// fullObjectID matches a complete lowercase SHA-1 or SHA-256 object ID:
// `^(?:[0-9a-f]{40}|[0-9a-f]{64})$`. Same rule as gitBin: initialize it in its declaration.
var fullObjectID *regexp.Regexp = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// gitChildEnv builds the complete environment for a git subprocess (B8).
func gitChildEnv(user, token string, extraEnv []string) []string

// gitHTTPHeaderEnv returns env entries that set http.<urlPrefix>.extraHeader (B9).
func gitHTTPHeaderEnv(urlPrefix, header string) []string

// runCmdWithEnv runs `git <args...>` in directory with gitChildEnv(user, token, extraEnv) plus the
// optional header env; returns stdout, stderr, error (B8, B9, E1).
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error)

// parseCommitLogOutput parses the commit batch output (B14).
func parseCommitLogOutput(stdout string) (map[string]commitObject, error)

// parseCatFileBatch parses `git cat-file --batch` output for the given requests, in order (B15).
func parseCatFileBatch(r io.Reader, requests []string) (map[string]blobObject, error)

// parseNotesLogOutput parses `%H%x00%N` batch output into sha -> raw note text (B32).
func parseNotesLogOutput(stdout string) (map[string]string, error)

// commitObject is one parsed commit. The field names and types are fixed: export_test.go defines
// `func (c commitObject) Trailers() map[string][]string { return c.trailers }`, and tests read
// .State and .Message.
type commitObject struct {
	trailers map[string][]string // never nil once parsed
	Message  string
	State    v1alpha1.CommitShaState
}

// blobObject is one cat-file result; tests read .Data and .Missing.
type blobObject struct {
	Data    []byte
	Missing bool
}
```

## Behavior

### Process and environment

- **B0** The held-out `export_test.go` (package `git`) declares
  `var (GitChildEnv = gitChildEnv; GitHTTPHeaderEnv = gitHTTPHeaderEnv; GitBin = gitBin;
  ParseCommitLogOutput = parseCommitLogOutput; ParseCatFileBatch = parseCatFileBatch;
  ParseNotesLogOutput = parseNotesLogOutput; FullObjectID = fullObjectID; RunCmdWithEnv = runCmdWithEnv)`
  and a method `Trailers()` on `commitObject`. Non-test files MUST therefore declare the unexported
  names in the API block with exactly those types, and MUST NOT declare any of those exported alias
  names nor a `Trailers` method on `commitObject`.
- **B1** `NewEnvironmentOperations` MUST NOT touch disk, network or git. All caches start empty.
- **B2** `ClonePath` returns `gitpaths.Get(key)` for this instance's key (see Concepts), `""` when no
  clone is registered. Two instances with the same repo URL and identity share one clone; different
  identities MUST get different clones.
- **B8** Every git subprocess (except `interpret-trailers`, B42/B43) is started as
  `exec.CommandContext(ctx, gitBin, args...)` with `cmd.Dir = directory` (empty = process cwd),
  stdin from the caller (nil = no input) and `cmd.Env` set to exactly
  `gitChildEnv(user, token, extraEnv)` (+ B9). `user`/`token` come from `gap.GetUser(ctx)` /
  `gap.GetToken(ctx)` called **before** the process starts; an error from either is returned as
  `failed to get user: <err>` / `failed to get token: <err>` (wrapped) and no process runs.
  `gitChildEnv` returns, in this order:
  1. `GIT_ASKPASS=promoter_askpass.sh`
  2. `GIT_USERNAME=<user>`
  3. `GIT_PASSWORD=<token>`
  4. `PATH=<os.Getenv("PATH")>`
  5. `GIT_TERMINAL_PROMPT=0`
  6. for each key of `HTTPS_PROXY, https_proxy, HTTP_PROXY, http_proxy, NO_PROXY, no_proxy,
     GIT_SSL_CAINFO, SSL_CERT_FILE` (this order) whose process value is non-empty: `KEY=value`
     (unset/empty keys are omitted entirely);
  7. the `extraEnv` entries, in order (so they come after `GIT_ASKPASS=...`).
  Nothing else from the process environment is inherited (no HOME; hence B4's `[user]` section).
- **B9** WHEN gap also implements `scms.GitHTTPHeaderProvider` THEN `GetGitHTTPHeader(ctx)` is called
  (error → `failed to get git HTTP header: <err>`); when the returned header is non-empty the env
  additionally gets `gitHTTPHeaderEnv(urlPrefix, header)`, which is exactly
  `["GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.<urlPrefix>.extraHeader", "GIT_CONFIG_VALUE_0=<header>"]`.
  An empty header adds nothing (so no Authorization header is sent). The header MUST NOT appear in argv.

### Clone

- **B3** `CloneRepo`: no-op returning nil when `ClonePath() != ""`. Otherwise create a directory with
  `os.MkdirTemp("", "*")` (i.e. under `$TMPDIR`), initialise it (B4), and only on success register
  it with `gitpaths.Set(key, dir)`. Records metric `clone` (X1).
- **B4** Initialisation, in `dir`:
  1. `git init --bare`
  2. `git config remote.origin.url <url>` — the URL is passed as one argv element so that git does the
     quoting; a URL containing quotes/newlines/`[section]` text MUST be stored verbatim as
     `remote.origin.url` and MUST NOT create any other config key (e.g. `core.hooksPath`).
  3. append to `<dir>/config` exactly these keys (fixed text, no subprocess needed):
     ```
     [remote "origin"]
     	promisor = true
     	partialclonefilter = blob:none
     [extensions]
     	partialClone = origin
     [user]
     	name = GitOps Promoter
     	email = GitOpsPromoter@argoproj.io
     ```
  No `remote.origin.fetch` refspec is configured, and nothing is fetched: after `CloneRepo` no branch
  ref and no commit of the remote exists in the clone. Later fetches therefore download commits and
  trees but no blobs (blobs arrive lazily through the promisor remote when read; lazy fetch MUST NOT be
  disabled).
- **B5** WHEN any step of B4 fails (including the credential lookup of B8) THEN the directory MUST be
  removed (`os.RemoveAll`), nothing is registered (`ClonePath()` stays `""`), and the error is
  returned. The error contains the cause (e.g. the `GetUser` error text); when the git command wrote
  stderr, the returned error is the underlying exec error **without** the stderr text
  (`git init --bare failed: <cause>`, `git config remote.origin.url failed: <cause>`). If removing the
  directory fails too, that is appended: `<err> (failed to remove incomplete clone "<dir>": <rmErr>)`.
- **B6** `CloneRepo` is idempotent per identity; it never clones a second time while a path is registered.
- **B7** `RemoveClone`: when `ClonePath()==""` return nil. Otherwise `gitpaths.Delete(key)` first, then
  `os.RemoveAll(path)` (error → `failed to remove clone "<path>": <err>`). Afterwards `ClonePath()` is
  `""` and a second call returns nil.

### Branches and remote probing

- **B10** `SnapshotRemoteRefs(branches...)`: one `git ls-remote <url> refs/heads/<b>... refs/notes/hydrator.metadata refs/notes/promoter.history`
  (run with directory `""`; URL from gap, **not** the clone's `origin`). Parse lines `sha\tref`; keep
  only exact matches of the requested ref names; every requested ref is recorded, `""` when absent.
  Merge into the remote snapshot (overwriting). On ls-remote error return it and leave the snapshot
  unchanged. Then, when a clone exists, best-effort read the matching local refs
  (`refs/remotes/origin/<b>...`, both notes refs) into the local ref cache (errors ignored).
- **B10a** Local ref reads (internal): refs not already in the local ref cache are read with one
  `git for-each-ref --format=%(objectname) %(refname) <refs...>` in the clone; exact name matches only;
  missing refs cached as `""`. Without a clone: error `no repo path found for repo "<repo.Name>"`.
  Every operation that changes a local ref (fetch of a branch or notes ref, notes add, update-ref -d)
  MUST drop that ref from the local ref cache.
- **B11** `FetchBranch(b)`: `git fetch --no-tags origin +refs/heads/<b>:refs/remotes/origin/<b>` in the clone (the
  explicit destination is required because there is no fetch refspec; `--no-tags` because with a
  destination git would otherwise also fetch every tag pointing into the branch). Fetches only that
  branch; after it `git for-each-ref refs/tags` in the clone is empty even when the remote has a tag
  named `origin/<b>`.
  Drops the tracking ref from the local ref cache. Metric `fetch`. Error →
  `failed to fetch branch "<b>": <err>` where `<err>` includes git's stderr (E1) — so a missing branch
  yields a message containing both `failed to fetch branch` and git's `couldn't find remote ref`.
- **B12** `GetBranchSha(b, lastKnownHydratedSha)` returns the tip SHA of `origin/<b>`:
  1. No clone → E2.
  2. `remoteSha` = snapshot entry for `refs/heads/<b>` if present. If not present **and**
     `lastKnownHydratedSha != ""`, probe with `LsRemote(ctx, gap, repo, b)` and use its value; a probe
     error is ignored (falls through to fetch). If not present and the hint is empty, do not probe.
  3. If `remoteSha != ""` and the local `refs/remotes/origin/<b>` equals it → return `remoteSha`
     **without fetching** (the hint's value itself is never compared; only the clone's own ref).
  4. Otherwise `FetchBranch(b)` (its error is returned as is), then `git rev-parse --verify refs/remotes/origin/<b>`
     (error → `failed to get SHA for branch "<b>": <err>`) and return the trimmed output. A tag named
     `origin/<b>` on the remote (pointing at any commit) MUST NOT change the result.
  Consequences tests rely on: with an empty hint and no snapshot entry a real fetch always runs; a
  snapshot entry `""` (branch absent) falls back to a real fetch whose error contains
  `couldn't find remote ref`; once the remote moved past the local ref, a fetch is attempted.
- **B13** `LsRemote(gap, repo, branches...)`: one `git ls-remote <url> refs/heads/<b1> refs/heads/<b2>...`
  (full ref names, no `--heads`; directory `""`; metric `ls-remote`; git error returned as is, E1). Output
  lines `sha\tref` are parsed after trimming the whole output; lines without a tab are skipped; only refs
  that **exactly** equal a requested full ref name are kept (ls-remote matches patterns against the tail
  of ref names, so `environment/prod` would otherwise also select `team/environment/prod`). Each
  requested branch whose ref was not matched is missing; when any is missing return
  `missing branches: [<b1>, <b2>] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)`
  listing the missing branches in argument order joined by `", "`. Otherwise return branch→sha (keys are
  the branch names as given). E.g. with remote branches `environment/development` and
  `team/environment/development`, `LsRemote(..., "environment/development")` →
  `{environment/development: <its sha>}`; with only `team/environment/prod`,
  `LsRemote(..., "environment/prod")` → `missing branches: [environment/prod] ...`.

### Commit, blob and note batches

- **B14** Commit batch: requests are fed on stdin (one SHA per line, trailing newline) to
  `git log --no-walk=unsorted --stdin -z --pretty=format:%H%x00%an%x00%cI%x00%s%x00%b%x00%B%x00%(trailers:only)`.
  NUL is used as the separator because git cannot store NUL in a message; other control bytes such as
  `\x1f` MUST survive. `parseCommitLogOutput`: `""` → empty non-nil map, nil error. Otherwise split
  the whole string on `\x00` keeping empty fields; if the field count is not a multiple of 7 →
  `expected a multiple of 7 fields in git log output, got <n>`. Each 7-tuple
  (sha, author, cI, subject, body, message, trailers) becomes `commitObject{State: CommitShaState{Sha:
  sha, CommitTime: metav1.Time{time.Parse(RFC3339, cI)}, Author: author, Subject: subject, Body:
  strings.TrimSpace(body)}, Message: message (untrimmed), trailers: parseTrailerLines(trailers)}` keyed
  by sha. A bad time → `parse committer time "<cI>" for commit "<sha>": <err>`. The parsed time keeps
  the offset given (e.g. `-04:00`).
- **B14a** Trailer-line parsing (used by B14 and B43): trim the whole text, split on `\n`; for each line
  cut at the **first** `:`; lines without `:` are skipped; key and value are `TrimSpace`d; values are
  appended in order (repeated keys accumulate). Result is never nil (empty map when no trailers).
  Example: `Promoter-Description: "a: b"` → key `Promoter-Description`, value `"a: b"`.
- **B15** Blob batch: requests (`<rev>:<path>`, one per line, trailing newline) are fed to
  `git cat-file --batch`. `parseCatFileBatch` reads, for each request in order, one header line: a
  header ending in ` missing` → `blobObject{Missing: true}`; otherwise the header MUST have exactly 3
  space-separated fields (`<oid> <type> <size>`) (else `invalid cat-file header "<h>"`; bad size →
  `invalid cat-file size ...`), then exactly `<size>` bytes are the Data, then one terminator byte is
  discarded. Results are keyed by the request string (not the header oid). Errors:
  EOF before a header → `unexpected end of cat-file output after <i> of <n> objects: <err>`;
  short content → `truncated cat-file object "<req>": expected <size> bytes: <err>`;
  no terminator → `missing terminator after cat-file object "<req>": <err>`.
  Size 0 yields empty Data.
- **B16** `LoadCommits(shas...)`: no clone → E2. Otherwise best-effort prefetch: lowercase each SHA,
  skip empty, already cached and duplicates, and run one commit batch (B14) containing only the
  remaining SHAs that match `fullObjectID` (others such as `--all` are never sent to git). Any batch
  failure (git exits non-zero when one SHA is absent; parse error) is logged and **ignored**:
  `LoadCommits` still returns nil. Parsed records are added to the commit cache.
- **B17** Single commit lookup (internal `getCommit`): key = lowercase SHA; cache hit → return it.
  Key not matching `fullObjectID` → error `refusing to look up commit "<sha>": not a full git object ID`.
  Otherwise run the batch for that one SHA (failure → `git log failed: <err>`); no record →
  `git log did not return a record for commit "<sha>"`.
- **B18** `GetShaMetadataFromGit(sha)`: no clone → E2; returns `getCommit(sha).State`; error wrapped as
  `failed to get commit metadata for hydrated SHA "<sha>": <err>`. `State.Sha` is always the
  lowercase full SHA (uppercase input resolves). Author/Subject/Body/CommitTime equal what
  `git show -s --format=%an / %s / %b (trimmed) / %cI` prints (multi-line subjects are folded by git's
  `%s`). Repeated reads return equal values from the cache.
- **B19** `GetTrailers(sha)`: no clone → E2; returns the cached commit's trailers map (from B14's
  `%(trailers:only)` field, no extra process); error wrapped as
  `failed to get commit message for sha "<sha>": <err>`. Callers MUST be able to treat the returned
  map as read-only; this package MUST copy it before adding keys (B50, B58).
- **B20** `GetShaMetadataFromFile(sha, activePath)`: no clone → E2. Path = `hydrator.metadata` when
  activePath is `""`, else `path.Join(activePath, "hydrator.metadata")`. Read blob `<sha>:<path>`
  through the blob cache (one-request batch on miss; batch error → `git cat-file --batch failed: <err>`).
  - Missing blob: if the commit is in the commit cache or `CommitExists(sha)` → return zero
    `CommitShaState` and nil (path absent from tree degrades gracefully). Otherwise error
    `failed to read hydrator.metadata from commit "<sha>": blob "<sha>:<path>" is missing` (an
    unknown revision is NOT a missing path and NOT a `MalformedHydratorMetadataError`).
  - Present but not JSON for `HydratorMetadata` → `&MalformedHydratorMetadataError{Revision: sha,
    Path: <path>, Err: <json error>}`.
  - Otherwise `CommitShaState{Sha: DrySha, CommitTime: Date, RepoURL: strings.TrimSuffix(gap URL, ".git"),
    Author, Subject, Body, References: SanitizeReferences(ctx, file.References)}` (RepoURL comes from gap,
    never from the file; invalid reference fields are cleared by B59, the reference items are kept).
- **B21** `LoadCommitAndMetadataBlobs(activePath, shas...)`: no clone → E2. One blob batch for
  `<sha>:<metadata path>` of every non-empty sha (uncached, deduplicated); a batch error IS returned
  (cat-file reports missing objects inline and exits 0). Then the best-effort commit prefetch of B16.
- **B22** Blob batches skip empty, cached and duplicate requests; nothing to do → no process.

### Conflicts and merges

- **B24** `HasConflict(proposed, active)`: read local `refs/remotes/origin/<active>` and
  `refs/remotes/origin/<proposed>` tips from the local ref cache; when both are non-empty use those SHAs as
  revisions and key a **process-wide** memo by `(repo URL, activeSha, proposedSha)`; a memo hit returns
  without running git. Otherwise use revisions `refs/remotes/origin/<active>` and
  `refs/remotes/origin/<proposed>` (no memo). Run
  `git merge-tree --write-tree <activeRev> <proposedRev>`:
  - exit 0 → false;
  - failure with stderr containing `refusing to merge unrelated histories` → true;
  - failure with stdout containing `CONFLICT` → true;
  - other failure → `failed to run merge-tree for branches "<active>" and "<proposed>": <err>`.
  Results (true/false, not errors) are stored in the memo when a key exists. Requires both branches
  to have been fetched earlier (e.g. by GetBranchSha). A root `hydrator.metadata` changed differently
  on both sides is an ordinary content conflict (true).
- **B25** The memo is bounded at 4096 entries; when full it is cleared before inserting. It MUST be safe
  for concurrent use.
- **B26** `MergeWithOursStrategy(proposed, active)`: tree = `git rev-parse refs/remotes/origin/<proposed>^{tree}`
  (error → `failed to resolve tree for branch "<proposed>": <err> (stderr: <stderr>)`); commit =
  `git commit-tree <tree> -p refs/remotes/origin/<proposed> -p refs/remotes/origin/<active> -m "Merge <active> into <proposed> (ours)"`
  (error → `failed to create 'ours' merge commit for branch "<proposed>": <err>`); then
  `git push origin <commit>:refs/heads/<proposed>` (error →
  `failed to push merged branch "<proposed>": <err> (stderr: <stderr>)`). After the push attempt
  (success or not) drop `refs/heads/<proposed>` from the remote snapshot and
  `refs/remotes/origin/<proposed>` from the local ref cache. The clone's `origin/<proposed>` is NOT
  updated by the push (it moves on the next fetch). A tag named `origin/<proposed>` MUST NOT change the
  first parent or the tree (they are the proposed branch's).
- **B27** `MergeWithOursStrategyForPath(proposed, active, activePath)`: tree = overlay (B27a) of base
  `refs/remotes/origin/<active>` with source `refs/remotes/origin/<proposed>` at `activePath` (error →
  `failed to build path-scoped tree for branch "<proposed>": <err>`); commit-tree with parents
  `[refs/remotes/origin/<proposed>, refs/remotes/origin/<active>]` (that order) and message `Resolve conflicts for <activePath>`
  (error → `failed to create path-scoped merge commit for branch "<proposed>": <err>`); push and cache
  invalidation exactly as B26. Result: inside activePath the proposed content wins (including files
  deleted on proposed), outside it the active tree is kept unchanged (including root `hydrator.metadata`).
  Afterwards the proposed branch merges cleanly into active.
- **B27a** Overlay tree (internal, also used by B47): create a temp file `os.CreateTemp("", "promoter-index-*")`
  as a throwaway index, removed afterwards; with extra env `GIT_INDEX_FILE=<tmp>`:
  `git read-tree <base>`; `git rm -r -f --cached --ignore-unmatch -- :(literal)<path>`;
  `git ls-tree <source> -- :(literal)<path>` (without the index env); if its output is non-empty,
  `git read-tree -i --prefix=<path>/ <source>:<path>`; then `git write-tree` → tree SHA (trimmed).
  The clone has no work tree; nothing may check out, reset or create one.
- **B28** `GetRevListFirstParent(rev, n)`: `git rev-list --first-parent --max-count=<n> <rev>`; empty
  output → nil; else the lines. Error → `failed to get rev-list first parent for "<rev>": <err>`.
- **B29** `CommitIsAncestor(a, d)`: returns false,nil when either is `""` or `a == d` (a commit is not its
  own ancestor here). Else `git merge-base --is-ancestor a d`: exit 0 → true; exit code 1 → false;
  other failures → `failed to check whether "<a>" is an ancestor of "<d>": <err>`.
- **B30** `GetCommitParents(sha)`: `git log -1 --format=%P <sha>` → `strings.Fields` (first parent
  first). Error → `failed to get parents for sha "<sha>": <err> (stderr: <stderr>)`.
- **B31** `CommitExists(sha)`: false when no clone; else `git cat-file -e <sha>^{commit}` succeeds.

### Notes

- **B32** Notes batch: stdin as in B14 to
  `git log --no-walk=unsorted --stdin -z --no-notes --notes=refs/notes/promoter.history --pretty=format:%H%x00%N`.
  `parseNotesLogOutput`: `""` → empty non-nil map; split on `\x00` keeping empty fields; odd count →
  `expected a multiple of 2 fields in git log notes output, got <n>`; pairs (sha, raw note text,
  untrimmed, `""` = no note). Example: `"abc\x00{\"a\":[\"b\"]}\n\x00def\x00"` →
  `{abc: "{\"a\":[\"b\"]}\n", def: ""}`.
- **B33** `LoadHistoryNotes(shas...)`: no clone → E2. Lowercase, skip already-cached, duplicates and
  non-`fullObjectID` keys; nothing left → nil. Run one notes batch; on git or parse failure log and
  return nil (best effort). Store every pair in the history-note cache (including `""` entries for
  commits without a note). Later `GetHistoryNote` for those SHAs (any case) MUST be served from the
  cache even if the local notes ref is deleted afterwards.
- **B34** `FetchNotes`: for each of `[HydratorNotesRef, PromoterHistoryNotesRef]` take the remote tip
  from the snapshot when present and **consume** (delete) that snapshot entry; refs not in the snapshot
  are probed together with one ls-remote (as B10, from gap URL). If that probe fails, fetch both refs
  unconditionally (B35) and return. Otherwise compare with local refs (B10a), per ref in that order:
  remote `""` → if the local ref exists, delete it (B35a), then continue; remote == local → skip
  (no fetch); else fetch (B35). Each ref is fetched in its own `git fetch` invocation.
- **B35** Fetch one notes ref: `git fetch --no-tags origin +<ref>:<ref>` (forced); drop from local ref cache.
  Failure whose stderr contains `couldn't find remote ref` → treat as absent: delete local ref (B35a),
  metric success. Other failure → metric failure and error `failed to fetch git notes for ref "<ref>": <err>`.
  Metric `fetch-notes`.
- **B35a** Delete local notes ref: `git update-ref -d <ref>` (succeeds when absent); drop from local
  ref cache; when ref is PromoterHistoryNotesRef also clear the whole history-note cache. Error →
  `failed to delete local notes ref "<ref>": <err> (stderr: <stderr>)`. This guarantees a note whose
  push failed (remote ref absent) does not read as written after the next FetchNotes, whether the
  remote state came from a fresh probe or from a snapshot.
- **B36** `PromotionHistoryNotesMatchSnapshot`: false,nil when `PromoterHistoryNotesRef` is not in the
  snapshot (no snapshot yet, or consumed); else local tip == snapshot tip (both `""` match). Does NOT
  consume the snapshot entry.
- **B37** `GetHydratorNote(sha)`: no clone → E2. `git notes --ref=refs/notes/hydrator.metadata show <sha>`;
  failure whose lowercased stderr contains `no note found` → nil,nil; other failure →
  `failed to read git note for sha "<sha>": <err>`. Output trimmed and JSON-decoded into
  `HydratorMetadata`; invalid JSON → nil,nil.
- **B38** `FindMatchingHydratorNote(start, expectedDry, max)`: tip note (B37) non-nil → return it
  (even when its DrySha differs from expectedDry). If expectedDry is `""` → nil. Else list noted
  objects with `git notes --ref=refs/notes/hydrator.metadata list` (lines `<noteOid> <objectOid>`;
  error → `failed to list notes in "<ref>": <err> (stderr: ...)`); empty → nil. Else
  `GetRevListFirstParent(start, max)` and, in order, skip `start` and commits without a note; return
  the first note whose `DrySha == expectedDry`; none → nil,nil.
- **B39** `GetHistoryNote(sha)`: no clone → E2. Text = history-note cache entry for lowercase sha if
  present, else `git notes --ref=refs/notes/promoter.history show <sha>` (no-note stderr → nil,nil;
  other failure → `failed to read history note for sha "<sha>": <err>`). Blank text → nil,nil.
  JSON-decode the trimmed text into `map[string][]string`; invalid JSON → nil,nil (not an error).
- **B40** `SetHistoryNote(sha, payload)`: no clone → E2. `json.Marshal(payload)`. Up to 3 attempts:
  1. fetch PromoterHistoryNotesRef (B35; its error is returned immediately);
  2. `git notes --ref=refs/notes/promoter.history add -f -m <json> <sha>` (overwrite: idempotent);
     drop the ref from the local ref cache and the lowercase sha from the history-note cache;
     failure → `failed to add history note for sha "<sha>": <err>`;
  3. `git push origin refs/notes/promoter.history:refs/notes/promoter.history` (metric `push-notes`);
     success → drop the ref from the remote snapshot and return nil.
  A failed push whose stderr contains any of `non-fast-forward`, `fetch first`, `[rejected]`,
  `cannot lock ref`, `remote rejected` is retried after sleeping `wait.Jitter(attempt*50ms, 1.0)`
  (abort with the ctx error if ctx is done); other push failures return
  `failed to push history note for sha "<sha>": <err>` at once. After 3 rejected attempts:
  `failed to push history note after 3 attempts: <last error>`. Because each attempt re-fetches the
  remote ref before adding, two clones writing notes for different commits both end up on the remote.
- **B41** Notes are written from the clone's own notes ref only via B40; reads never push.
- **B42** `AddTrailerToCommitMessage(msg, key, value)`: run `gitBin interpret-trailers --trailer "<key>: <value>"`
  with msg on stdin (no special env, no clone); return trimmed stdout. Error →
  `failed to run git interpret-trailers: <err> (stderr: <stderr>)`.
- **B43** `ParseTrailersFromMessage(msg)`: `gitBin interpret-trailers --only-trailers` with msg on stdin;
  stdout parsed by B14a. Error → `failed to run git interpret-trailers: <err>`.
- **B44** Promotion trailers of `sha` (internal): `GetHistoryNote(sha)`; if the result has length 0
  (absent, blank, invalid JSON, or `{}`) use `GetTrailers(sha)`. A note that parses to a non-empty map
  is used as-is even when it lacks a key.

### Restore (RestoreActiveCommit)

- **B45** `RestoreActiveBranch(A, activePath, T)`: no clone → E2. Steps, in order:
  1. `SnapshotRemoteRefs(A)` (error only logged).
  2. `activeTip = GetBranchSha(A, "")` (error returned).
  3. Ensure T is in A's history: `git cat-file -e T^{commit}` must succeed, else E5. If `T != activeTip`
     then `CommitIsAncestor(T, activeTip)` must be true (its error returned), else E6.
  4. `FetchNotes` (error → `failed to fetch git notes: <err>`), then `LoadHistoryNotes(activeTip, T)`
     (error → `failed to prefetch history notes: <err>`).
  5. `wantTree` = `git rev-parse --verify T^{tree}` when activePath is `""`; else the overlay (B27a) of
     base `refs/remotes/origin/<A>` with source T at activePath (only activePath changes; the rest of the active tree
     is kept). `tipTree` = `git rev-parse --verify <activeTip>^{tree}`. (`revParse` errors:
     `failed to resolve "<rev>": <err> (stderr: <stderr>)`.)
  6. If `tipTree == wantTree`: `already` = promotion trailers (B44) of activeTip have
     `Promoter-restored-from` whose **first** value equals T. If not already → return
     `RestoreResult{ActiveSha: activeTip, Unchanged: true}` (no write, BlockedDrySha empty).
  7. If not already: create the restore commit (B46–B50); `restoreSha` is that commit. If already:
     refuse when released (B53); `restoreSha = activeTip`.
  8. `rolledBack` = activeTip, or, when already, its first parent (`GetCommitParents`; unchanged when
     there are none). `BlockedDrySha` = `GetShaMetadataFromFile(rolledBack, activePath).Sha` (error →
     `failed to read hydrator metadata for active branch "<A>" at "<rolledBack>": <err>`).
  9. Return `RestoreResult{ActiveSha: restoreSha, BlockedDrySha: ...}` (Unchanged false).
  A repeat call after a successful restore therefore returns a value equal to the first call's result.
  A tag named `origin/<A>` (pointing at an older commit) MUST NOT change activeTip, the restore commit's
  parent or its base tree.
  The proposed branch (`<A>-next` etc.) is never read or moved.
- **B46** Before creating the commit, refuse a T that is itself a restore: `CommitIsRestore(T)` true →
  E7 (error check failures → `failed to check whether "<T>" is a restore commit: <err>`). Nothing is
  written. The commit a restore moved off (its parent) has no marker and stays restorable.
- **B47** Restore commit message: subject `Restore <A> to <T[:7]>` (whole T if shorter than 7), a blank
  line, then T's **commit-message trailers** (`GetTrailers(T)`; error → `read commit trailers for "<T>": <err>`)
  except any existing `Promoter-restored-from`, keys sorted ascending, one `Key: value` line per value
  in original value order, then a final line `Promoter-restored-from: <T>` followed by `\n`.
  Created with `git commit-tree <wantTree> -p <activeTip> -m <message>` (error →
  `failed to create restore commit for "<A>": commit-tree: <err> (stderr: ...)`). Parsing the resulting
  commit's trailers yields T's trailers plus `Promoter-restored-from: [T]`, and the full message ends
  with `Promoter-restored-from: <T>`. The commit time is the restore time (now).
- **B48** The note is written **before** the branch is pushed.
- **B49** Branch push: `git push --force-with-lease=refs/heads/<A>:<activeTip> origin <restoreSha>:refs/heads/<A>`;
  afterwards (either outcome) drop `refs/heads/<A>` from the remote snapshot and its tracking ref from
  the local ref cache. Error → `failed to push <restoreSha> to "<A>": <err> (stderr: <stderr>)`.
- **B50** Restore note: start from T's history note (B39; error → `read promotion-history note for "<T>": <err>`);
  if it has length 0 use T's commit trailers; **copy** the map, set `Promoter-restored-from` = `[T]`,
  and `SetHistoryNote(restoreSha, copy)` (error → `write restore note for "<restoreSha>": <err>`). The
  copied `Pull-request-merge-time` etc. stay the original promotion's. T's own cached trailers MUST NOT
  gain `Promoter-restored-from`.
- **B53** When `already` (step 6) and the history note (B39) of activeTip has a non-empty
  `Promoter-restore-unblocked-at` → return `&RestoreAlreadyReleasedError{ActiveTip: activeTip,
  TargetSha: T}`; nothing is written and the note is left as is.
- **B56** `CommitIsRestore(sha)`: promotion trailers (B44) contain a non-empty `Promoter-restored-from`.
- **B57** `RestoreBlockState(sha, activePath)`: `sha == ""` → zero value. Promotion trailers without
  `Promoter-restored-from` → zero value `RestoreBlock{}`. Else `IsRestore: true`, `RestoredFrom` = first
  value; `Unblocked` = the **history note** (never the commit message) has a non-empty
  `Promoter-restore-unblocked-at`; `BlockedDrySha` = `GetShaMetadataFromFile(firstParent, activePath).Sha`
  (no parents → leave empty; error → `failed to read hydrator metadata for restore parent "<p>": <err>`).
  Works on a fresh clone where only FetchNotes ran (commit and blob objects are fetched lazily from
  the promisor remote), and on restores created with plain git commands (a `commit-tree` commit with
  the trailer plus a JSON note).
- **B58** `UnblockRestore(restoreSha, at)`: not a restore (B56) → false,nil. History note already has a
  non-empty `Promoter-restore-unblocked-at` → true,nil (no write; first timestamp kept). Else base map =
  the note if non-empty, else the commit trailers (error → `read commit trailers for "<sha>": <err>`);
  copy it, set `Promoter-restore-unblocked-at` = `[at.UTC().Format(time.RFC3339)]`, `SetHistoryNote`
  (error → `write Promoter-restore-unblocked-at for "<sha>": <err>`), return true.

### Reference sanitization

- **B59** `SanitizeReferences(ctx, refs)` mutates the `Commit` of each element in place and returns the
  same slice (nil → nil, empty → empty; element count and order never change; nil `Commit` entries are
  skipped). For each non-nil Commit:
  - a non-empty `Sha` that does not match `^([a-f0-9]{40}|[a-f0-9]{64})$` (40 or 64 **lowercase** hex) is
    set to `""` (uppercase, too short, 39/41 chars, non-hex → cleared; empty stays empty);
  - a non-empty `RepoURL` is kept only when it matches `^(https?://.*)?$` **and** `url.ParseRequestURI`
    succeeds with scheme `http` or `https` (the rule Kubernetes CEL `isURL` uses); otherwise it is set to
    `""`. So `https://…`, `http://…` and even `https://` are kept; `ftp://…`, `ssh://…`, `git://…`,
    `example/repo`, `github.com/example/repo` are cleared.
  All other fields (Subject, Author, Body, Date, …) are untouched. Each clear is logged (value truncated
  to 64 / 100 chars); log wording is free. Purpose: these fields mirror CommitMetadata CRD validation, so
  a bad hydrator.metadata reference does not make the CTP status update fail.

## Errors

- **E1** When a git subprocess fails and wrote stderr, its error is `<exec error>: <stderr>` (so git's
  own message, e.g. `couldn't find remote ref`, is visible through every wrapping that uses `%w`).
  When stderr is empty the exec error is returned as is. Start failure →
  `failed to start git command: <err>` (stderr returned as `failed to start`).
- **E2** Any clone-requiring method called before `CloneRepo` (or after `RemoveClone`) returns
  `no repo path found for repo "<gitRepo.Name>"` (CommitExists returns false instead).
- **E3** `MalformedHydratorMetadataError.Error()` =
  `could not unmarshal metadata file "<Path>" at revision "<Revision>": <Err>`. Callers discriminate
  with `errors.As`/`errors.AsType`; it MUST NOT be returned for unknown revisions or git failures.
- **E5** T not a commit / not present: `"<T>" is not a commit in the history of active branch "<A>": <err> (stderr: <stderr>)`
  (tests match `is not a commit` on this error; `is not in the history of active branch` is matched on E6).
- **E6** T not an ancestor of the active tip:
  `commit "<T>" is not in the history of active branch "<A>"; only a version that was on the active branch can be restored`.
- **E7** T is a restore commit: `commit "<T>" carries Promoter-restored-from and cannot be restored to`.
- **E8** `RestoreAlreadyReleasedError.Error()` =
  `active tip "<ActiveTip>" already restores "<TargetSha>" and carries Promoter-restore-unblocked-at; it cannot be restored again until the active branch moves`.
- **E9** All other messages quoted in Behavior are normative in substance; tests match
  `failed to fetch branch`, `couldn't find remote ref`, `missing branches: [environment/prod]`,
  `(these branches may not exist yet`, `check your PromotionStrategy`, `failed to fetch git notes`,
  `expected a multiple of 7 fields`, `expected a multiple of 2 fields`, `parse committer time`,
  `truncated cat-file object`, `after 1 of 2 objects`, `not a full git object ID`,
  `is not in the history of active branch`, `is not a commit`, and the trailer key
  `Promoter-restored-from` by substring.

## Literals

| Name | Value |
|---|---|
| hydrator notes ref | `refs/notes/hydrator.metadata` |
| history notes ref | `refs/notes/promoter.history` |
| metadata file | `hydrator.metadata` (or `<activePath>/hydrator.metadata`) |
| askpass | `GIT_ASKPASS=promoter_askpass.sh` |
| committer identity in clone config | `GitOps Promoter` / `GitOpsPromoter@argoproj.io` |
| ours merge message | `Merge <active> into <proposed> (ours)` |
| path merge message | `Resolve conflicts for <activePath>` |
| restore subject | `Restore <branch> to <first 7 of sha>` |
| restore marker trailer | `constants.TrailerRestoredFrom` = `Promoter-restored-from` |
| unblock trailer (note only) | `constants.TrailerRestoreUnblockedAt` = `Promoter-restore-unblocked-at`, RFC 3339 UTC |
| conflict memo size | 4096 |
| SetHistoryNote attempts / base delay | 3 / 50ms (jitter factor 1.0) |
| temp index pattern | `promoter-index-*` |
| tracking ref prefix | `refs/remotes/origin/` |
| reference Sha pattern | `^([a-f0-9]{40}\|[a-f0-9]{64})$` |
| reference RepoURL pattern | `^(https?://.*)?$` plus `url.ParseRequestURI` with scheme http/https |

## State and Concurrency

- **S1** Per-instance state: remote snapshot, local ref cache, commit cache, blob cache, history-note
  cache. Not synchronized; an instance is used by one goroutine at a time.
- **S2** Process-wide state: the clone registry (gitpaths, a `sync.Map`) and the HasConflict memo
  (mutex-guarded). Nothing else is global except `gitBin`, `fullObjectID` and the two B59 regexps.
- **S3** Different identities MUST use different on-disk clones so concurrent operations (merges,
  fetches, reads) on the same repository from different identities never share refs, FETCH_HEAD or an
  index: after concurrent `GetBranchSha`+`MergeWithOursStrategy` loops each clone passes
  `git fsck --no-progress`, and a `GetBranchSha` followed by `GetShaMetadataFromFile(tip, "")` in one
  identity always observes a (tip, drySha) pair that was published together.
- **S4** The commit cache is only filled from git output; history-note cache entries live for the
  instance except as dropped by B40 (one sha) and B35a (all). Fetching a notes ref does not clear it.
  This is safe because callers construct a new EnvironmentOperations per reconcile, so a cached note
  can be stale (another identity wrote since) only within one reconcile. Examples that reuse an instance
  across writes by another identity (e.g. a second Restore after an external unblock) assume a fresh
  instance.
- **S5** Remote snapshot entries are consumed by FetchNotes (notes refs) and dropped after this instance
  pushes a ref (B26, B27, B40, B49). Local ref cache entries are dropped whenever the instance changes
  that ref (B10a).

## Side Effects

- **X1** Metrics via `metrics.RecordGitOperation(repo, op, metrics.GitOperationResultFromError(err) or
  explicit result, duration)`: `GitOperationClone` (CloneRepo), `GitOperationLsRemote` (every ls-remote,
  B10/B13/B34), `GitOperationFetch` (FetchBranch), `GitOperationFetchNotes` (B35),
  `GitOperationPushNotes` (B40 push).
- **X2** Remote writes: only `git push` of `refs/heads/<proposed>` (B26/B27), of
  `refs/notes/promoter.history` (B40) and of `refs/heads/<active>` with lease (B49).
- **X3** Disk: the clone directory under `$TMPDIR` (kept for the life of the process unless
  RemoveClone), temporary index files (always removed).

## Examples

- **EX1** `gitHTTPHeaderEnv("https://scm.example.com/", "Authorization: Bearer s3cret")` →
  `["GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://scm.example.com/.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer s3cret"]`.
- **EX2** `parseCatFileBatch("abc blob 6\nfirst\n\nsha:path/blob missing\ndef blob 5\nhello\n", [abc, sha:path/blob, def])`
  → abc Data `"first\n"`, `sha:path/blob` Missing, def Data `"hello"`.
- **EX3** `fullObjectID`: 40 lowercase hex ✓, 64 lowercase hex ✓; uppercase, abbreviated, `--all`,
  `refs/heads/main`, a SHA followed by `\n--all`, `""` ✗.
- **EX4** Restore on `environment/development` of v1 (message trailers `Pull-request-id: 9`,
  `Pull-request-url: …`, two `Signed-off-by`; note `{"Pull-request-id":["9"],"Pull-request-merge-time":["2020-01-01T00:00:00Z"]}`)
  while the tip is v2 with `hydrator.metadata` drySha D → new commit with parent v2, tree of v1,
  subject `Restore environment/development to <v1[:7]>`, trailers = v1's + `Promoter-restored-from: v1`;
  its note = v1's note + `Promoter-restored-from: [v1]`; result `{ActiveSha: new, BlockedDrySha: D}`.
  `RestoreBlockState(new, "")` → `{IsRestore: true, RestoredFrom: v1, BlockedDrySha: D}`; after
  `UnblockRestore(new, 2024-06-01T12:00Z)` also `Unblocked: true` and the note holds
  `Promoter-restore-unblocked-at: ["2024-06-01T12:00:00Z"]`; a second Restore of v1 then fails with
  `*RestoreAlreadyReleasedError{ActiveTip: new, TargetSha: v1}`.

## Freedom

- File split between `git.go` and `catfile.go`; helper names other than those in the API block.
- Log messages and verbosity levels.
- Whether `LsRemote` and the B10 probe share code (the original routes both through one helper); the order of independent internal reads as long as the
  fetch/no-fetch decisions of B12/B34 and the write order of B48 hold.
- Data structures for caches and the memo (mutex+map vs sync.Map), as long as S2's bound holds.
- Whether the clone config's fixed keys are appended to the file or written with `git config`
  (they must end up with the same values and `remote.origin.url` must be written with `git config`).

## Notes

- The package doc of the original states the maintainer rule: never add a work tree to a clone or run
  checkout/switch/reset/pull/merge/add/commit in it; everything is object-DB plumbing.
- Callers (controllers) process one object at a time, which provides the per-identity serialization.
