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
	"fmt"
	"hash"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// WebhookSubscription subscribes a URL to a provider's events (optionally of one repository).
type WebhookSubscription struct {
	Provider Provider `json:"provider"`
	Repo     string   `json:"repo,omitempty"` // fullName; empty = every repo of the provider
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	ID       int64    `json:"id"`
}

// WebhookDelivery records one webhook delivery attempt.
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

// maxDeliveries is the number of deliveries the log keeps.
const maxDeliveries = 2000

// AddWebhook stores a subscription with the next subscription ID and returns it.
func (s *Server) AddWebhook(sub WebhookSubscription) WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextHookID++
	sub.ID = s.nextHookID
	c := sub
	s.webhooks = append(s.webhooks, &c)
	return sub
}

// listWebhooks returns copies of the subscriptions.
func (s *Server) listWebhooks() []WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WebhookSubscription, 0, len(s.webhooks))
	for _, w := range s.webhooks {
		out = append(out, *w)
	}
	return out
}

// removeWebhook deletes a subscription.
func (s *Server) removeWebhook(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.webhooks {
		if w.ID == id {
			s.webhooks = append(s.webhooks[:i], s.webhooks[i+1:]...)
			return true
		}
	}
	return false
}

// WebhookDeliveries returns copies of the recorded deliveries, oldest first.
func (s *Server) WebhookDeliveries() []WebhookDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WebhookDelivery, 0, len(s.deliveries))
	for _, d := range s.deliveries {
		out = append(out, copyDelivery(d))
	}
	return out
}

func copyDelivery(d *WebhookDelivery) WebhookDelivery {
	c := *d
	c.Headers = make(map[string]string, len(d.Headers))
	for k, v := range d.Headers {
		c.Headers[k] = v
	}
	c.Payload = append(json.RawMessage(nil), d.Payload...)
	return c
}

// matchingHooksLocked returns the subscriptions receiving events of r. Caller holds s.mu.
func (s *Server) matchingHooksLocked(r *repo) []WebhookSubscription {
	var out []WebhookSubscription
	for _, w := range s.webhooks {
		if w.Provider != r.provider {
			continue
		}
		if w.Repo != "" && !strings.EqualFold(w.Repo, r.fullName()) {
			continue
		}
		out = append(out, *w)
	}
	return out
}

// hookEvent is an event ready to be delivered.
type hookEvent struct {
	provider Provider
	repo     string
	event    string // push | pull_request
	ref      string
	before   string
	after    string
	action   string
	number   int
	eventKey string // provider-native event name used in headers
	body     []byte
}

// dispatch records and (asynchronously) sends ev to every subscription in subs.
func (s *Server) dispatch(ev hookEvent, subs []WebhookSubscription, instance string) {
	if len(subs) == 0 {
		return
	}
	s.mu.Lock()
	b := s.behavior[ev.provider]
	s.mu.Unlock()
	for _, sub := range subs {
		id := uuid.NewString()
		d := &WebhookDelivery{
			Time:           s.now(),
			Headers:        webhookHeaders(ev, sub, id, instance),
			ID:             id,
			Provider:       ev.provider,
			Repo:           ev.repo,
			Event:          ev.event,
			Ref:            ev.ref,
			Before:         ev.before,
			After:          ev.after,
			Action:         ev.action,
			URL:            sub.URL,
			Payload:        append(json.RawMessage(nil), ev.body...),
			SubscriptionID: sub.ID,
			Number:         ev.number,
		}
		drop := b.WebhookDropRate > 0 && rand.Float64() < b.WebhookDropRate
		d.Dropped = drop
		s.mu.Lock()
		s.deliveries = append(s.deliveries, d)
		if n := len(s.deliveries); n > maxDeliveries {
			s.deliveries = append([]*WebhookDelivery(nil), s.deliveries[n-maxDeliveries:]...)
		}
		headers := make(map[string]string, len(d.Headers))
		for k, v := range d.Headers {
			headers[k] = v
		}
		s.mu.Unlock()
		if drop {
			continue
		}
		s.bgWG.Add(1)
		go s.send(d, headers, ev.body, b.WebhookDelay.Duration)
	}
}

// send performs one delivery after delay and records the outcome.
func (s *Server) send(d *WebhookDelivery, headers map[string]string, body []byte, delay time.Duration) {
	defer s.bgWG.Done()
	ctx := s.background()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			s.setDeliveryResult(d, 0, "server shutting down")
			return
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		s.setDeliveryResult(d, 0, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header[k] = []string{v}
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		s.setDeliveryResult(d, 0, err.Error())
		return
	}
	_ = resp.Body.Close()
	s.setDeliveryResult(d, resp.StatusCode, "")
}

