---
specmd: 1
id: internal.utils
title: Shared controller utilities (naming, status SSA, conditions, gate CommitStatuses, TLS, templates)
package: github.com/argoproj-labs/gitops-promoter/internal/utils
dir: internal/utils
implements:
  - internal/utils/apply_patch.go
  - internal/utils/commitstatus.go
  - internal/utils/commitstatus_label.go
  - internal/utils/environments.go
  - internal/utils/http_tls.go
  - internal/utils/labels.go
  - internal/utils/ownerindex.go
  - internal/utils/scheme.go
  - internal/utils/status_apply.go
  - internal/utils/template.go
  - internal/utils/tls_config.go
  - internal/utils/utils.go
generated: []
tests:
  - internal/utils/commitstatus_test.go
  - internal/utils/environments_test.go
  - internal/utils/fuzz_test.go
  - internal/utils/labels_test.go
  - internal/utils/ownerindex_test.go
  - internal/utils/suite_test.go
  - internal/utils/template_test.go
  - internal/utils/tls_config_test.go
  - internal/utils/utils_test.go
test_cmd: go test ./internal/utils/
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.settings
  - internal.types.argocd
  - internal.types.conditions
  - internal.types.constants
---

## Purpose

Grab-bag of helpers used by every controller: deterministic Kubernetes-safe names and labels, the
`HandleReconciliationResult` deferred status writer (status Server-Side Apply with a conditions-only
fallback, Ready condition and events), Ready-condition inheritance, ScmProvider/Secret lookup from a
GitRepository, the shared helpers that gate controllers use to create and garbage-collect their child
CommitStatuses, the controller-owner-UID cache field index used to list a parent's children, a
process-wide TLS policy (CLI flags) and a sanitized text/template renderer.

## API

