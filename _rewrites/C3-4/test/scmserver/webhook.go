package scmserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // X-Hub-Signature uses HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"hash"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// maxDeliveries bounds the webhook delivery log.
const maxDeliveries = 2000

// WebhookSubscription subscribes a URL to a provider's webhooks.
type WebhookSubscription struct {
	Provider Provider `json:"provider"`
	Repo     string   `json:"repo,omitempty"` // fullName; empty = every repo of the provider
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	ID       int64    `json:"id"`
}

// WebhookDelivery is one webhook delivery.
type WebhookDelivery struct {
	Time           time.Time         `json:"time"`
	Headers        map[string]string `json:"headers"`
	ID             string            `json:"id"`
	Provider       Provider          `json:"provider"`
	Repo           string            `json:"repo"`  // fullName
	Event          string            `json:"event"` // "push" | "pull_request"
	Ref            string            `json:"ref"`
	Before         string            `json:"before"`
	After          string            `json:"after"`
	Action         string            `json:"action,omitempty"` // PR events: opened|closed|reopened|merged
	URL            string            `json:"url"`
	Error          string            `json:"error,omitempty"`
	Payload        json.RawMessage   `json:"payload"`
	SubscriptionID int64             `json:"subscriptionID"`
	Number         int               `json:"number,omitempty"`
	StatusCode     int               `json:"statusCode"`
	Dropped        bool              `json:"dropped"`
}

// AddWebhook stores a subscription and returns it with its assigned ID.
func (s *Server) AddWebhook(sub WebhookSubscription) WebhookSubscription {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.nextHookID++
	sub.ID = s.nextHookID
	s.webhooks = append(s.webhooks, sub)
	return sub
}

func (s *Server) webhookSubscriptions() []WebhookSubscription {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	return append([]WebhookSubscription{}, s.webhooks...)
}

func (s *Server) deleteWebhook(id int64) bool {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	for i, w := range s.webhooks {
		if w.ID == id {
			s.webhooks = append(s.webhooks[:i], s.webhooks[i+1:]...)
			return true
		}
	}
	return false
}

// WebhookDeliveries returns copies of the delivery log, oldest first.
func (s *Server) WebhookDeliveries() []WebhookDelivery {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	out := make([]WebhookDelivery, 0, len(s.deliveries))
	for _, d := range s.deliveries {
		c := *d
		c.Headers = make(map[string]string, len(d.Headers))
		for k, v := range d.Headers {
			c.Headers[k] = v
		}
		c.Payload = append(json.RawMessage(nil), d.Payload...)
		out = append(out, c)
	}
	return out
}

// subscriptionsFor returns the subscriptions matching rp.
func (s *Server) subscriptionsFor(rp *repo) []WebhookSubscription {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	var out []WebhookSubscription
	for _, w := range s.webhooks {
		if w.Provider == rp.provider && (w.Repo == "" || strings.EqualFold(w.Repo, rp.fullName())) {
			out = append(out, w)
		}
	}
	return out
}

// hookEvent is an event to deliver to every matching subscription.
type hookEvent struct {
	payload any
	event   string // push | pull_request
	key     string // provider event name used in headers
	ref     string
	before  string
	after   string
	action  string
	number  int
}