func (s *Server) setDeliveryResult(d *WebhookDelivery, status int, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.StatusCode = status
	d.Error = errMsg
}

// webhookHeaders builds the provider's delivery headers (B-WH3).
func webhookHeaders(ev hookEvent, sub WebhookSubscription, id, instance string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	body := ev.body
	sig256 := ""
	sig1 := ""
	if sub.Secret != "" {
		sig256 = hmacHex(sha256.New, sub.Secret, body)
		sig1 = hmacHex(sha1.New, sub.Secret, body)
	}
	switch ev.provider {
	case GitHub:
		h["X-Github-Event"] = ev.eventKey
		h["X-Github-Delivery"] = id
		h["X-Github-Hook-Id"] = strconv.FormatInt(sub.ID, 10)
		h["X-Github-Hook-Installation-Target-Type"] = "repository"
		h["User-Agent"] = "GitHub-Hookshot/scmserver"
		if sub.Secret != "" {
			h["X-Hub-Signature-256"] = "sha256=" + sig256
			h["X-Hub-Signature"] = "sha1=" + sig1
		}
	case GitLab:
		h["X-Gitlab-Event"] = ev.eventKey
		h["X-Gitlab-Event-Uuid"] = id
		h["X-Gitlab-Webhook-Uuid"] = uuid.NewSHA1(uuid.NameSpaceURL, []byte("gitlab-hook-"+strconv.FormatInt(sub.ID, 10))).String()
		h["X-Gitlab-Instance"] = instance
		h["User-Agent"] = "GitLab/17.5.0"
		if sub.Secret != "" {
			h["X-Gitlab-Token"] = sub.Secret
		}
	case Gitea, Forgejo:
		prefixes := []string{"X-Gitea", "X-Gogs"}
		if ev.provider == Forgejo {
			prefixes = append(prefixes, "X-Forgejo")
		}
		for _, pfx := range prefixes {
			h[pfx+"-Delivery"] = id
			h[pfx+"-Event"] = ev.eventKey
			h[pfx+"-Event-Type"] = ev.eventKey
			if sub.Secret != "" {
				h[pfx+"-Signature"] = sig256
			}
		}
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha1=" + sig1
			h["X-Hub-Signature-256"] = "sha256=" + sig256
		}
		h["X-GitHub-Delivery"] = id
		h["X-GitHub-Event"] = ev.eventKey
		h["X-GitHub-Event-Type"] = ev.eventKey
		h["User-Agent"] = "Go-http-client/1.1"
	case BitbucketCloud:
		h["X-Event-Key"] = ev.eventKey
		h["X-Hook-Uuid"] = "{" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("bitbucket-hook-"+strconv.FormatInt(sub.ID, 10))).String() + "}"
		h["X-Request-Uuid"] = id
		h["X-Attempt-Number"] = "1"
		h["User-Agent"] = "Bitbucket-Webhooks/2.0"
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha256=" + sig256
		}
	case AzureDevOps:
		h["Content-Type"] = "application/json; charset=utf-8"
		h["X-Vss-Activityid"] = id
		h["X-Vss-Subscriptionid"] = uuid.NewSHA1(uuid.NameSpaceURL, []byte("azure-hook-"+strconv.FormatInt(sub.ID, 10))).String()
		if sub.Secret != "" {
			h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte("scmserver:"+sub.Secret))
		}
	case BitbucketDataCenter:
		h["X-Event-Key"] = ev.eventKey
		h["X-Request-ID"] = id
		if sub.Secret != "" {
			h["X-Hub-Signature"] = "sha256=" + sig256
		}
	default:
	}
	return h
}

func hmacHex(fn func() hash.Hash, secret string, body []byte) string {
	m := hmac.New(fn, []byte(secret))
	_, _ = m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// ---- push events (B-WH4) ----

// emitPush emits push deliveries for one changed ref. Caller must not hold s.mu.
func (s *Server) emitPush(r *repo, c refChange, pusher string) {
	s.mu.Lock()
	subs := s.matchingHooksLocked(r)
	s.mu.Unlock()
	if len(subs) == 0 {
		return
	}
	base := s.publicBaseURL(r.provider)
	commits := s.logCommits(r.dir, c.before, c.after, 20)
	// Oldest first, as providers send them.
	for i, j := 0, len(commits)-1; i < j; i, j = i+1, j-1 {
		commits[i], commits[j] = commits[j], commits[i]
	}
	if pusher == "" {
		pusher = "scmserver"
	}

	s.mu.Lock()
	payload, eventKey := s.pushPayloadLocked(r, c, pusher, commits, base)
	fullName := r.fullName()
	s.mu.Unlock()

	body, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("marshal push payload", "error", err)
		return
	}
	s.dispatch(hookEvent{
		provider: r.provider,
		repo:     fullName,
		event:    "push",
		ref:      c.ref,
		before:   c.before,
		after:    c.after,
		eventKey: eventKey,
		body:     body,
	}, subs, base)
}