```go
package utils

import (
	"context"
	"crypto/tls"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
)

// ---- server-side apply ----

// ApplyPatch adapts an apply configuration to client.Patch (B30).
type ApplyPatch struct {
	// ApplyConfig is the apply configuration object (e.g. *acv1alpha1.ChangeTransferPolicyApplyConfiguration).
	ApplyConfig any
}

func (p ApplyPatch) Type() types.PatchType            // types.ApplyPatchType
func (p ApplyPatch) Data(_ client.Object) ([]byte, error) // json.Marshal(ApplyConfig)

// ConditionsToApply converts conditions to apply configurations (B31).
func ConditionsToApply(conds []metav1.Condition) []*acmetav1.ConditionApplyConfiguration

// ---- reconcile result / conditions ----

// PromoterResource is implemented by every promoter CR reconciled through HandleReconciliationResult.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

func RemoveReadyCondition(obj PromoterResource) *metav1.Condition // B20

// HandleReconciliationResult is deferred by every Reconcile (B21–B28).
func HandleReconciliationResult(
	ctx context.Context,
	startTime time.Time,
	obj PromoterResource,
	c client.Client,
	recorder events.EventRecorder,
	fieldOwner string,
	result *reconcile.Result,
	err *error,
	previousReady **metav1.Condition,
)

// InheritNotReadyConditionFromObjects copies the first not-ready child into the parent's Ready (B29).
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T)

// ---- SCM provider lookup ----

func GetScmProviderFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, error) // B40
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) // B41
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) // B42
func GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, *promoterv1alpha1.GitRepository, error) // B42

// ---- names, labels, strings ----

func TruncateString(str string, length int) string                 // B1
func TruncateStringFromBeginning(str string, length int) string    // B2
func KubeSafeUniqueName(name string) string                        // B3
func KubeSafeLabel(name string) string                             // B4
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string // B5
func PullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error)       // B9
func LegacyPullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) // B9
func GetChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string     // B6
func ChangeTransferPolicyNameForEnvironment(promotionStrategyName, environmentBranch string) string // B6
func GetChangeTransferPolicyHistoryName(ctpName string) string     // B7
func StampInstanceIDLabel(labels map[string]string) map[string]string // B8

// ---- PromotionStrategy / CTP helpers ----

func GetEnvironmentByBranch(promotionStrategy *promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) // B10
func GetApplicableEnvironments(ps *promoterv1alpha1.PromotionStrategy, key string, reportOn string) []promoterv1alpha1.Environment // B11
func UpsertChangeTransferPolicyList(slice []promoterv1alpha1.ChangeTransferPolicy, insertList ...[]promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy // B12
func UpsertChangeTransferPolicy(policies []promoterv1alpha1.ChangeTransferPolicy, policy promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy // B12
func AreCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool // B13

// ---- gate CommitStatus helpers ----

// UpsertCommitStatusParams holds the parameters for UpsertCommitStatus.
type UpsertCommitStatusParams struct {
	Parent      client.Object
	PublishTo   *[]promoterv1alpha1.CommitStatusPublishTo
	RepoRefName string
	Branch      string
	Sha         string
	Key         string
	Description string
	Phase       promoterv1alpha1.CommitStatusPhase
	FieldOwner  string
}

func CommitStatusResourceName(ctx context.Context, parent client.Object, branch string) string // B51
func CommitStatusGateLabelKeyForParent(parent client.Object) string                          // B52
func CommitStatusStandardLabels(parent client.Object, branch, commitStatusKey string) map[string]string // B53
func UpsertCommitStatus(ctx context.Context, c client.Client, p UpsertCommitStatusParams) (*promoterv1alpha1.CommitStatus, error) // B54
func CleanupOrphanedCommitStatuses(ctx context.Context, c client.Client, recorder events.EventRecorder, owner client.Object, validCommitStatuses []*promoterv1alpha1.CommitStatus) error // B55
func GateEnvironmentCommitStatusFromCommitStatus(cs *promoterv1alpha1.CommitStatus) promoterv1alpha1.GateEnvironmentCommitStatus // B56
func GateEnvironmentCommitStatusDescription(branch string, phase promoterv1alpha1.CommitStatusPhase, pendingReason string) string // B57

// ---- controller-owner field index ----

// ControllerOwnerUIDField is the cache field index mapping an object to the UID of its controller
// owner reference (B58).
const ControllerOwnerUIDField = ".metadata.ownerReferences.controllerUID"

// ControllerOwnerUIDIndexValues is the client.IndexerFunc for ControllerOwnerUIDField (B58).
func ControllerOwnerUIDIndexValues(obj client.Object) []string

// RegisterControllerOwnerUIDFieldIndex registers ControllerOwnerUIDField for obj's type on indexer,
// at most once per (indexer, type) pair (B59).
func RegisterControllerOwnerUIDFieldIndex(ctx context.Context, indexer client.FieldIndexer, obj client.Object) error

// ---- scheme ----

// GetScheme returns the lazily built process-wide scheme (B60).
func GetScheme() *runtime.Scheme

// ---- templates ----

func RenderStringTemplate(templateStr string, data any, options ...string) (string, error) // B61

// ---- TLS ----

// TLSSettings holds TLS policy knobs as given on the CLI. Empty fields mean Go defaults.
type TLSSettings struct {
	// MinVersion is a Kubernetes TLS version name (e.g. "VersionTLS12").
	MinVersion string
	// CipherSuites are cipher suite names.
	CipherSuites []string
	// CurvePreferences are numeric crypto/tls CurveID values.
	CurvePreferences []int32
}

func (t TLSSettings) BuildTLSConfig() (*tls.Config, []string, error) // B78
func SetProcessTLSSettings(s TLSSettings) ([]string, error)            // B79
func ResetProcessTLSSettingsForTest()                                  // B79
func ApplyProcessTLSConfig(dst *tls.Config)                            // B80
func TLSVersionName(version uint16) string                             // B71
func ParseTLSVersion(version string) (uint16, error)                   // B72
func ParseTLSCiphers(cipherNames []string) ([]uint16, error)           // B73
func ConfigurableTLSCipherNames() []string                             // B74
func ParseTLSCurvePreferences(curveIDs []int32) ([]tls.CurveID, error) // B75
func ValidateTLSConfig(minVersion uint16, cipherSuites []uint16) error // B76
func ConfigureDefaultHTTPTransport() error                             // B81

// processTLSPolicy is the parsed process-wide policy (unexported; shape free). The original has a
// method `empty()` reporting a zero policy; the test file only uses a local variable named `empty`, so
// the method name is not required.
type processTLSPolicy struct {
	cipherSuites     []uint16
	curvePreferences []tls.CurveID
	minVersion       uint16
}

func (p processTLSPolicy) empty() bool
```

## Behavior

### Strings, names, labels

- **B1** `TruncateString(s, n)`: `n <= 0` → `""`; otherwise the first `n` **runes** of s (whole s if shorter).
- **B2** `TruncateStringFromBeginning(s, n)`: `n <= 0` → `""`; otherwise convert s to runes (invalid
  UTF-8 bytes become U+FFFD) and return the last `min(n, runeCount)` runes as a string (even when no
  truncation is needed, the rune-converted string is returned so the result is always valid UTF-8).
  E.g. (`abcdefg`, 3) → `efg`.
- **B3** `KubeSafeUniqueName(name)`:
  1. `s` = name with every maximal run of characters outside `[a-zA-Z0-9]` replaced by one `-`, then lowercased;
  2. `hash` = FNV-1a 32-bit of the bytes of `s`, formatted with `strconv.FormatUint(uint64(h), 16)`
     (lowercase hex, no padding);
  3. `limit` = 253 (`validation.DNS1123SubdomainMaxLength`); budget = `limit - len(hash) - 1`;
  4. stem = `s` trimmed of leading/trailing `-` (empty → `x`), truncated to `budget` runes (B1), then
     trailing `-` trimmed (empty → `x`);
  5. result = `stem + "-" + hash`.
  The result is always a valid DNS-1123 subdomain ending in `-<hex>`. Deterministic: callers and tests
  compute expected names by calling this function.