// deliver builds the headers of ev for every subscription of rp, records the deliveries and sends them
// asynchronously.
func (s *Server) deliver(rp *repo, ev hookEvent) {
	subs := s.subscriptionsFor(rp)
	if len(subs) == 0 {
		return
	}
	body, err := json.Marshal(ev.payload)
	if err != nil {
		s.logger.Error("marshal webhook payload", "error", err)
		return
	}
	b := s.Behavior(rp.provider)
	now := s.now()
	for _, sub := range subs {
		d := &WebhookDelivery{
			Time:           now,
			ID:             uuid.NewString(),
			Provider:       rp.provider,
			Repo:           rp.fullName(),
			Event:          ev.event,
			Ref:            ev.ref,
			Before:         ev.before,
			After:          ev.after,
			Action:         ev.action,
			URL:            sub.URL,
			Payload:        json.RawMessage(body),
			SubscriptionID: sub.ID,
			Number:         ev.number,
		}
		d.Headers = s.webhookHeaders(rp, sub, d, ev, body)
		dropped := b.WebhookDropRate > 0 && rand.Float64() < b.WebhookDropRate
		d.Dropped = dropped

		s.hookMu.Lock()
		s.deliveries = append(s.deliveries, d)
		if n := len(s.deliveries); n > maxDeliveries {
			s.deliveries = append([]*WebhookDelivery(nil), s.deliveries[n-maxDeliveries:]...)
		}
		s.hookMu.Unlock()
		if dropped {
			continue
		}
		s.wg.Add(1)
		go s.send(d, body, b.WebhookDelay.Duration)
	}
}

func (s *Server) bgContext() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// send POSTs one delivery after delay and records the outcome.
func (s *Server) send(d *WebhookDelivery, body []byte, delay time.Duration) {
	defer s.wg.Done()
	ctx := s.bgContext()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			s.hookMu.Lock()
			d.Error = "server shutting down"
			s.hookMu.Unlock()
			return
		}
	}
	s.hookMu.Lock()
	url := d.URL
	headers := make(map[string]string, len(d.Headers))
	for k, v := range d.Headers {
		headers[k] = v
	}
	s.hookMu.Unlock()

	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	status := 0
	errMsg := ""
	if err == nil {
		for k, v := range headers {
			req.Header[k] = []string{v}
		}
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		var resp *http.Response
		resp, err = s.hookClient.Do(req)
		if err == nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		errMsg = err.Error()
	}
	s.hookMu.Lock()
	d.StatusCode = status
	d.Error = errMsg
	s.hookMu.Unlock()
}

func hmacHex(h func() hash.Hash, secret string, body []byte) string {
	m := hmac.New(h, []byte(secret))
	_, _ = m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// webhookHeaders returns the provider's delivery headers (B-WH3).
func (s *Server) webhookHeaders(rp *repo, sub WebhookSubscription, d *WebhookDelivery, ev hookEvent, body []byte) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	secret := sub.Secret
	switch rp.provider {
	case GitHub:
		h["X-Github-Event"] = ev.key
		h["X-Github-Delivery"] = d.ID
		h["X-Github-Hook-Id"] = strconv.FormatInt(sub.ID, 10)
		h["X-Github-Hook-Installation-Target-Type"] = "repository"
		h["User-Agent"] = "GitHub-Hookshot/scmserver"
		if secret != "" {
			h["X-Hub-Signature-256"] = "sha256=" + hmacHex(sha256.New, secret, body)
			h["X-Hub-Signature"] = "sha1=" + hmacHex(sha1.New, secret, body)
		}
	case GitLab:
		h["X-Gitlab-Event"] = ev.key
		h["X-Gitlab-Event-Uuid"] = d.ID
		h["X-Gitlab-Webhook-Uuid"] = uuid.NewString()
		h["X-Gitlab-Instance"] = s.publicBaseURL(GitLab)
		h["User-Agent"] = "GitLab/17.5.0"
		if secret != "" {
			h["X-Gitlab-Token"] = secret
		}
	case Gitea, Forgejo:
		prefixes := []string{"X-Gitea", "X-Gogs"}
		if rp.provider == Forgejo {
			prefixes = append(prefixes, "X-Forgejo")
		}
		for _, prefix := range prefixes {
			h[prefix+"-Delivery"] = d.ID
			h[prefix+"-Event"] = ev.key
			h[prefix+"-Event-Type"] = ev.key
			if secret != "" {
				h[prefix+"-Signature"] = hmacHex(sha256.New, secret, body)
			}
		}
		if secret != "" {
			h["X-Hub-Signature"] = "sha1=" + hmacHex(sha1.New, secret, body)
			h["X-Hub-Signature-256"] = "sha256=" + hmacHex(sha256.New, secret, body)
		}
		h["X-GitHub-Delivery"] = d.ID
		h["X-GitHub-Event"] = ev.key
		h["X-GitHub-Event-Type"] = ev.key
		h["User-Agent"] = "Go-http-client/1.1"
	case BitbucketCloud:
		h["X-Event-Key"] = ev.key
		h["X-Hook-Uuid"] = "{" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("scmserver-hook-"+strconv.FormatInt(sub.ID, 10))).String() + "}"
		h["X-Request-Uuid"] = d.ID
		h["X-Attempt-Number"] = "1"
		h["User-Agent"] = "Bitbucket-Webhooks/2.0"
		if secret != "" {
			h["X-Hub-Signature"] = "sha256=" + hmacHex(sha256.New, secret, body)
		}
	case AzureDevOps:
		h["Content-Type"] = "application/json; charset=utf-8"
		h["X-Vss-Activityid"] = d.ID
		h["X-Vss-Subscriptionid"] = uuid.NewSHA1(uuid.NameSpaceURL, []byte("scmserver-hook-"+strconv.FormatInt(sub.ID, 10))).String()
		if secret != "" {
			h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte("scmserver:"+secret))
		}
	case BitbucketDataCenter:
		h["X-Event-Key"] = ev.key
		h["X-Request-Id"] = d.ID
		if secret != "" {
			h["X-Hub-Signature"] = "sha256=" + hmacHex(sha256.New, secret, body)
		}
	default:
	}
	return h
}