// pushPayloadLocked builds the provider's push payload. Caller holds s.mu.
func (s *Server) pushPayloadLocked(r *repo, c refChange, pusher string, commits []commitInfo, base string) (map[string]any, string) {
	shortRef := strings.TrimPrefix(strings.TrimPrefix(c.ref, "refs/heads/"), "refs/tags/")
	isTag := strings.HasPrefix(c.ref, "refs/tags/")
	created := c.before == zeroSHA
	deleted := c.after == zeroSHA
	email := pusher + "@users.noreply." + string(r.provider) + ".test"
	switch r.provider {
	case GitHub, Gitea, Forgejo:
		var repoJSON map[string]any
		if r.provider == GitHub {
			repoJSON = s.ghRepoJSONLocked(r, base)
		} else {
			repoJSON = gtRepoJSON(r, base)
		}
		list := make([]any, 0, len(commits))
		for _, cm := range commits {
			list = append(list, ghHookCommit(r, cm, base))
		}
		var head any
		if len(commits) > 0 {
			head = ghHookCommit(r, commits[len(commits)-1], base)
		}
		return map[string]any{
			"ref":         c.ref,
			"before":      c.before,
			"after":       c.after,
			"created":     created,
			"deleted":     deleted,
			"forced":      false,
			"base_ref":    nil,
			"compare":     base + "/" + r.fullName() + "/compare/" + c.before + "..." + c.after,
			"commits":     list,
			"head_commit": head,
			"repository":  repoJSON,
			"pusher":      map[string]any{"name": pusher, "email": email, "login": pusher, "username": pusher},
			"sender":      map[string]any{"login": pusher, "id": stableUserID("user:" + pusher), "username": pusher},
		}, "push"
	case GitLab:
		list := make([]any, 0, len(commits))
		for _, cm := range commits {
			title, _, _ := strings.Cut(cm.message, "\n")
			list = append(list, map[string]any{
				"id":        cm.sha,
				"message":   cm.message,
				"title":     title,
				"timestamp": cm.when.Format(time.RFC3339),
				"url":       base + "/" + r.fullName() + "/-/commit/" + cm.sha,
				"author":    map[string]any{"name": cm.authorName, "email": cm.authorEmail},
				"added":     []string{},
				"modified":  []string{},
				"removed":   []string{},
			})
		}
		var checkout any = c.after
		if deleted {
			checkout = nil
		}
		event := "push"
		key := "Push Hook"
		if isTag {
			event = "tag_push"
			key = "Tag Push Hook"
		}
		return map[string]any{
			"object_kind":         event,
			"event_name":          event,
			"before":              c.before,
			"after":               c.after,
			"ref":                 c.ref,
			"checkout_sha":        checkout,
			"user_id":             stableUserID("user:" + pusher),
			"user_name":           pusher,
			"user_username":       pusher,
			"user_email":          email,
			"project_id":          r.id,
			"project":             s.glProjectJSONLocked(r, base),
			"repository":          map[string]any{"name": r.name, "url": glCloneURL(r, base), "homepage": base + "/" + r.fullName(), "git_http_url": glCloneURL(r, base)},
			"commits":             list,
			"total_commits_count": len(list),
		}, key
	case AzureDevOps:
		list := make([]any, 0, len(commits))
		for _, cm := range commits {
			list = append(list, map[string]any{
				"commitId": cm.sha,
				"comment":  cm.message,
				"author":   map[string]any{"name": cm.authorName, "email": cm.authorEmail, "date": ts(AzureDevOps, cm.when)},
				"url":      base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid + "/commits/" + cm.sha,
			})
		}
		now := s.now()
		return map[string]any{
			"id":          uuid.NewString(),
			"eventType":   "git.push",
			"publisherId": "tfs",
			"message":     map[string]any{"text": pusher + " pushed updates to " + r.name + ":" + shortRef},
			"resource": map[string]any{
				"refUpdates": []any{map[string]any{"name": c.ref, "oldObjectId": c.before, "newObjectId": c.after}},
				"repository": azRepoJSON(r, base),
				"pushedBy":   map[string]any{"displayName": pusher, "uniqueName": pusher, "id": uuid.NewSHA1(uuid.NameSpaceURL, []byte(pusher)).String()},
				"pushId":     s.nextIDLocked(),
				"date":       ts(AzureDevOps, now),
				"commits":    list,
			},
			"createdDate": ts(AzureDevOps, now),
		}, "git.push"
	case BitbucketCloud:
		kind := "branch"
		if isTag {
			kind = "tag"
		}
		var oldRef, newRef any
		if !created {
			oldRef = map[string]any{"name": shortRef, "type": kind, "target": map[string]any{"hash": c.before, "type": "commit"}}
		}
		if !deleted {
			newRef = map[string]any{"name": shortRef, "type": kind, "target": map[string]any{"hash": c.after, "type": "commit"}}
		}
		list := make([]any, 0, len(commits))
		for _, cm := range commits {
			list = append(list, map[string]any{"hash": cm.sha, "message": cm.message, "type": "commit"})
		}
		actor := bbUserJSON(pusher)
		return map[string]any{
			"push": map[string]any{"changes": []any{map[string]any{
				"old":     oldRef,
				"new":     newRef,
				"created": created,
				"closed":  deleted,
				"forced":  false,
				"commits": list,
			}}},
			"repository": bbRepoJSON(r, base),
			"actor":      actor,
		}, "repo:push"
	case BitbucketDataCenter:
		typ := "UPDATE"
		if created {
			typ = "ADD"
		} else if deleted {
			typ = "DELETE"
		}
		refType := "BRANCH"
		if isTag {
			refType = "TAG"
		}
		var list []any
		for i := len(commits) - 1; i >= 0 && len(list) < 5; i-- {
			list = append(list, bbdcCommitJSON(commits[i]))
		}
		if list == nil {
			list = []any{}
		}
		var toCommit any
		if len(commits) > 0 {
			toCommit = bbdcCommitJSON(commits[len(commits)-1])
		} else if !deleted {
			toCommit = map[string]any{"id": c.after, "displayId": shortSHA(c.after, 11)}
		}
		return map[string]any{
			"eventKey":   "repo:refs_changed",
			"date":       s.now().Format(bbdcWebhookTime),
			"actor":      map[string]any{"name": pusher, "displayName": pusher, "emailAddress": email},
			"repository": bbdcRepoJSON(r, base),
			"changes": []any{map[string]any{
				"ref":      map[string]any{"id": c.ref, "displayId": shortRef, "type": refType},
				"refId":    c.ref,
				"fromHash": c.before,
				"toHash":   c.after,
				"type":     typ,
			}},
			"commits":  list,
			"toCommit": toCommit,
		}, "repo:refs_changed"
	default:
		return map[string]any{"ref": c.ref, "before": c.before, "after": c.after}, "push"
	}
}