- **B4** `KubeSafeLabel(name)`: `""` → `""`; replace runs of non-`[a-zA-Z0-9]` with `-` (case kept), keep
  the last 63 runes (B2), then strip leading **and trailing** `-` characters (`strings.Trim(s, "-")`), so the
  result is always a valid label value. E.g. `env_` → `env`, `feature-` → `feature`,
  `environment/dev/` → `environment-dev`, `strings.Repeat("a", 70) + "/prod_"` → 57 `a`s + `-prod`.
- **B5** `GetPullRequestName(owner, repo, proposed, active)` = `<owner>-<repo>-<proposed>-<active>` (no sanitizing).
- **B6** `GetChangeTransferPolicyName(ps, branch)` = `<ps>-<branch>`;
  `ChangeTransferPolicyNameForEnvironment(ps, branch)` = `KubeSafeUniqueName(GetChangeTransferPolicyName(ps, branch))`.
- **B7** `GetChangeTransferPolicyHistoryName(ctp)`: stem = last `253 - len("-history")` runes of ctp (B2),
  leading `-` stripped (empty → `x`); result `stem + "-history"`. For ordinary names this is exactly
  `ctp + "-history"`; the result never exceeds 253 bytes for KubeSafeUniqueName inputs and keeps the hash tail.
- **B8** `StampInstanceIDLabel(labels)`: nil → new empty map. If `settings.ControllerInstanceID()` is
  non-nil set `labels["promoter.argoproj.io/instance-id"] = *id` (mutating and returning the same map);
  otherwise return the map unchanged. Never returns nil.
- **B9** `PullRequestName(gitRepo, proposed, active)` and `LegacyPullRequestName(gitRepo, proposed, active)`
  name the PullRequest that promotes `proposed` into `active`:
  - owner/repo come from the first set SCM in `gitRepo.Spec`, checked in this order: GitHub
    (`Owner`, `Name`), GitLab (`Namespace`, `Name`), Forgejo (`Owner`, `Name`), Gitea (`Owner`, `Name`),
    Fake (`Owner`, `Name`), BitbucketCloud (`Owner`, `Name`), BitbucketDataCenter (`Project`, `Name`),
    AzureDevOps (`Project`, `Name`). None set → `("", error)` with message `unsupported git repository type`.
  - `LegacyPullRequestName` = `KubeSafeUniqueName(GetPullRequestName(owner, repo, proposed, active))`
    (the name used before PullRequestName existed; callers use it to adopt old PullRequests).
  - `PullRequestName` = the same algorithm as B3 with a different hash input: stem
    `s` = B3 step 1 applied to `GetPullRequestName(owner, repo, proposed, active)`; the FNV-1a 32-bit hash
    is computed over the bytes of `gitRepo.Name + ":" + proposed + ":" + active` (branches **unsanitized**,
    GitRepository object name, not the SCM owner/repo); then B3 steps 3–5 (trim, budget truncate, `x`
    fallback) produce `<stem>-<hash>`. So the readable stem (everything before the last `-`) equals the
    legacy one, only the hash differs, and promotions that collide under the legacy name (branches
    differing only by `/` vs `-` or by case, same owner/repo on different GitRepository objects, shifted
    owner/repo or branch boundaries) get different names. The result is a DNS-1123 subdomain ending in
    `-<lowercase hex>` even for very long branches. E.g. GitHub `argoproj/gitops-promoter`,
    `environment/dev-next` → `environment/dev`: stem `argoproj-gitops-promoter-environment-dev-next-environment-dev`.

### PromotionStrategy and CTP helpers

- **B10** `GetEnvironmentByBranch(ps, branch)` (ps passed by pointer): index and pointer to a **copy** of the
  first environment in `ps.Spec.Environments` whose Branch matches; `(-1, nil)` when none.
- **B11** `GetApplicableEnvironments(ps, key, reportOn)`: when `reportOn == "active"`
  (`constants.CommitRefActive`) use `ps.Spec.ActiveCommitStatuses` and each environment's
  `ActiveCommitStatuses`; for any other value (including `"proposed"` and `""`) use the
  `ProposedCommitStatuses` pair. If any global selector has `Key == key`, every environment is returned;
  otherwise the environments whose own selectors contain the key. Order follows `ps.Spec.Environments`.
  The result is a non-nil slice (empty when nothing matches).
- **B12** `UpsertChangeTransferPolicy`: identity is (Namespace, Name). Replace the first matching element
  in place, else append. `UpsertChangeTransferPolicyList` applies it for each policy of each list in
  order (later copies win; same name in different namespaces stays separate).
- **B13** `AreCommitStatusesPassing`: true iff every element's `Phase == "success"` (empty slice → true).

### Ready condition and status writing

