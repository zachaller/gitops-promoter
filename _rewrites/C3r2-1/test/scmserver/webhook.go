package scmserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // GitHub's legacy X-Hub-Signature uses HMAC-SHA1.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// maxDeliveries is how many webhook deliveries the log keeps.
const maxDeliveries = 2000

// WebhookSubscription sends a provider's events to a URL.
type WebhookSubscription struct {
	Provider Provider `json:"provider"`
	Repo     string   `json:"repo,omitempty"` // fullName; empty = every repo of the provider
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	ID       int64    `json:"id"`
}

// WebhookDelivery records one webhook delivery.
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

// AddWebhook stores a subscription and assigns its ID (B-WH1).
func (s *Server) AddWebhook(sub WebhookSubscription) WebhookSubscription {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	s.nextWebhookID++
	sub.ID = s.nextWebhookID
	s.webhooks = append(s.webhooks, sub)
	return sub
}

// listWebhooks returns the subscriptions.
func (s *Server) listWebhooks() []WebhookSubscription {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	return append([]WebhookSubscription{}, s.webhooks...)
}

// deleteWebhook removes a subscription.
func (s *Server) deleteWebhook(id int64) bool {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	for i, w := range s.webhooks {
		if w.ID == id {
			s.webhooks = append(s.webhooks[:i], s.webhooks[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Server) clearWebhooks() {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	s.webhooks = nil
	s.deliveries = nil
}

// WebhookDeliveries returns copies of the delivery log, oldest first.
func (s *Server) WebhookDeliveries() []WebhookDelivery {
	s.whMu.Lock()
	defer s.whMu.Unlock()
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

func (s *Server) subscriptionsFor(p Provider, fullName string) []WebhookSubscription {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	var out []WebhookSubscription
	for _, w := range s.webhooks {
		if w.Provider == p && (w.Repo == "" || strings.EqualFold(w.Repo, fullName)) {
			out = append(out, w)
		}
	}
	return out
}

// webhookEvent is an event to deliver to every matching subscription.
type webhookEvent struct {
	provider Provider
	repo     string
	event    string // push | pull_request
	ref      string
	before   string
	after    string
	action   string
	number   int
	// providerEvent is the provider's event name/key used in headers.
	providerEvent string
	payload       map[string]any
}

// deliver builds the payload and headers synchronously and sends them asynchronously (B-WH2).
func (s *Server) deliver(ev webhookEvent) {
	subs := s.subscriptionsFor(ev.provider, ev.repo)
	if len(subs) == 0 {
		return
	}
	body, err := json.Marshal(ev.payload)
	if err != nil {
		s.logger.Error("marshal webhook payload", "error", err)
		return
	}
	b := s.Behavior(ev.provider)
	for _, sub := range subs {
		d := &WebhookDelivery{
			Time:           s.now(),
			Headers:        webhookHeaders(ev, sub, body),
			ID:             uuid.NewString(),
			Provider:       ev.provider,
			Repo:           ev.repo,
			Event:          ev.event,
			Ref:            ev.ref,
			Before:         ev.before,
			After:          ev.after,
			Action:         ev.action,
			URL:            sub.URL,
			Payload:        body,
			SubscriptionID: sub.ID,
			Number:         ev.number,
		}
		if b.WebhookDropRate > 0 && rand.Float64() < b.WebhookDropRate {
			d.Dropped = true
		}
		s.whMu.Lock()
		s.deliveries = append(s.deliveries, d)
		if over := len(s.deliveries) - maxDeliveries; over > 0 {
			s.deliveries = append([]*WebhookDelivery(nil), s.deliveries[over:]...)
		}
		headers := make(map[string]string, len(d.Headers))
		for k, v := range d.Headers {
			headers[k] = v
		}
		dropped := d.Dropped
		s.whMu.Unlock()
		if dropped {
			continue
		}
		s.whWG.Add(1)
		go func() {
			defer s.whWG.Done()
			s.send(d, sub.URL, headers, body, b.WebhookDelay.Duration)
		}()
	}
}

func (s *Server) backgroundCtx() context.Context {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *Server) send(d *WebhookDelivery, url string, headers map[string]string, body []byte, delay time.Duration) {
	ctx := s.backgroundCtx()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			s.finishDelivery(d, 0, errors.New("server shutting down"))
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		s.finishDelivery(d, 0, err)
		return
	}
	for k, v := range headers {
		req.Header[k] = []string{v}
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.finishDelivery(d, 0, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	s.finishDelivery(d, resp.StatusCode, nil)
}

func (s *Server) finishDelivery(d *WebhookDelivery, status int, err error) {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	d.StatusCode = status
	if err != nil {
		d.Error = err.Error()
	}
}

func hmacHex(h func() hash.Hash, secret string, body []byte) string {
	m := hmac.New(h, []byte(secret))
	_, _ = m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// webhookHeaders builds a delivery's headers (B-WH3). Keys are stored as sent.
func webhookHeaders(ev webhookEvent, sub WebhookSubscription, body []byte) map[string]string {
	h := map[string]string{}
	deliveryID := uuid.NewString()
	sha256Hex := ""
	if sub.Secret != "" {
		sha256Hex = hmacHex(sha256.New, sub.Secret, body)
	}
	switch ev.provider {
	case GitHub:
		h["Content-Type"] = "application/json"
		h["X-Github-Event"] = ev.providerEvent
		h["X-Github-Delivery"] = deliveryID
		h["X-Github-Hook-Id"] = fmt.Sprint(sub.ID)
		h["X-Github-Hook-Installation-Target-Type"] = "repository"
		h["User-Agent"] = "GitHub-Hookshot/scmserver"
		if sub.Secret != "" {
			h["X-Hub-Signature-256"] = "sha256=" + sha256Hex
			h["X-Hub-Signature"] = "sha1=" + hmacHex(sha1.New, sub.Secret, body)
		}
	case GitLab:
		h["Content-Type"] = "application/json"
		h["X-Gitlab-Event"] = ev.providerEvent
		h["X-Gitlab-Event-Uuid"] = deliveryID
		h["X-Gitlab-Webhook-Uuid"] = uuid.NewString()
		h["X-Gitlab-Instance"] = "https://gitlab.scmserver.test"
		h["User-Agent"] = "GitLab/17.5.0"
		if sub.Secret != "" {
			h["X-Gitlab-Token"] = sub.Secret
		}
	case Gitea, Forgejo:
		h["Content-Type"] = "application/json"
		prefixes := []string{"X-Gitea", "X-Gogs"}
		if ev.provider == Forgejo {
			prefixes = append(prefixes, "X-Forgejo")
		}
		for _, pfx := range prefixes {
			h[pfx+"-Delivery"] = deliveryID
			h[pfx+"-Event"] = ev.providerEvent
			h[pfx+"-Event-Type"] = ev.providerEvent
			if sub.Secret != "" {
				h[pfx+"-Signature"] = sha256Hex
			}
		}
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha1=" + hmacHex(sha1.New, sub.Secret, body)
			h["X-Hub-Signature-256"] = "sha256=" + sha256Hex
		}
		h["X-GitHub-Delivery"] = deliveryID
		h["X-GitHub-Event"] = ev.providerEvent
		h["X-GitHub-Event-Type"] = ev.providerEvent
		h["User-Agent"] = "Go-http-client/1.1"
	case BitbucketCloud:
		h["Content-Type"] = "application/json"
		h["X-Event-Key"] = ev.providerEvent
		h["X-Hook-Uuid"] = "{" + uuid.NewString() + "}"
		h["X-Request-Uuid"] = deliveryID
		h["X-Attempt-Number"] = "1"
		h["User-Agent"] = "Bitbucket-Webhooks/2.0"
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha256=" + sha256Hex
		}
	case AzureDevOps:
		h["Content-Type"] = "application/json; charset=utf-8"
		h["X-Vss-Activityid"] = deliveryID
		h["X-Vss-Subscriptionid"] = uuid.NewString()
		if sub.Secret != "" {
			h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte("scmserver:"+sub.Secret))
		}
	case BitbucketDataCenter:
		h["Content-Type"] = "application/json; charset=utf-8"
		h["X-Event-Key"] = ev.providerEvent
		h["X-Request-ID"] = deliveryID
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha256=" + sha256Hex
		}
	}
	return h
}

// ---- push events (B-WH4) ----

// emitPush sends push webhooks for one ref change. Must not be called with s.mu held.
func (s *Server) emitPush(ctx context.Context, r *repo, ch refChange, pusher string) {
	s.mu.Lock()
	p := r.provider
	fullName := r.fullName()
	s.mu.Unlock()
	if len(s.subscriptionsFor(p, fullName)) == 0 {
		return
	}
	commits := s.commitsBetween(ctx, r.dir, ch.before, ch.after, 20)
	// oldest first
	for i, j := 0, len(commits)-1; i < j; i, j = i+1, j-1 {
		commits[i], commits[j] = commits[j], commits[i]
	}
	var head *gitCommit
	if ch.after != zeroSHA {
		if c, ok := s.readCommit(ctx, r.dir, ch.after); ok {
			head = &c
		}
	}
	base := s.baseURL(p)
	s.mu.Lock()
	payload, event := s.pushPayloadLocked(base, r, ch, pusher, commits, head)
	s.mu.Unlock()
	s.deliver(webhookEvent{
		provider: p, repo: fullName, event: "push", ref: ch.ref, before: ch.before, after: ch.after,
		providerEvent: event, payload: payload,
	})
}

func shortRef(ref string) (name, kind string) {
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b, "branch"
	}
	if t, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return t, "tag"
	}
	return ref, "branch"
}

func firstLine(msg string) string {
	line, _, _ := strings.Cut(msg, "\n")
	return line
}

func (s *Server) pushPayloadLocked(base string, r *repo, ch refChange, pusher string, commits []gitCommit, head *gitCommit) (map[string]any, string) {
	p := r.provider
	created, deleted := ch.before == zeroSHA, ch.after == zeroSHA
	name, kind := shortRef(ch.ref)
	switch p {
	case GitHub, Gitea, Forgejo:
		repoJSON := ghRepoJSON(base, r)
		if p != GitHub {
			repoJSON = gtRepoJSON(base, r)
		}
		ghCommit := func(c gitCommit) map[string]any {
			return map[string]any{
				"id":        c.sha,
				"tree_id":   "",
				"distinct":  true,
				"message":   c.message,
				"timestamp": c.authorDate.UTC().Format(time.RFC3339),
				"url":       fmt.Sprintf("%s/%s/commit/%s", base, r.fullName(), c.sha),
				"author":    map[string]any{"name": c.authorName, "email": c.authorEmail, "username": c.authorName},
				"committer": map[string]any{"name": c.committerName, "email": c.committerEmail, "username": c.committerName},
				"added":     []string{},
				"removed":   []string{},
				"modified":  []string{},
			}
		}
		list := []any{}
		for _, c := range commits {
			list = append(list, ghCommit(c))
		}
		var headCommit any
		if head != nil {
			headCommit = ghCommit(*head)
		}
		ident := principalIdentity(p, pusher)
		return map[string]any{
			"ref":         ch.ref,
			"before":      ch.before,
			"after":       ch.after,
			"created":     created,
			"deleted":     deleted,
			"forced":      false,
			"compare":     fmt.Sprintf("%s/%s/compare/%s...%s", base, r.fullName(), ch.before, ch.after),
			"repository":  repoJSON,
			"pusher":      map[string]any{"name": pusher, "email": ident.email, "login": pusher, "username": pusher},
			"sender":      map[string]any{"login": pusher, "username": pusher, "id": stableUserID(pusher)},
			"commits":     list,
			"head_commit": headCommit,
		}, "push"
	case GitLab:
		list := []any{}
		for _, c := range commits {
			list = append(list, map[string]any{
				"id":        c.sha,
				"message":   c.message,
				"title":     firstLine(c.message),
				"timestamp": c.authorDate.UTC().Format(time.RFC3339),
				"url":       fmt.Sprintf("%s/%s/-/commit/%s", base, r.fullName(), c.sha),
				"author":    map[string]any{"name": c.authorName, "email": c.authorEmail},
				"added":     []string{}, "modified": []string{}, "removed": []string{},
			})
		}
		checkout := ch.after
		if deleted {
			checkout = ""
		}
		objectKind := "push"
		event := "Push Hook"
		if kind == "tag" {
			objectKind = "tag_push"
			event = "Tag Push Hook"
		}
		return map[string]any{
			"object_kind":         objectKind,
			"event_name":          objectKind,
			"before":              ch.before,
			"after":               ch.after,
			"ref":                 ch.ref,
			"ref_protected":       false,
			"checkout_sha":        checkout,
			"user_id":             stableUserID(pusher),
			"user_name":           pusher,
			"user_username":       pusher,
			"user_email":          principalIdentity(p, pusher).email,
			"project_id":          r.id,
			"project":             glProjectJSON(base, r),
			"commits":             list,
			"total_commits_count": len(list),
			"repository": map[string]any{
				"name": r.name, "url": s.cloneURL(r), "homepage": base + "/" + r.fullName(),
				"git_http_url": s.cloneURL(r),
			},
		}, event
	case AzureDevOps:
		list := []any{}
		for _, c := range commits {
			list = append(list, map[string]any{
				"commitId": c.sha,
				"comment":  c.message,
				"author":   map[string]any{"name": c.authorName, "email": c.authorEmail, "date": c.authorDate.UTC().Format(layoutAzure)},
				"url":      fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s/commits/%s", base, r.owner, r.project, r.uuid, c.sha),
			})
		}
		return map[string]any{
			"id":              uuid.NewString(),
			"eventType":       "git.push",
			"publisherId":     "tfs",
			"message":         map[string]any{"text": fmt.Sprintf("%s pushed updates to %s:%s", pusher, r.name, name)},
			"detailedMessage": map[string]any{"text": fmt.Sprintf("%s pushed updates to %s:%s", pusher, r.name, name)},
			"resource": map[string]any{
				"refUpdates": []any{map[string]any{"name": ch.ref, "oldObjectId": ch.before, "newObjectId": ch.after}},
				"repository": azRepoJSON(base, r),
				"pushedBy":   map[string]any{"displayName": pusher, "uniqueName": pusher, "id": uuid.NewSHA1(uuid.NameSpaceOID, []byte(pusher)).String()},
				"commits":    list,
				"pushId":     s.newIDLocked(),
				"date":       s.now().UTC().Format(layoutAzure),
				"url":        fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s/pushes", base, r.owner, r.project, r.uuid),
			},
			"resourceVersion": "1.0",
			"createdDate":     s.now().UTC().Format(layoutAzure),
		}, "git.push"
	case BitbucketCloud:
		side := func(sha string) any {
			if sha == zeroSHA {
				return nil
			}
			return map[string]any{
				"name": name,
				"type": kind,
				"target": map[string]any{
					"hash": sha, "type": "commit",
					"links": map[string]any{"html": map[string]any{"href": fmt.Sprintf("%s/%s/commits/%s", base, r.fullName(), sha)}},
				},
			}
		}
		list := []any{}
		for _, c := range commits {
			list = append(list, map[string]any{"hash": c.sha, "message": c.message, "type": "commit",
				"author": map[string]any{"raw": c.authorName + " <" + c.authorEmail + ">"}})
		}
		return map[string]any{
			"push": map[string]any{"changes": []any{map[string]any{
				"old": side(ch.before), "new": side(ch.after),
				"created": created, "closed": deleted, "forced": false, "truncated": false,
				"commits": list,
			}}},
			"repository": bbRepoJSON(base, r),
			"actor":      bbUserJSON(pusher),
		}, "repo:push"
	case BitbucketDataCenter:
		typ := "UPDATE"
		if created {
			typ = "ADD"
		} else if deleted {
			typ = "DELETE"
		}
		refType := "BRANCH"
		if kind == "tag" {
			refType = "TAG"
		}
		list := []any{}
		for i := len(commits) - 1; i >= 0 && len(list) < 5; i-- {
			list = append(list, bbdcCommitJSON(commits[i]))
		}
		var toCommit any
		if head != nil {
			toCommit = bbdcCommitJSON(*head)
		}
		return map[string]any{
			"eventKey":   "repo:refs_changed",
			"date":       s.now().Format(layoutBBDCWebhookDay),
			"actor":      map[string]any{"name": pusher, "displayName": pusher, "slug": pusher},
			"repository": bbdcRepoJSON(base, r),
			"changes": []any{map[string]any{
				"ref":      map[string]any{"id": ch.ref, "displayId": name, "type": refType},
				"refId":    ch.ref,
				"fromHash": ch.before,
				"toHash":   ch.after,
				"type":     typ,
			}},
			"commits":  list,
			"toCommit": toCommit,
		}, "repo:refs_changed"
	}
	return map[string]any{}, "push"
}

func bbdcCommitJSON(c gitCommit) map[string]any {
	parents := []any{}
	for _, p := range c.parents {
		parents = append(parents, map[string]any{"id": p, "displayId": shortSHA(p, 11)})
	}
	return map[string]any{
		"id":                 c.sha,
		"displayId":          shortSHA(c.sha, 11),
		"message":            strings.TrimRight(c.message, "\n"),
		"author":             map[string]any{"name": c.authorName, "emailAddress": c.authorEmail},
		"authorTimestamp":    c.authorDate.UnixMilli(),
		"committer":          map[string]any{"name": c.committerName, "emailAddress": c.committerEmail},
		"committerTimestamp": c.committerDate.UnixMilli(),
		"parents":            parents,
	}
}

func shortSHA(sha string, n int) string {
	if len(sha) <= n {
		return sha
	}
	return sha[:n]
}

// ---- pull request events (B-WH6) ----

// emitPREvent sends PR webhooks for action (opened, closed, reopened, merged). Must not be called with s.mu held.
func (s *Server) emitPREvent(pr *pullRequest, action string) {
	s.mu.Lock()
	r := pr.repo
	p := r.provider
	fullName := r.fullName()
	s.mu.Unlock()
	if action == "reopened" && (p == BitbucketCloud || p == BitbucketDataCenter) {
		return
	}
	if len(s.subscriptionsFor(p, fullName)) == 0 {
		return
	}
	base := s.baseURL(p)
	s.mu.Lock()
	payload, event := s.prPayloadLocked(base, pr, action)
	number := pr.number
	head, baseSHA := pr.headSHA, pr.baseSHA
	ref := "refs/heads/" + pr.source
	s.mu.Unlock()
	s.deliver(webhookEvent{
		provider: p, repo: fullName, event: "pull_request", action: action, number: number,
		ref: ref, before: baseSHA, after: head, providerEvent: event, payload: payload,
	})
}

func (s *Server) prPayloadLocked(base string, pr *pullRequest, action string) (map[string]any, string) {
	r := pr.repo
	switch r.provider {
	case GitHub, Gitea, Forgejo:
		ghAction := action
		if action == "merged" {
			ghAction = "closed"
		}
		var pull, repoJSON map[string]any
		if r.provider == GitHub {
			pull, repoJSON = s.ghPullJSONLocked(base, pr), ghRepoJSON(base, r)
		} else {
			pull, repoJSON = s.gtPRJSONLocked(base, pr), gtRepoJSON(base, r)
		}
		return map[string]any{
			"action":       ghAction,
			"number":       pr.number,
			"pull_request": pull,
			"repository":   repoJSON,
			"sender":       map[string]any{"login": pr.author, "username": pr.author, "id": stableUserID(pr.author)},
		}, "pull_request"
	case GitLab:
		glAction := map[string]string{"opened": "open", "closed": "close", "reopened": "reopen", "merged": "merge"}[action]
		mr := s.glMRJSONLocked(base, pr)
		attrs := map[string]any{}
		for k, v := range mr {
			attrs[k] = v
		}
		attrs["action"] = glAction
		attrs["url"] = mr["web_url"]
		attrs["last_commit"] = map[string]any{"id": pr.headSHA}
		labels := []any{}
		for _, l := range pr.labels {
			labels = append(labels, map[string]any{"title": l})
		}
		return map[string]any{
			"object_kind": "merge_request",
			"event_type":  "merge_request",
			"user":        map[string]any{"username": pr.author, "name": pr.author},
			"project":     glProjectJSON(base, r),
			"repository": map[string]any{
				"name": r.name, "url": s.cloneURL(r), "homepage": base + "/" + r.fullName(),
			},
			"object_attributes": attrs,
			"labels":            labels,
		}, "Merge Request Hook"
	case AzureDevOps:
		eventType := "git.pullrequest.updated"
		if action == "opened" {
			eventType = "git.pullrequest.created"
		}
		return map[string]any{
			"id":              uuid.NewString(),
			"eventType":       eventType,
			"publisherId":     "tfs",
			"message":         map[string]any{"text": fmt.Sprintf("Pull request %d %s", pr.number, action)},
			"resource":        s.azPRJSONLocked(base, pr, true),
			"resourceVersion": "1.0",
			"createdDate":     s.now().UTC().Format(layoutAzure),
		}, eventType
	case BitbucketCloud:
		key := map[string]string{"opened": "pullrequest:created", "closed": "pullrequest:rejected", "merged": "pullrequest:fulfilled"}[action]
		return map[string]any{
			"pullrequest": s.bbPRJSONLocked(base, pr),
			"repository":  bbRepoJSON(base, r),
			"actor":       bbUserJSON(pr.author),
		}, key
	case BitbucketDataCenter:
		key := map[string]string{"opened": "pr:opened", "closed": "pr:declined", "merged": "pr:merged"}[action]
		return map[string]any{
			"eventKey":    key,
			"date":        s.now().Format(layoutBBDCWebhookDay),
			"actor":       map[string]any{"name": pr.author, "displayName": pr.author, "slug": pr.author},
			"pullRequest": s.bbdcPRJSONLocked(base, pr),
		}, key
	}
	return map[string]any{}, ""
}