// emitPushEvent delivers the push event of one ref change (B-WH4).
func (s *Server) emitPushEvent(ctx context.Context, rp *repo, c refChange, pusher string) {
	if len(s.subscriptionsFor(rp)) == 0 {
		return
	}
	base := s.publicBaseURL(rp.provider)
	commits := commitsBetween(ctx, rp.dir, c.before, c.after, 20)
	ev := hookEvent{event: "push", ref: c.ref, before: c.before, after: c.after}
	switch rp.provider {
	case GitHub, Gitea, Forgejo:
		ev.key = "push"
		ev.payload = githubPushPayload(base, rp, c, commits, pusher)
	case GitLab:
		ev.key = "Push Hook"
		ev.payload = gitlabPushPayload(base, rp, c, commits, pusher)
	case AzureDevOps:
		ev.key = "git.push"
		ev.payload = azurePushPayload(base, rp, c, commits, pusher, s.now())
	case BitbucketCloud:
		ev.key = "repo:push"
		ev.payload = bitbucketPushPayload(base, rp, c, commits, pusher)
	case BitbucketDataCenter:
		ev.key = "repo:refs_changed"
		ev.payload = bbdcPushPayload(base, rp, c, commits, pusher, s.now())
	default:
		return
	}
	s.deliver(rp, ev)
}