- **B20** `RemoveReadyCondition(obj)`: find the `Ready` condition in `*obj.GetConditions()`; remove it;
  return a deep copy of the removed condition, or nil when there was none.
- **B21** `HandleReconciliationResult` is always invoked with `defer`. It MUST call `recover()` directly
  in its own body (not in a helper) first. On a panic value `r`: `*err = fmt.Errorf("panic in reconciliation: %v", r)`
  and, when `result != nil`, `*result = reconcile.Result{}`; processing then continues as for any error.
- **B22** WHEN `obj.GetName() == ""` and `obj.GetNamespace() == ""` (the reconciler's Get returned not
  found) THEN return immediately: no status write, no event.
- **B23** Ready condition to persist:
  - if the reconciler left a `Ready` condition in obj's conditions (e.g. via B29), use it;
  - otherwise `{Type: Ready, Status: True, Reason: ReconciliationSuccess, Message: "Reconciliation successful",
    ObservedGeneration: obj.GetGeneration(), LastTransitionTime: now}`;
  - if `*err != nil` it is replaced by `{Type: Ready, Status: False, Reason: ReconciliationError,
    Message: "Reconciliation failed: " + (*err).Error(), ObservedGeneration: generation}`.
  **lastTransitionTime preservation**: let `prev` = `*previousReady` (nil when `previousReady` is nil). When
  `prev != nil`, `prev.Status == cond.Status` and `prev.LastTransitionTime` is non-zero, the condition's
  LastTransitionTime is replaced by `prev.LastTransitionTime` (so an unchanged status keeps its stored
  timestamp and the status write is a no-op for the timestamp; Reason/Message changes do not reset it). The
  result is a fresh copy. It is then written into obj's conditions **exactly as given**: remove any existing
  Ready condition first, then `meta.SetStatusCondition` (so a Ready set earlier in this reconcile, e.g. by
  B29, cannot keep its own timestamp; a zero LastTransitionTime — the error case with no preserved time —
  becomes the current time in the slice).
- **B24** Before building the patch: `obj.SetStatusInstanceID(settings.ControllerInstanceID())` and
  `obj.SetObservedGeneration(obj.GetGeneration())`. Then build the **full** status apply configuration
  (B32) and `c.Status().Patch(ctx, obj, ApplyPatch{cfg}, client.FieldOwner(fieldOwner), client.ForceOwnership)`.
  Build failure → `*err` = `failed to build status apply configuration: <buildErr>` (when `*err` was nil)
  or `failed to build status apply configuration with error "<old err>": <buildErr>`; result cleared; return.
- **B25** Full patch succeeded → persisted condition = the Ready condition of B23; `*err` and `*result`
  are left untouched (a successful reconcile keeps its RequeueAfter).
- **B26** Full patch returned NotFound → return silently: `*err` unchanged (nil stays nil), no event.
- **B27** Other full-patch failure → conditions-only fallback:
  1. fallback owner = `fieldOwner + "-fallback"`;
  2. set Ready = `{Status: False, Reason: ReconciliationError, ObservedGeneration: generation, Message:
     "Reconciliation failed: <err>"}` when `*err != nil`, else
     `"Reconciliation succeeded but failed to apply status: <patchErr>"`, with the same lastTransitionTime
     preservation against `*previousReady` and the same remove-then-set write as B23;
  3. build the conditions-only configuration (B32) — it contains **only** `status.conditions` (no
     `observedGeneration`, no other field). Build failure → `*err` =
     `failed to apply status (<patchErr>), and building conditions-only apply configuration also failed: <buildErr>`
     (or `failed to apply status with error condition regarding error "<old>" (<patchErr>), and building conditions-only apply configuration also failed: <buildErr>`);
     result cleared; return;
  4. patch a **DeepCopy** of obj through `c.Status().Patch` with the fallback owner and ForceOwnership.
     NotFound → return (no error added). Other failure → `*err` =
     `failed to apply status (original error: <patchErr>), and applying only the Ready condition also failed: <fallbackErr>`
     (or with prior error: `failed to apply status with error condition regarding error "<old>" (original status apply error: <patchErr>), and applying only the Ready condition also failed: <fallbackErr>`);
     result cleared; no event.
  5. Fallback succeeded → persisted condition = the fallback condition; `*err` =
     `failed to apply full status (but applying only the Ready condition succeeded): <patchErr>` (or
     `failed to apply status with error condition regarding error "<old>" (but applying only the Ready condition succeeded): <patchErr>`);
     result cleared.
  All composed errors wrap the patch errors with `%w`. Consequences: other status fields written earlier
  by the main owner survive; stored `status.observedGeneration` stays at the last successful full apply;
  the stored Ready condition's ObservedGeneration is the attempted generation.
