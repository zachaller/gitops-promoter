package scmserver

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // X-Hub-Signature is defined as HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// WebhookSubscription subscribes a URL to a provider's events.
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

const (
	maxWebhookDeliveries = 2000
	webhookTimeout       = 15 * time.Second
	pushCommitLimit      = 20
)

// AddWebhook stores a subscription with the next subscription ID.
func (s *Server) AddWebhook(sub WebhookSubscription) WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextHookID++
	sub.ID = s.nextHookID
	s.webhooks = append(s.webhooks, sub)
	return sub
}

// Webhooks returns copies of every subscription.
func (s *Server) webhookList() []WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]WebhookSubscription{}, s.webhooks...)
}

// deleteWebhook removes a subscription.
func (s *Server) deleteWebhook(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, sub := range s.webhooks {
		if sub.ID == id {
			s.webhooks = append(s.webhooks[:i], s.webhooks[i+1:]...)
			return true
		}
	}
	return false
}

// WebhookDeliveries returns copies of the delivery log, oldest first.
func (s *Server) WebhookDeliveries() []WebhookDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WebhookDelivery, len(s.deliveries))
	for i, d := range s.deliveries {
		out[i] = copyDelivery(d)
	}
	return out
}

func copyDelivery(d WebhookDelivery) WebhookDelivery {
	h := make(map[string]string, len(d.Headers))
	for k, v := range d.Headers {
		h[k] = v
	}
	d.Headers = h
	d.Payload = append(json.RawMessage{}, d.Payload...)
	return d
}

// subscriptionsLocked returns the subscriptions receiving events of r. Callers hold s.mu.
func (s *Server) subscriptionsLocked(r *repo) []WebhookSubscription {
	var out []WebhookSubscription
	for _, sub := range s.webhooks {
		if sub.Provider != r.provider {
			continue
		}
		if sub.Repo != "" && !strings.EqualFold(sub.Repo, r.fullName()) {
			continue
		}
		out = append(out, sub)
	}
	return out
}

// webhookEvent is an event to deliver to every matching subscription.
type webhookEvent struct {
	payload any
	repo    *repo
	event   string // push | pull_request
	native  string // provider-native event name (header value)
	ref     string
	before  string
	after   string
	action  string
	number  int
}

// dispatch builds the deliveries of ev and sends them asynchronously (B-WH2). Callers hold s.mu.
func (s *Server) dispatchLocked(ev webhookEvent) {
	subs := s.subscriptionsLocked(ev.repo)
	if len(subs) == 0 || s.closing {
		return
	}
	body, err := json.Marshal(ev.payload)
	if err != nil {
		s.logger.Error("marshal webhook payload", "error", err)
		return
	}
	b := s.behaviorLocked(ev.repo.provider)
	for _, sub := range subs {
		d := WebhookDelivery{
			Time:           s.now(),
			ID:             uuid.NewString(),
			Provider:       ev.repo.provider,
			Repo:           ev.repo.fullName(),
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
		d.Headers = webhookHeaders(ev, sub, d.ID, body)
		s.deliveryWG.Add(1)
		go s.deliver(d, b.WebhookDelay.Duration, b.WebhookDropRate)
	}
}

// deliver sends one delivery after delay and records the outcome.
func (s *Server) deliver(d WebhookDelivery, delay time.Duration, dropRate float64) {
	defer s.deliveryWG.Done()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-s.ctx.Done():
			t.Stop()
		}
	}
	if dropRate > 0 && rand.Float64() < dropRate {
		d.Dropped = true
		s.recordDelivery(d)
		return
	}
	req, err := http.NewRequest(http.MethodPost, d.URL, bytes.NewReader(d.Payload))
	if err != nil {
		d.Error = err.Error()
		s.recordDelivery(d)
		return
	}
	for k, v := range d.Headers {
		req.Header[k] = []string{v} // keep non-canonical keys verbatim
	}
	client := &http.Client{Timeout: webhookTimeout}
	resp, err := client.Do(req)
	if err != nil {
		d.Error = err.Error()
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		d.StatusCode = resp.StatusCode
	}
	s.recordDelivery(d)
}

func (s *Server) recordDelivery(d WebhookDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deliveries = append(s.deliveries, d)
	if over := len(s.deliveries) - maxWebhookDeliveries; over > 0 {
		s.deliveries = append([]WebhookDelivery{}, s.deliveries[over:]...)
	}
}