// emitPullRequestEvent delivers a PR event (B-WH6). action is opened, closed, reopened or merged.
func (s *Server) emitPullRequestEvent(rp *repo, pr *pullRequest, action string) {
	if len(s.subscriptionsFor(rp)) == 0 {
		return
	}
	s.mu.Lock()
	v := s.viewLocked(rp, pr)
	s.mu.Unlock()
	base := s.publicBaseURL(rp.provider)
	ev := hookEvent{event: "pull_request", action: action, number: pr.number, ref: "refs/heads/" + pr.source,
		before: pr.baseSHA, after: pr.headSHA}
	sender := pr.author
	switch rp.provider {
	case GitHub, Gitea, Forgejo:
		ghAction := action
		if action == "merged" {
			ghAction = "closed"
		}
		ev.key = "pull_request"
		var pull any
		var repoJSON any
		if rp.provider == GitHub {
			pull = githubPullJSON(base, v)
			repoJSON = githubRepoJSON(base, rp)
		} else {
			pull = giteaPullJSON(base, v)
			repoJSON = giteaRepoJSON(base, rp)
		}
		ev.payload = map[string]any{
			"action":       ghAction,
			"number":       pr.number,
			"pull_request": pull,
			"repository":   repoJSON,
			"sender":       map[string]any{"login": sender, "id": stableUserID(sender), "username": sender},
		}
	case GitLab:
		glAction := map[string]string{"opened": "open", "closed": "close", "reopened": "reopen", "merged": "merge"}[action]
		ev.key = "Merge Request Hook"
		mr := gitlabMRJSON(base, v)
		attrs := map[string]any{}
		for k, val := range mr {
			attrs[k] = val
		}
		attrs["action"] = glAction
		attrs["url"] = mr["web_url"]
		attrs["last_commit"] = map[string]any{"id": pr.headSHA}
		ev.payload = map[string]any{
			"object_kind":       "merge_request",
			"event_type":        "merge_request",
			"user":              map[string]any{"username": sender, "name": sender},
			"project":           gitlabProjectJSON(base, rp),
			"repository":        map[string]any{"name": rp.name, "url": cloneURL(base, rp), "homepage": base + "/" + rp.fullName()},
			"object_attributes": attrs,
			"labels":            gitlabLabelObjects(v),
		}
	case AzureDevOps:
		eventType := "git.pullrequest.updated"
		if action == "opened" {
			eventType = "git.pullrequest.created"
		}
		ev.key = eventType
		ev.payload = map[string]any{
			"id":              uuid.NewString(),
			"eventType":       eventType,
			"publisherId":     "tfs",
			"message":         map[string]any{"text": "Pull request " + strconv.Itoa(pr.number) + " " + action},
			"resource":        azurePRJSON(base, v, false),
			"resourceVersion": "1.0",
			"createdDate":     timeOrNil(s.now(), layoutAzure),
		}
	case BitbucketCloud:
		key := map[string]string{"opened": "pullrequest:created", "closed": "pullrequest:rejected", "merged": "pullrequest:fulfilled"}[action]
		if key == "" {
			return
		}
		ev.key = key
		ev.payload = map[string]any{
			"pullrequest": bitbucketPRJSON(base, v),
			"repository":  bitbucketRepoJSON(base, rp),
			"actor":       bitbucketUserJSON(sender),
		}
	case BitbucketDataCenter:
		key := map[string]string{"opened": "pr:opened", "closed": "pr:declined", "merged": "pr:merged"}[action]
		if key == "" {
			return
		}
		ev.key = key
		ev.payload = map[string]any{
			"eventKey":    key,
			"date":        s.now().Format(layoutBBDCHook),
			"actor":       bbdcUserJSON(sender),
			"pullRequest": bbdcPRJSON(base, v),
		}
	default:
		return
	}
	s.deliver(rp, ev)
}

// shortRef strips refs/heads/ or refs/tags/.
func shortRef(ref string) string {
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b
	}
	if t, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return t
	}
	return ref
}

func githubPushPayload(base string, rp *repo, c refChange, commits []gitCommit, pusher string) map[string]any {
	var list []any
	for i := len(commits) - 1; i >= 0; i-- {
		list = append(list, githubPushCommit(base, rp, commits[i]))
	}
	if list == nil {
		list = []any{}
	}
	var head any
	if len(commits) > 0 {
		head = githubPushCommit(base, rp, commits[0])
	}
	return map[string]any{
		"ref":         c.ref,
		"before":      c.before,
		"after":       c.after,
		"created":     c.before == zeroSHA,
		"deleted":     c.after == zeroSHA,
		"forced":      false,
		"base_ref":    nil,
		"compare":     base + "/" + rp.fullName() + "/compare/" + c.before + "..." + c.after,
		"commits":     list,
		"head_commit": head,
		"repository":  githubRepoJSON(base, rp),
		"pusher":      map[string]any{"name": pusher, "email": userIdent(rp.provider, pusher).email, "login": pusher, "username": pusher},
		"sender":      map[string]any{"login": pusher, "id": stableUserID(pusher), "username": pusher},
	}
}