- **B28** Events: emitted at the very end, only when a condition was persisted (B25 or B27.5), only when
  `*err` is not a Conflict error, and only when the persisted Ready condition **transitioned** relative to
  the previous one: previous = `*previousReady` read at the time of the call's end (nil pointer
  `previousReady` or nil `*previousReady` → treated as no previous condition → always a transition);
  a transition is a different Status or a different Reason (message-only changes are not transitions).
  Event: `recorder.Eventf(obj, nil, eventType, condition.Reason, "Reconciling", condition.Message)` with
  eventType `Warning` when Status is False, else `Normal`.
  - **B28.1** "condition" is the B23 condition (B25) or the fallback condition (B27.5), i.e. the
    computed copy (after lastTransitionTime preservation), not the slice entry the patch response
    decodes into.
- **B29** `InheritNotReadyConditionFromObjects(parent, reason, children...)`: sort a **copy** of the
  children by name; for the first child that matches one of these, set the parent's Ready condition
  (`meta.SetStatusCondition`, overriding any existing one) to `{Type: Ready, Reason: reason,
  ObservedGeneration: parent.GetGeneration(), LastTransitionTime: now}` with:
  - no Ready condition → Status Unknown, Message `<Kind> "<name>" Ready condition is missing`;
  - Ready.ObservedGeneration != child generation → Unknown, `<Kind> "<name>" Ready condition is not up to date`;
  - Ready.Status != True → the child's Status (False/Unknown),
    `<Kind> "<name>" is not Ready because "<child reason>": <child message>`.
  `<Kind>` is `child.GetObjectKind().GroupVersionKind().Kind`. If all children are Ready and current,
  the parent is not modified.

### Status apply configurations

- **B30** `ApplyPatch.Type()` = `types.ApplyPatchType`; `Data` = `json.Marshal(ApplyConfig)` (error →
  `failed to marshal apply configuration: <err>`).
- **B31** `ConditionsToApply`: empty/nil input → nil. Each condition maps to
  `acmetav1.Condition().WithType().WithStatus().WithObservedGeneration().WithReason().WithMessage()`, plus
  `WithLastTransitionTime` only when the time is non-zero.
- **B32** Status apply configuration (internal) for obj, by concrete type: ChangeTransferPolicy,
  PromotionStrategy, ChangeTransferPolicyHistory, CommitStatus, WebRequestCommitStatus,
  TimedCommitStatus, DependentsSuccessfulCommitStatus, GitCommitStatus, ArgoCDCommitStatus,
  PullRequest, GitRepository, ScmProvider, ClusterScmProvider (cluster-scoped: `acv1alpha1.ClusterScmProvider(name)`
  with an `acv1alpha1.ScmProviderStatus()` status), ScheduledCommitStatus, ControllerConfiguration,
  RestoreActiveCommit. Result = `acv1alpha1.<Kind>(name, namespace).WithStatus(statusAC)` where statusAC
  is `acv1alpha1.<Kind>Status()` filled either (full) by JSON-marshalling `obj.Status` and unmarshalling
  into statusAC (errors `marshal status: <err>` / `unmarshal into apply configuration: <err>`), or
  (conditions-only) with `.WithConditions(ConditionsToApply(obj.Status.Conditions)...)`. Any other type →
  `unsupported object type for status SSA: <%T>`.

### SCM provider lookup

- **B40** `GetScmProviderFromGitRepository(repo, obj)` by `repo.Spec.ScmProviderRef.Kind`:
  - `ClusterScmProvider`: first `settingsMgr.GetClusterScmProviderMode(ctx)` (error →
    `failed to get ClusterScmProvider mode: <err>`); mode `Disabled` →
    `GitRepository "<repo>" references ClusterScmProvider "<name>", but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)`
    **without** reading the ClusterScmProvider; otherwise Get the cluster-scoped `ClusterScmProvider`
    named `ScmProviderRef.Name` (error → `failed to get ClusterScmProvider: <err>`).
  - `ScmProvider`: Get `ScmProvider` `{obj.GetNamespace(), ScmProviderRef.Name}` (error →
    `failed to get ScmProvider: <err>`).
  - other → `unsupported ScmProvider kind: <kind>`.
  Then the provider type must match the repo: for each of GitHub, GitLab, Forgejo, Gitea, BitbucketCloud,
  BitbucketDataCenter, AzureDevOps, Fake — repo spec has it set but provider spec does not → error
  `wrong ScmProvider configured for Repository`. Returns the provider as `GenericScmProvider` (pointer).