func signSHA256(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func signSHA1(secret string, body []byte) string {
	m := hmac.New(sha1.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// webhookHeaders returns the provider's delivery headers (B-WH3).
func webhookHeaders(ev webhookEvent, sub WebhookSubscription, id string, body []byte) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	secret := sub.Secret
	switch ev.repo.provider {
	case GitHub:
		h["X-Github-Event"] = ev.native
		h["X-Github-Delivery"] = id
		h["X-Github-Hook-Id"] = itoa64(sub.ID)
		h["X-Github-Hook-Installation-Target-Type"] = "repository"
		h["X-Github-Hook-Installation-Target-Id"] = itoa64(ev.repo.id)
		h["User-Agent"] = "GitHub-Hookshot/scmserver"
		if secret != "" {
			h["X-Hub-Signature-256"] = "sha256=" + signSHA256(secret, body)
			h["X-Hub-Signature"] = "sha1=" + signSHA1(secret, body)
		}
	case GitLab:
		h["X-Gitlab-Event"] = ev.native
		h["X-Gitlab-Event-Uuid"] = id
		h["X-Gitlab-Webhook-Uuid"] = uuid.NewSHA1(uuid.NameSpaceURL, []byte(itoa64(sub.ID))).String()
		h["X-Gitlab-Instance"] = "https://gitlab.scmserver.test"
		h["User-Agent"] = "GitLab/17.5.0"
		if secret != "" {
			h["X-Gitlab-Token"] = secret
		}
	case Gitea, Forgejo:
		prefixes := []string{"X-Gitea", "X-Gogs"}
		if ev.repo.provider == Forgejo {
			prefixes = append(prefixes, "X-Forgejo")
		}
		sig := ""
		if secret != "" {
			sig = signSHA256(secret, body)
		}
		for _, p := range prefixes {
			h[p+"-Delivery"] = id
			h[p+"-Event"] = ev.native
			h[p+"-Event-Type"] = ev.native
			if secret != "" {
				h[p+"-Signature"] = sig
			}
		}
		if secret != "" {
			h["X-Hub-Signature"] = "sha1=" + signSHA1(secret, body)
			h["X-Hub-Signature-256"] = "sha256=" + sig
		}
		h["X-GitHub-Delivery"] = id
		h["X-GitHub-Event"] = ev.native
		h["X-GitHub-Event-Type"] = ev.native
		h["User-Agent"] = "Go-http-client/1.1"
	case BitbucketCloud:
		h["X-Event-Key"] = ev.native
		h["X-Hook-Uuid"] = "{" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("hook-"+itoa64(sub.ID))).String() + "}"
		h["X-Request-Uuid"] = id
		h["X-Attempt-Number"] = "1"
		h["User-Agent"] = "Bitbucket-Webhooks/2.0"
		if secret != "" {
			h["X-Hub-Signature"] = "sha256=" + signSHA256(secret, body)
		}
	case AzureDevOps:
		h["Content-Type"] = jsonContentType
		h["X-Vss-Activityid"] = id
		h["X-Vss-Subscriptionid"] = uuid.NewSHA1(uuid.NameSpaceURL, []byte("sub-"+itoa64(sub.ID))).String()
		if secret != "" {
			h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte("scmserver:"+secret))
		}
	case BitbucketDataCenter:
		h["X-Event-Key"] = ev.native
		h["X-Request-Id"] = id
		if secret != "" {
			h["X-Hub-Signature"] = "sha256=" + signSHA256(secret, body)
		}
	}
	return h
}

// ---- push events (B-WH4) ----

// emitPush emits push deliveries for one ref change of r. Callers hold r.gitMu but not s.mu.
func (s *Server) emitPush(r *repo, c refChange, pusher string) {
	s.mu.Lock()
	hasSubs := len(s.subscriptionsLocked(r)) > 0
	s.mu.Unlock()
	if !hasSubs {
		return
	}
	base := s.baseURL(r.provider)
	commits := s.logCommits(r.dir, c.old, c.new, pushCommitLimit)
	// commits are newest first; webhook payloads list them oldest first.
	ordered := make([]gitCommit, len(commits))
	for i, cm := range commits {
		ordered[len(commits)-1-i] = cm
	}
	var payload any
	native := "push"
	switch r.provider {
	case GitHub, Gitea, Forgejo:
		payload = s.githubStylePush(r, c, pusher, ordered, base)
	case GitLab:
		native = "Push Hook"
		payload = s.gitlabPush(r, c, pusher, ordered, base)
	case AzureDevOps:
		payload = s.azurePush(r, c, pusher, ordered, base)
	case BitbucketCloud:
		native = "repo:push"
		payload = s.bitbucketPush(r, c, pusher, ordered, base)
	case BitbucketDataCenter:
		native = "repo:refs_changed"
		payload = s.bbdcPush(r, c, pusher, commits, base)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchLocked(webhookEvent{
		payload: payload, repo: r, event: "push", native: native,
		ref: c.ref, before: c.old, after: c.new,
	})
}

func shortRef(ref string) string {
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b
	}
	if t, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return t
	}
	return ref
}

