package scmserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"

	"sigs.k8s.io/yaml"
)

// Config preloads server state. Read from YAML or JSON.
type Config struct {
	Behavior    map[Provider]map[string]any `json:"behavior,omitempty"`
	Credentials []Credential                `json:"credentials,omitempty"`
	GitHubApps  []RegisterGitHubAppRequest  `json:"githubApps,omitempty"`
	Repos       []CreateRepoRequest         `json:"repos,omitempty"`
	Webhooks    []WebhookSubscription       `json:"webhooks,omitempty"`
}

// LoadConfig reads a YAML or JSON configuration file; unknown fields are errors.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

// ApplyConfig applies behavior overrides, credentials, GitHub Apps, repositories and webhooks, in that order.
func (s *Server) ApplyConfig(ctx context.Context, cfg Config) error {
	providers := make([]Provider, 0, len(cfg.Behavior))
	for p := range cfg.Behavior {
		providers = append(providers, p)
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i] < providers[j] })
	for _, p := range providers {
		if !p.Valid() {
			return fmt.Errorf("behavior: unknown provider %q", p)
		}
		b, err := mergeBehavior(s.Behavior(p), cfg.Behavior[p])
		if err != nil {
			return fmt.Errorf("behavior for %s: %w", p, err)
		}
		s.SetBehavior(p, b)
	}
	for _, c := range cfg.Credentials {
		if err := s.AddCredential(c); err != nil {
			return fmt.Errorf("credential: %w", err)
		}
	}
	for _, app := range cfg.GitHubApps {
		if err := s.RegisterGitHubApp(app); err != nil {
			return fmt.Errorf("github app %d: %w", app.AppID, err)
		}
	}
	for _, r := range cfg.Repos {
		if _, err := s.CreateRepo(ctx, r); err != nil {
			return fmt.Errorf("repo %s/%s: %w", r.Owner, r.Name, err)
		}
	}
	for _, w := range cfg.Webhooks {
		if !w.Provider.Valid() || w.URL == "" {
			return errors.New("webhook: a valid provider and url are required")
		}
		s.AddWebhook(w)
	}
	return nil
}

// mergeBehavior JSON-merges overrides onto b.
func mergeBehavior(b Behavior, overrides map[string]any) (Behavior, error) {
	data, err := json.Marshal(overrides)
	if err != nil {
		return b, fmt.Errorf("encode behavior: %w", err)
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("decode behavior: %w", err)
	}
	return b, nil
}
