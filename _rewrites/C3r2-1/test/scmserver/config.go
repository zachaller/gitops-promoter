package scmserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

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

// LoadConfig reads a YAML or JSON configuration file (B7).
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

// ApplyConfig applies a configuration (B8).
func (s *Server) ApplyConfig(ctx context.Context, cfg Config) error {
	for p := range cfg.Behavior {
		if !p.Valid() {
			return fmt.Errorf("behavior: unknown provider %q", p)
		}
	}
	for _, p := range AllProviders {
		override, ok := cfg.Behavior[p]
		if !ok {
			continue
		}
		data, err := json.Marshal(override)
		if err != nil {
			return fmt.Errorf("behavior for %s: %w", p, err)
		}
		b := s.Behavior(p)
		if err := json.Unmarshal(data, &b); err != nil {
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