func (s *Server) githubStylePush(r *repo, c refChange, pusher string, commits []gitCommit, base string) obj {
	webBase := base
	list := make([]obj, 0, len(commits))
	for _, cm := range commits {
		list = append(list, obj{
			"id":        cm.sha,
			"tree_id":   "",
			"message":   cm.message,
			"timestamp": cm.date.UTC().Format(time.RFC3339),
			"url":       webBase + "/" + r.fullName() + "/commit/" + cm.sha,
			"author":    obj{"name": cm.authorName, "email": cm.authorEmail, "username": cm.authorName},
			"committer": obj{"name": cm.authorName, "email": cm.authorEmail, "username": cm.authorName},
			"added":     []string{},
			"removed":   []string{},
			"modified":  []string{},
			"distinct":  true,
		})
	}
	var head any
	if len(list) > 0 {
		head = list[len(list)-1]
	}
	repoJSON := s.githubWebhookRepo(r, base)
	return obj{
		"ref":           c.ref,
		"before":        c.old,
		"after":         c.new,
		"created":       c.old == zeroSHA,
		"deleted":       c.new == zeroSHA,
		"forced":        false,
		"base_ref":      nil,
		"compare":       webBase + "/" + r.fullName() + "/compare/" + c.old + "..." + c.new,
		"commits":       list,
		"head_commit":   head,
		"repository":    repoJSON,
		"pusher":        obj{"name": pusher, "email": userIdentity(r.provider, pusher).email, "login": pusher, "username": pusher},
		"sender":        obj{"login": pusher, "id": stableUserID("user:" + pusher), "username": pusher, "type": "User"},
		"total_commits": len(list),
	}
}

// githubWebhookRepo renders the repository object of GitHub, Gitea and Forgejo webhooks.
func (s *Server) githubWebhookRepo(r *repo, base string) obj {
	if r.provider == GitHub {
		return githubRepoJSON(r, base)
	}
	return giteaRepoJSON(r, base)
}

func (s *Server) gitlabPush(r *repo, c refChange, pusher string, commits []gitCommit, base string) obj {
	list := make([]obj, 0, len(commits))
	for _, cm := range commits {
		title, _, _ := strings.Cut(cm.message, "\n")
		list = append(list, obj{
			"id":        cm.sha,
			"message":   cm.message,
			"title":     title,
			"timestamp": cm.date.UTC().Format(time.RFC3339),
			"url":       base + "/" + r.fullName() + "/-/commit/" + cm.sha,
			"author":    obj{"name": cm.authorName, "email": cm.authorEmail},
			"added":     []string{},
			"modified":  []string{},
			"removed":   []string{},
		})
	}
	var checkout any
	if c.new != zeroSHA {
		checkout = c.new
	}
	kind := "push"
	if strings.HasPrefix(c.ref, "refs/tags/") {
		kind = "tag_push"
	}
	project := gitlabProjectJSON(r, base)
	return obj{
		"object_kind":         kind,
		"event_name":          kind,
		"before":              c.old,
		"after":               c.new,
		"ref":                 c.ref,
		"ref_protected":       false,
		"checkout_sha":        checkout,
		"user_id":             stableUserID("user:" + pusher),
		"user_name":           pusher,
		"user_username":       pusher,
		"user_email":          userIdentity(r.provider, pusher).email,
		"project_id":          r.id,
		"project":             project,
		"repository":          obj{"name": r.name, "url": project["http_url_to_repo"], "homepage": project["web_url"], "git_http_url": project["http_url_to_repo"]},
		"commits":             list,
		"total_commits_count": len(list),
	}
}

