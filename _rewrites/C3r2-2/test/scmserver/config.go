package scmserver

import (
	"bytes"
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

// LoadConfig reads a YAML or JSON configuration file. Unknown fields are errors.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.UnmarshalStrict(b, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

// ApplyConfig applies cfg: behavior overrides, credentials, GitHub apps, repositories and webhooks, in that order.
func (s *Server) ApplyConfig(ctx context.Context, cfg Config) error {
	providers := make([]string, 0, len(cfg.Behavior))
	for p := range cfg.Behavior {
		providers = append(providers, string(p))
	}
	sort.Strings(providers)
	for _, name := range providers {
		p := Provider(name)
		if !p.Valid() {
			return fmt.Errorf("behavior: unknown provider %q", name)
		}
		raw, err := json.Marshal(cfg.Behavior[p])
		if err != nil {
			return fmt.Errorf("behavior for %s: %w", p, err)
		}
		if err := s.patchBehavior(p, raw); err != nil {
			return fmt.Errorf("behavior for %s: %w", p, err)
		}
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
	for _, req := range cfg.Repos {
		if _, err := s.CreateRepo(ctx, req); err != nil {
			return fmt.Errorf("repo %s/%s: %w", req.Owner, req.Name, err)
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

// SetBehavior replaces a provider's behavior and resets its rate-limit windows.
func (s *Server) SetBehavior(p Provider, b Behavior) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behavior[p] = b
	delete(s.rateWindows, p)
}

// Behavior returns a provider's current behavior.
func (s *Server) Behavior(p Provider) Behavior {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behavior[p]
}

// behaviors returns every provider's behavior.
func (s *Server) behaviors() map[Provider]Behavior {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[Provider]Behavior, len(AllProviders))
	for _, p := range AllProviders {
		out[p] = s.behavior[p]
	}
	return out
}

// resetBehavior restores every provider's default behavior.
func (s *Server) resetBehavior() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range AllProviders {
		s.behavior[p] = DefaultBehavior(p)
	}
	s.rateWindows = map[Provider]map[string]*rateWindow{}
}

// patchBehavior decodes raw JSON onto the provider's current behavior.
func (s *Server) patchBehavior(p Provider, raw []byte) error {
	b := s.Behavior(p)
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &b); err != nil {
			return err
		}
	}
	s.SetBehavior(p, b)
	return nil
}