- **B41** `GetGitRepositoryFromObjectKey`: plain `k8sClient.Get`; the error is returned unwrapped.
- **B42** `GetScmProviderAndSecretFromRepositoryReference(ref, obj)`: Get GitRepository `{obj ns, ref.Name}`
  (error → `failed to get GitRepository: <err>`); provider via B40 (error returned as is); secret namespace =
  `settingsMgr.GetControllerNamespace()` when the provider's `GetObjectKind().GroupVersionKind().Kind` is
  `ClusterScmProvider`, else the provider's namespace. `<Kind>` below is that same GVK Kind, as the
  client filled it in (the cache-backed and fake clients set it, so tests see `ScmProvider` /
  `ClusterScmProvider`). A rewrite MAY use `repo.Spec.ScmProviderRef.Kind` instead: B40 only accepts the
  two kinds and fetches the matching type, so the result is the same whenever the client sets TypeMeta. When `spec.secretRef` is nil: Azure DevOps with
  `WorkloadIdentity` set → return the provider and an empty `&v1.Secret{}`; otherwise error
  `<Kind> "<name>" has no secretRef`. Else Get the Secret `{secretNamespace, secretRef.Name}`: NotFound →
  `secret from <Kind> not found: <err>`; other → `failed to get Secret from <Kind>: <err>`.
  `GetScmProviderSecretAndGitRepositoryFromRepositoryReference` does the same with a single GitRepository
  Get and also returns that GitRepository.

### Gate CommitStatus helpers

- **B50** Gate kind of a parent (internal): `parent.GetObjectKind().GroupVersionKind().Kind` when set,
  else `apiutil.GVKForObject(parent, GetScheme()).Kind`; panic if unresolvable. Kebab stem = Kind without
  the `CommitStatus` suffix converted PascalCase → kebab-case: an upper-case letter at index > 0 gets a
  `-` before it when the previous char is lower-case, or when the next char is lower-case; all upper-case
  letters are lower-cased. Examples: `Timed`→`timed`, `ArgoCD`→`argo-cd`, `WebRequest`→`web-request`,
  `Git`→`git`, `Scheduled`→`scheduled`, `DependentsSuccessful`→`dependents-successful`.
- **B51** `CommitStatusResourceName(ctx, parent, branch)` =
  `KubeSafeUniqueName(parent.GetName() + "-" + branch + "-" + stem)`.
- **B52** `CommitStatusGateLabelKeyForParent(parent)` = `"promoter.argoproj.io/" + stem + "-commit-status"`
  (e.g. `promoter.argoproj.io/argo-cd-commit-status`).
- **B53** `CommitStatusStandardLabels(parent, branch, key)` = `StampInstanceIDLabel({
  <B52 key>: KubeSafeLabel(parent.GetName()), "promoter.argoproj.io/environment": KubeSafeLabel(branch),
  "promoter.argoproj.io/commit-status": key})` (key not sanitized).