func (s *Server) azurePush(r *repo, c refChange, pusher string, commits []gitCommit, base string) obj {
	list := make([]obj, 0, len(commits))
	for i := len(commits) - 1; i >= 0; i-- {
		cm := commits[i]
		list = append(list, obj{
			"commitId": cm.sha,
			"author":   obj{"name": cm.authorName, "email": cm.authorEmail, "date": fmtTime(AzureDevOps, cm.date)},
			"comment":  cm.message,
			"url":      base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid + "/commits/" + cm.sha,
		})
	}
	now := s.now()
	return obj{
		"subscriptionId":  "00000000-0000-0000-0000-000000000000",
		"notificationId":  1,
		"id":              uuid.NewString(),
		"eventType":       "git.push",
		"publisherId":     "tfs",
		"message":         obj{"text": pusher + " pushed updates to " + r.name + ":" + shortRef(c.ref)},
		"detailedMessage": obj{"text": pusher + " pushed updates to " + r.name + ":" + shortRef(c.ref)},
		"resource": obj{
			"commits":    list,
			"refUpdates": []obj{{"name": c.ref, "oldObjectId": c.old, "newObjectId": c.new}},
			"repository": azureRepoJSON(r, base),
			"pushedBy":   azureIdentity(pusher),
			"pushId":     now.UnixNano() % 1000000,
			"date":       fmtTime(AzureDevOps, now),
			"url":        base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid + "/pushes",
		},
		"resourceVersion":    "1.0",
		"resourceContainers": obj{"project": obj{"id": r.projectUUID}},
		"createdDate":        fmtTime(AzureDevOps, now),
	}
}

func (s *Server) bitbucketPush(r *repo, c refChange, pusher string, commits []gitCommit, base string) obj {
	kind := "branch"
	if strings.HasPrefix(c.ref, "refs/tags/") {
		kind = "tag"
	}
	name := shortRef(c.ref)
	side := func(sha string) any {
		if sha == zeroSHA {
			return nil
		}
		return obj{"name": name, "type": kind, "target": obj{"hash": sha, "type": "commit"}}
	}
	list := make([]obj, 0, len(commits))
	for i := len(commits) - 1; i >= 0; i-- {
		cm := commits[i]
		list = append(list, obj{
			"hash":    cm.sha,
			"type":    "commit",
			"message": cm.message + "\n",
			"date":    fmtTime(BitbucketCloud, cm.date),
			"author":  obj{"raw": cm.authorName + " <" + cm.authorEmail + ">", "type": "author"},
		})
	}
	return obj{
		"push": obj{"changes": []obj{{
			"old":       side(c.old),
			"new":       side(c.new),
			"created":   c.old == zeroSHA,
			"closed":    c.new == zeroSHA,
			"forced":    false,
			"truncated": false,
			"commits":   list,
		}}},
		"repository": bitbucketRepoJSON(r, base),
		"actor":      bitbucketUser(pusher),
	}
}

func (s *Server) bbdcPush(r *repo, c refChange, pusher string, commits []gitCommit, base string) obj {
	typ := "UPDATE"
	switch {
	case c.old == zeroSHA:
		typ = "ADD"
	case c.new == zeroSHA:
		typ = "DELETE"
	}
	refType := "BRANCH"
	if strings.HasPrefix(c.ref, "refs/tags/") {
		refType = "TAG"
	}
	render := func(cm gitCommit) obj {
		parents := make([]obj, 0, len(cm.parents))
		for _, p := range cm.parents {
			parents = append(parents, obj{"id": p, "displayId": shortSHA(p, 11)})
		}
		return obj{
			"id":                 cm.sha,
			"displayId":          shortSHA(cm.sha, 11),
			"message":            cm.message,
			"author":             obj{"name": cm.authorName, "emailAddress": cm.authorEmail},
			"authorTimestamp":    cm.date.UnixMilli(),
			"committer":          obj{"name": cm.authorName, "emailAddress": cm.authorEmail},
			"committerTimestamp": cm.date.UnixMilli(),
			"parents":            parents,
		}
	}
	list := make([]obj, 0, 5)
	for i, cm := range commits {
		if i >= 5 {
			break
		}
		list = append(list, render(cm))
	}
	var toCommit any
	if len(commits) > 0 {
		toCommit = render(commits[0])
	}
	return obj{
		"eventKey":   "repo:refs_changed",
		"date":       s.now().Format("2006-01-02T15:04:05-0700"),
		"actor":      bbdcUser(pusher),
		"repository": bbdcRepoJSON(r, base),
		"changes": []obj{{
			"ref":      obj{"id": c.ref, "displayId": shortRef(c.ref), "type": refType},
			"refId":    c.ref,
			"fromHash": c.old,
			"toHash":   c.new,
			"type":     typ,
		}},
		"commits":  list,
		"toCommit": toCommit,
	}
}