// ghHookCommit renders a commit of a GitHub-style push payload.
func ghHookCommit(r *repo, cm commitInfo, base string) map[string]any {
	person := map[string]any{"name": cm.authorName, "email": cm.authorEmail, "username": cm.authorName}
	return map[string]any{
		"id":        cm.sha,
		"distinct":  true,
		"message":   cm.message,
		"timestamp": cm.when.Format(time.RFC3339),
		"url":       base + "/" + r.fullName() + "/commit/" + cm.sha,
		"author":    person,
		"committer": person,
		"added":     []string{},
		"removed":   []string{},
		"modified":  []string{},
	}
}

// bbdcCommitJSON renders a Bitbucket Data Center commit.
func bbdcCommitJSON(cm commitInfo) map[string]any {
	return map[string]any{
		"id":              cm.sha,
		"displayId":       shortSHA(cm.sha, 11),
		"message":         cm.message,
		"author":          map[string]any{"name": cm.authorName, "emailAddress": cm.authorEmail},
		"authorTimestamp": cm.when.UnixMilli(),
	}
}

// shortSHA returns the first n characters of sha.
func shortSHA(sha string, n int) string {
	if len(sha) <= n {
		return sha
	}
	return sha[:n]
}

// ---- pull request events (B-WH6) ----