func githubPushCommit(base string, rp *repo, c gitCommit) map[string]any {
	return map[string]any{
		"id":        c.sha,
		"tree_id":   "",
		"distinct":  true,
		"message":   c.message,
		"timestamp": c.committerDate.Format(time.RFC3339),
		"url":       base + "/" + rp.fullName() + "/commit/" + c.sha,
		"author":    map[string]any{"name": c.authorName, "email": c.authorEmail, "username": c.authorName},
		"committer": map[string]any{"name": c.committerName, "email": c.committerMail, "username": c.committerName},
		"added":     []string{},
		"removed":   []string{},
		"modified":  []string{},
	}
}

func gitlabPushPayload(base string, rp *repo, c refChange, commits []gitCommit, pusher string) map[string]any {
	var list []any
	for i := len(commits) - 1; i >= 0; i-- {
		cm := commits[i]
		title, _, _ := strings.Cut(cm.message, "\n")
		list = append(list, map[string]any{
			"id":        cm.sha,
			"message":   cm.message,
			"title":     title,
			"timestamp": cm.committerDate.Format(time.RFC3339),
			"url":       base + "/" + rp.fullName() + "/-/commit/" + cm.sha,
			"author":    map[string]any{"name": cm.authorName, "email": cm.authorEmail},
			"added":     []string{},
			"modified":  []string{},
			"removed":   []string{},
		})
	}
	if list == nil {
		list = []any{}
	}
	var checkout any = c.after
	if c.after == zeroSHA {
		checkout = nil
	}
	return map[string]any{
		"object_kind":         "push",
		"event_name":          "push",
		"before":              c.before,
		"after":               c.after,
		"ref":                 c.ref,
		"ref_protected":       false,
		"checkout_sha":        checkout,
		"user_id":             stableUserID(pusher),
		"user_name":           pusher,
		"user_username":       pusher,
		"user_email":          userIdent(GitLab, pusher).email,
		"project_id":          rp.id,
		"project":             gitlabProjectJSON(base, rp),
		"commits":             list,
		"total_commits_count": len(list),
		"repository": map[string]any{
			"name": rp.name, "url": cloneURL(base, rp), "homepage": base + "/" + rp.fullName(),
			"git_http_url": cloneURL(base, rp),
		},
	}
}

func azurePushPayload(base string, rp *repo, c refChange, commits []gitCommit, pusher string, now time.Time) map[string]any {
	var list []any
	for _, cm := range commits {
		list = append(list, map[string]any{
			"commitId": cm.sha,
			"author":   map[string]any{"name": cm.authorName, "email": cm.authorEmail, "date": timeOrNil(cm.authorDate, layoutAzure)},
			"comment":  cm.message,
			"url":      azureRepoAPIURL(base, rp) + "/commits/" + cm.sha,
		})
	}
	if list == nil {
		list = []any{}
	}
	return map[string]any{
		"subscriptionId": uuid.NewString(),
		"notificationId": 1,
		"id":             uuid.NewString(),
		"eventType":      "git.push",
		"publisherId":    "tfs",
		"message":        map[string]any{"text": pusher + " pushed updates to " + rp.name + ":" + shortRef(c.ref)},
		"resource": map[string]any{
			"commits":    list,
			"refUpdates": []any{map[string]any{"name": c.ref, "oldObjectId": c.before, "newObjectId": c.after}},
			"repository": azureRepoJSON(base, rp),
			"pushedBy":   map[string]any{"displayName": pusher, "uniqueName": pusher},
			"pushId":     now.UnixNano() % 1000000,
			"date":       timeOrNil(now, layoutAzure),
			"url":        azureRepoAPIURL(base, rp) + "/pushes",
		},
		"resourceVersion":    "1.0",
		"resourceContainers": map[string]any{"project": map[string]any{"id": rp.projectUUID}},
		"createdDate":        timeOrNil(now, layoutAzure),
	}
}