func shortSHA(sha string, n int) string {
	if len(sha) <= n {
		return sha
	}
	return sha[:n]
}

// ---- pull request events (B-WH6) ----

// emitPREvent emits the pull request webhook for action (opened|closed|reopened|merged). Callers do not hold s.mu.
func (s *Server) emitPREvent(pr *pullRequest, action, actor string) {
	r := pr.repo
	p := r.provider
	if action == "reopened" && (p == BitbucketCloud || p == BitbucketDataCenter) {
		return
	}
	base := s.baseURL(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subscriptionsLocked(r)) == 0 {
		return
	}
	var payload any
	native := "pull_request"
	switch p {
	case GitHub, Gitea, Forgejo:
		bodyAction := action
		if action == "merged" {
			bodyAction = "closed"
		}
		var pull obj
		if p == GitHub {
			pull = s.githubPullLocked(pr, base)
		} else {
			pull = s.giteaPullLocked(pr, base)
		}
		payload = obj{
			"action":       bodyAction,
			"number":       pr.number,
			"pull_request": pull,
			"repository":   s.githubWebhookRepo(r, base),
			"sender":       obj{"login": actor, "id": stableUserID("user:" + actor), "username": actor, "type": "User"},
		}
	case GitLab:
		native = "Merge Request Hook"
		glAction := map[string]string{"opened": "open", "closed": "close", "reopened": "reopen", "merged": "merge"}[action]
		attrs := s.gitlabMRLocked(pr, base)
		attrs["action"] = glAction
		attrs["url"] = attrs["web_url"]
		labels := make([]obj, 0, len(pr.labels))
		for _, l := range pr.labels {
			labels = append(labels, obj{"title": l})
		}
		project := gitlabProjectJSON(r, base)
		payload = obj{
			"object_kind":       "merge_request",
			"event_type":        "merge_request",
			"user":              obj{"id": stableUserID("user:" + actor), "username": actor, "name": actor},
			"project":           project,
			"repository":        obj{"name": r.name, "url": project["http_url_to_repo"], "homepage": project["web_url"]},
			"object_attributes": attrs,
			"labels":            labels,
		}
	case AzureDevOps:
		eventType := "git.pullrequest.updated"
		if action == "opened" {
			eventType = "git.pullrequest.created"
		}
		now := s.now()
		payload = obj{
			"subscriptionId":  "00000000-0000-0000-0000-000000000000",
			"notificationId":  1,
			"id":              uuid.NewString(),
			"eventType":       eventType,
			"publisherId":     "tfs",
			"message":         obj{"text": actor + " " + action + " pull request " + itoa(pr.number)},
			"detailedMessage": obj{"text": actor + " " + action + " pull request " + itoa(pr.number)},
			"resource":        s.azurePRLocked(pr, base, true),
			"resourceVersion": "1.0",
			"resourceContainers": obj{
				"project": obj{"id": r.projectUUID},
			},
			"createdDate": fmtTime(AzureDevOps, now),
		}
	case BitbucketCloud:
		native = map[string]string{
			"opened": "pullrequest:created", "closed": "pullrequest:rejected", "merged": "pullrequest:fulfilled",
		}[action]
		payload = obj{
			"pullrequest": s.bbPullLocked(pr, base),
			"repository":  bitbucketRepoJSON(r, base),
			"actor":       bitbucketUser(actor),
		}
	case BitbucketDataCenter:
		native = map[string]string{"opened": "pr:opened", "closed": "pr:declined", "merged": "pr:merged"}[action]
		payload = obj{
			"eventKey":    native,
			"date":        s.now().Format("2006-01-02T15:04:05-0700"),
			"actor":       bbdcUser(actor),
			"pullRequest": s.bbdcPullLocked(pr, base),
		}
	}
	s.dispatchLocked(webhookEvent{
		payload: payload, repo: r, event: "pull_request", native: native,
		action: action, number: pr.number,
	})
}