// emitPREvent emits the provider's pull request event for action (opened|closed|reopened|merged). Caller must
// not hold s.mu.
func (s *Server) emitPREvent(r *repo, prID int64, action, actor string) {
	base := s.publicBaseURL(r.provider)
	s.mu.Lock()
	subs := s.matchingHooksLocked(r)
	pr := s.prs[prID]
	if len(subs) == 0 || pr == nil {
		s.mu.Unlock()
		return
	}
	if (r.provider == BitbucketCloud || r.provider == BitbucketDataCenter) && action == "reopened" {
		s.mu.Unlock()
		return
	}
	if actor == "" {
		actor = pr.author
	}
	payload, eventKey := s.prPayloadLocked(r, pr, action, actor, base)
	number := pr.number
	head := pr.headSHA
	fullName := r.fullName()
	ref := "refs/heads/" + pr.source
	s.mu.Unlock()

	body, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("marshal pull request payload", "error", err)
		return
	}
	s.dispatch(hookEvent{
		provider: r.provider,
		repo:     fullName,
		event:    "pull_request",
		ref:      ref,
		after:    head,
		action:   action,
		number:   number,
		eventKey: eventKey,
		body:     body,
	}, subs, base)
}

// prPayloadLocked builds the provider's pull request event payload. Caller holds s.mu.
func (s *Server) prPayloadLocked(r *repo, pr *pullRequest, action, actor, base string) (map[string]any, string) {
	switch r.provider {
	case GitHub, Gitea, Forgejo:
		ghAction := action
		if action == "merged" {
			ghAction = "closed"
		}
		var pull, repoJSON map[string]any
		if r.provider == GitHub {
			pull = s.ghPullJSONLocked(r, pr, base)
			repoJSON = s.ghRepoJSONLocked(r, base)
		} else {
			pull = s.gtPullJSONLocked(r, pr, base)
			repoJSON = gtRepoJSON(r, base)
		}
		return map[string]any{
			"action":       ghAction,
			"number":       pr.number,
			"pull_request": pull,
			"repository":   repoJSON,
			"sender":       map[string]any{"login": actor, "id": stableUserID("user:" + actor), "username": actor},
		}, "pull_request"
	case GitLab:
		glAction := map[string]string{"opened": "open", "closed": "close", "reopened": "reopen", "merged": "merge"}[action]
		mr := s.glMRJSONLocked(r, pr, base)
		attrs := map[string]any{}
		for k, v := range mr {
			attrs[k] = v
		}
		attrs["action"] = glAction
		attrs["last_commit"] = map[string]any{"id": pr.headSHA}
		attrs["url"] = mr["web_url"]
		labels := make([]any, 0, len(pr.labels))
		for _, l := range pr.labels {
			labels = append(labels, map[string]any{"title": l, "name": l})
		}
		return map[string]any{
			"object_kind":       "merge_request",
			"event_type":        "merge_request",
			"user":              map[string]any{"username": actor, "name": actor, "id": stableUserID("user:" + actor)},
			"project":           s.glProjectJSONLocked(r, base),
			"repository":        map[string]any{"name": r.name, "url": glCloneURL(r, base), "homepage": base + "/" + r.fullName()},
			"object_attributes": attrs,
			"labels":            labels,
		}, "Merge Request Hook"
	case AzureDevOps:
		eventType := "git.pullrequest.updated"
		if action == "opened" {
			eventType = "git.pullrequest.created"
		}
		return map[string]any{
			"id":          uuid.NewString(),
			"eventType":   eventType,
			"publisherId": "tfs",
			"message":     map[string]any{"text": fmt.Sprintf("%s %s pull request %d (%s)", actor, action, pr.number, pr.title)},
			"resource":    s.azPRJSONLocked(r, pr, base, true),
			"createdDate": ts(AzureDevOps, s.now()),
		}, eventType
	case BitbucketCloud:
		key := map[string]string{"opened": "pullrequest:created", "closed": "pullrequest:rejected", "merged": "pullrequest:fulfilled"}[action]
		return map[string]any{
			"pullrequest": s.bbPRJSONLocked(r, pr, base),
			"repository":  bbRepoJSON(r, base),
			"actor":       bbUserJSON(actor),
		}, key
	case BitbucketDataCenter:
		key := map[string]string{"opened": "pr:opened", "closed": "pr:declined", "merged": "pr:merged"}[action]
		return map[string]any{
			"eventKey":    key,
			"date":        s.now().Format(bbdcWebhookTime),
			"actor":       map[string]any{"name": actor, "displayName": actor},
			"pullRequest": s.bbdcPRJSONLocked(r, pr, base),
		}, key
	default:
		return map[string]any{"action": action, "number": pr.number}, action
	}
}