- **B54** `UpsertCommitStatus(c, p)`: SSA-patch (`c.Patch` with `ApplyPatch`, `client.FieldOwner(p.FieldOwner)`,
  `client.ForceOwnership`) a CommitStatus named `CommitStatusResourceName(ctx, p.Parent, p.Branch)` in the
  parent's namespace with: labels B53; one owner reference `{apiVersion: promoter.argoproj.io/v1alpha1,
  kind: <gate kind>, name, uid, controller: true, blockOwnerDeletion: true}`; spec
  `repositoryReference.name = RepoRefName`, `name = Key + "/" + Branch`, `description`, `phase`, `sha`,
  and `publishTo` only when `p.PublishTo != nil` (an explicit empty list is sent as `[]`; nil omits the
  field so the API default applies). Returns the patched object (filled from the response). Error →
  `failed to apply CommitStatus: <err>`.
- **B55** `CleanupOrphanedCommitStatuses(c, recorder, owner, valid)`: list CommitStatuses in the owner's
  namespace with **both** `client.MatchingFields{ControllerOwnerUIDField: string(owner.GetUID())}` (B58) and
  label `<B52 key> = KubeSafeLabel(owner.GetName())` (error → `failed to list CommitStatus resources: <err>`).
  `c` must therefore be backed by a cache (or fake client) with ControllerOwnerUIDField registered for
  CommitStatus; a CommitStatus controlled by owner but lacking the gate label is not listed and is kept. For each item not in the valid name set (nil entries
  ignored) and controlled by owner (`metav1.IsControlledBy`, i.e. controller owner ref with owner's UID):
  delete it (NotFound ignored; other error → `failed to delete orphaned CommitStatus "<name>": <err>`)
  and emit `recorder.Eventf(owner, nil, "Normal", "OrphanedCommitStatusDeleted", "CleaningOrphanedResources",
  "Deleted orphaned CommitStatus %s", name)`. Items controlled by someone else are kept.
- **B56** `GateEnvironmentCommitStatusFromCommitStatus(cs)` = `{Phase: cs.Spec.Phase, Description:
  cs.Spec.Description, Url: cs.Spec.Url, ReportedSha: cs.Spec.Sha}`.
- **B57** `GateEnvironmentCommitStatusDescription(branch, phase, pendingReason)`: phase `pending` →
  pendingReason if non-empty else `<branch> - waiting for upstream environments`; any other phase →
  `<branch> - all dependent environments promoted and successful`.

### Controller-owner field index

- **B58** `ControllerOwnerUIDIndexValues(obj)`: when `metav1.GetControllerOf(obj)` returns a reference with a
  non-empty UID → `[]string{string(ref.UID)}`; otherwise (no owner references, only non-controller owners,
  empty UID) → `nil`. With several owner references, only the one with `controller: true` counts.
- **B59** `RegisterControllerOwnerUIDFieldIndex(ctx, indexer, obj)` calls
  `indexer.IndexField(ctx, obj, ControllerOwnerUIDField, ControllerOwnerUIDIndexValues)` the first time it is
  called for a given (indexer value, `reflect.TypeOf(obj)`) pair and returns nil without calling IndexField
  on every later call with the same pair (several controllers' SetupWithManager register it on the same
  manager; the informer rejects duplicate index names). Different indexers or different object types each
  register once. IndexField error → `failed to set field index <ControllerOwnerUIDField> for <type>: <err>`
  (wrapped) and the pair is **not** remembered. When the indexer's dynamic type is not comparable (cannot be a
  map key) it registers directly every time. Example: indexer A with CommitStatus twice and
  ChangeTransferPolicy once, indexer B with CommitStatus once → A sees 2 IndexField calls, B sees 1.

### Scheme and templates

- **B60** `GetScheme()` builds once (sync.Once) a scheme with client-go's kubernetes scheme,
  `promoterv1alpha1` and the Argo CD types (`internal/types/argocd`) registered; every call returns the
  same pointer.
- **B61** `RenderStringTemplate(tmpl, data, options...)`: `text/template` named `""` with the
  slim-sprig generic func map (`github.com/go-task/slim-sprig/v3` `GenericFuncMap()`) **minus** `env`,
  `expandenv`, `getHostByName`, **plus** `urlQueryEscape` = `url.QueryEscape`; parse (error →
  `failed to parse template: <err>`, result `""`), apply each option with `tmpl.Option(o)`, execute
  (error → `failed to execute template: <err>`, result `""`). `{{ env HOME }}` therefore fails to parse.

### TLS

- **B71** `TLSVersionName`: `VersionTLS10/11/12/13` for the four constants, otherwise `unknown (<n>)`.
- **B72** `ParseTLSVersion("")` → 0, nil. Otherwise `cliflag.TLSVersion(name)` (k8s component-base;
  error → `parse TLS version: <err>`); a result below TLS 1.2 →
  `unsupported TLS version "<name>" (supported: VersionTLS12, VersionTLS13)`. Short forms like `1.2`,
  `ssl3`, `VersionTLS99` are errors.
- **B73** `ParseTLSCiphers(names)`: `cliflag.TLSCipherSuites(names)` (error → `parse TLS cipher suites: <err>`;
  nil input → nil result); then reject any id in `tls.InsecureCipherSuites()` →
  `insecure cipher suite "<name>" cannot be configured` (checked first, over the whole list); then reject
  any suite from `tls.CipherSuites()` none of whose SupportedVersions is ≤ TLS 1.2 →
  `TLS 1.3 cipher suites are not configurable in Go: "<name>"`. Returns ids in input order.
- **B74** `ConfigurableTLSCipherNames`: the names from `cliflag.PreferredTLSCipherNames()` for which
  `ParseTLSCiphers([]string{name})` succeeds, in that order.
- **B75** `ParseTLSCurvePreferences`: `cliflag.TLSCurvePreferences(ids)` (error →
  `parse TLS curve preferences: <err>`; unknown ids and duplicates are errors; nil → nil).
- **B76** `ValidateTLSConfig(min, ciphers)`: no ciphers → nil. min 0 → TLS 1.2. For each cipher id found
  in `tls.CipherSuites()` ∪ `tls.InsecureCipherSuites()`, it must support some version v with
  `min <= v <= TLS1.2`, else `cipher suite <name> is not supported for minimum TLS version <TLSVersionName(min)>`.
  Unknown ids are ignored.
- **B77** Parsing `TLSSettings` (internal): all fields empty → zero policy, nil warnings. Else
  version (error → `invalid TLS min version: <err>`), ciphers (error → `invalid TLS ciphers: <err>`); when
  ciphers are non-empty and min ≥ TLS 1.3, drop them and add the single warning
  `TLS ciphers have no effect when min version is VersionTLS13 or higher; ignoring`; curves (error →
  `invalid TLS curve preferences: <err>`); then `ValidateTLSConfig(min, ciphers)` (error returned as is).
- **B78** `BuildTLSConfig`: parse (B77); errors returned with nil config. Empty policy → `(nil, warnings, nil)`.
  Else `&tls.Config{CipherSuites: copy, CurvePreferences: copy}` with MinVersion set to
  `tls.VersionTLS12`/`tls.VersionTLS13` when configured (left 0 otherwise).
- **B79** `SetProcessTLSSettings(s)`: parse (B77); on error return it and keep the old policy; else install
  the policy (copies) under a write lock and return the warnings. Empty settings clear the policy.
  `ResetProcessTLSSettingsForTest` clears it.
- **B80** `ApplyProcessTLSConfig(dst)`: nil dst → no-op. Under a read lock set `dst.MinVersion` only when
  the policy has TLS 1.2/1.3, `dst.CipherSuites` (copy) only when non-empty, `dst.CurvePreferences` (copy)
  only when non-empty; never touch other fields (an empty policy leaves an existing MinVersion intact).
- **B81** `ConfigureDefaultHTTPTransport`: `http.DefaultTransport` must be `*http.Transport` (else
  `http.DefaultTransport is <%T>, expected *http.Transport`); clone it, ensure a TLSClientConfig, apply
  B80; when env `SSL_CERT_FILE` is set read it (error → `read TLS CA file "<path>": <err>`) into a new
  cert pool (no certs → `parse TLS CA file "<path>": no certificates found`) used as RootCAs; then replace
  `http.DefaultTransport` with the clone.

## Errors

- **E1** Exact or substring-matched by tests: `panic in reconciliation` (+ the panic value),
  `failed to apply` / `failed to apply full status` / `applying only the Ready condition succeeded` /
  `applying only the Ready condition also failed`, `Reconciliation succeeded but failed to apply status`,
  `Reconciliation failed`, the three InheritNotReady messages, `ClusterScmProvider support is disabled`,
  `TLS 1.3 cipher suites are not configurable in Go`, `insecure cipher suite "<name>"`,
  `unsupported TLS version`, `unsupported git repository type` (B9). All composed errors keep the original errors wrapped (`%w`) where B27 says so.

## Literals

| Name | Value |
|---|---|
| Ready condition type / reasons | `Ready`, `ReconciliationSuccess`, `ReconciliationError` |
| success message | `Reconciliation successful` |
| fallback field owner suffix | `-fallback` |
| event action | `Reconciling` (Ready events), `CleaningOrphanedResources` (orphan deletion) |
| orphan event | reason `OrphanedCommitStatusDeleted`, note `Deleted orphaned CommitStatus <name>`, type `Normal` |
| gate label key | `promoter.argoproj.io/<stem>-commit-status` |
| env / key / instance labels | `promoter.argoproj.io/environment`, `promoter.argoproj.io/commit-status`, `promoter.argoproj.io/instance-id` |
| CTPH suffix | `-history` |
| owner index field | `.metadata.ownerReferences.controllerUID` (`ControllerOwnerUIDField`) |
| PullRequestName error | `unsupported git repository type` |
| PullRequestName hash input | `<GitRepository name>:<proposed>:<active>` |
| name limit / label limit | 253 / 63 |

## State and Concurrency

- **S1** Process-wide state: the scheme (built once), the TLS policy (guarded by a RWMutex), the sanitized
  template func map (built at init), and the set of (indexer, object type) pairs already registered by
  B59 (guarded by a mutex; never cleared). `ApplyProcessTLSConfig` and `SetProcessTLSSettings` may run
  concurrently, as may `RegisterControllerOwnerUIDFieldIndex` calls.

## Side Effects

- **X1** `HandleReconciliationResult`: status SSA patches on the object and Kubernetes events (B28).
- **X2** `UpsertCommitStatus` (SSA patch), `CleanupOrphanedCommitStatuses` (indexed list, deletes + events).
- **X4** `RegisterControllerOwnerUIDFieldIndex` registers a field index on the given indexer (normally
  `mgr.GetFieldIndexer()`).
- **X3** `ConfigureDefaultHTTPTransport` replaces `http.DefaultTransport`.

## Examples

- **EX1** `GetApplicableEnvironments` with envs dev, staging, prod (prod has proposed selector
  `prod-only-gate` and active selector `prod-active-gate`): key `prod-only-gate`/proposed → `[prod]`;
  `prod-active-gate`/proposed → `[]`; `prod-only-gate`/`""` → `[prod]`; a global proposed selector
  `global-gate` → all three.
- **EX2** `CommitStatusStandardLabels(&TimedCommitStatus{Name: "my-timed"}, "environment/development", "timer")`
  with no instance id → `{promoter.argoproj.io/timed-commit-status: my-timed,
  promoter.argoproj.io/environment: environment-development, promoter.argoproj.io/commit-status: timer}`.
- **EX3** `RenderStringTemplate("{{ .Foo }}", map[string]string{"Bar": "John"}, "missingkey=zero")` → `""`, nil;
  `"Name: {{ trunc 1 .Name }}"` with Name John → `Name: J`.

## Freedom

- File split, helper names and log messages (but the test files define `splitCipherSuites` and
  `cipherSupportsVersionAtMost` in package `utils`, so implementation files MUST NOT declare those names).
- How the status apply configuration is dispatched (type switch or map), as long as B32's output matches.
- Whether `KubeSafeUniqueName` uses a precompiled regexp, and how B3 and B9 share code.
- How B59 remembers registrations (map key shape), as long as the call counts match.

## Notes

- `HandleReconciliationResult` is the only place promoter controllers write status; a distinct fallback
  field owner is required because SSA deletes fields a manager stops declaring.