func bitbucketPushPayload(base string, rp *repo, c refChange, commits []gitCommit, pusher string) map[string]any {
	refType := "branch"
	if strings.HasPrefix(c.ref, "refs/tags/") {
		refType = "tag"
	}
	side := func(sha string) any {
		if sha == zeroSHA {
			return nil
		}
		return map[string]any{
			"name":   shortRef(c.ref),
			"type":   refType,
			"target": map[string]any{"hash": sha, "type": "commit"},
		}
	}
	var list []any
	for _, cm := range commits {
		list = append(list, map[string]any{
			"hash": cm.sha, "type": "commit", "message": cm.message,
			"author": map[string]any{"raw": cm.authorName + " <" + cm.authorEmail + ">"},
			"date":   timeOrNil(cm.committerDate, layoutBitbucket),
		})
	}
	if list == nil {
		list = []any{}
	}
	return map[string]any{
		"push": map[string]any{"changes": []any{map[string]any{
			"old":       side(c.before),
			"new":       side(c.after),
			"created":   c.before == zeroSHA,
			"closed":    c.after == zeroSHA,
			"forced":    false,
			"truncated": false,
			"commits":   list,
		}}},
		"repository": bitbucketRepoJSON(base, rp),
		"actor":      bitbucketUserJSON(pusher),
	}
}

func bbdcPushPayload(base string, rp *repo, c refChange, commits []gitCommit, pusher string, now time.Time) map[string]any {
	typ := "UPDATE"
	switch {
	case c.before == zeroSHA:
		typ = "ADD"
	case c.after == zeroSHA:
		typ = "DELETE"
	}
	refType := "BRANCH"
	if strings.HasPrefix(c.ref, "refs/tags/") {
		refType = "TAG"
	}
	var list []any
	for i, cm := range commits {
		if i >= 5 {
			break
		}
		list = append(list, bbdcCommitJSON(cm))
	}
	if list == nil {
		list = []any{}
	}
	var to any
	if len(commits) > 0 {
		to = bbdcCommitJSON(commits[0])
	}
	return map[string]any{
		"eventKey":   "repo:refs_changed",
		"date":       now.Format(layoutBBDCHook),
		"actor":      bbdcUserJSON(pusher),
		"repository": bbdcRepoJSON(base, rp),
		"changes": []any{map[string]any{
			"ref":      map[string]any{"id": c.ref, "displayId": shortRef(c.ref), "type": refType},
			"refId":    c.ref,
			"fromHash": c.before,
			"toHash":   c.after,
			"type":     typ,
		}},
		"commits":  list,
		"toCommit": to,
	}
}

func bbdcCommitJSON(cm gitCommit) map[string]any {
	parents := []any{}
	for _, p := range cm.parents {
		parents = append(parents, map[string]any{"id": p, "displayId": abbrev(p, 11)})
	}
	return map[string]any{
		"id":                 cm.sha,
		"displayId":          abbrev(cm.sha, 11),
		"message":            cm.message,
		"author":             map[string]any{"name": cm.authorName, "emailAddress": cm.authorEmail},
		"authorTimestamp":    cm.authorDate.UnixMilli(),
		"committer":          map[string]any{"name": cm.committerName, "emailAddress": cm.committerMail},
		"committerTimestamp": cm.committerDate.UnixMilli(),
		"parents":            parents,
	}
}

// abbrev shortens a SHA to n characters.
func abbrev(sha string, n int) string {
	if len(sha) <= n {
		return sha
	}
	return sha[:n]
}
