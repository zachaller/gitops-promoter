package demo

import (
	"context"
	"embed"
	"fmt"
	"path"
	"strings"

	"github.com/google/go-github/v93/github"
)

const (
	manifestsDir       = "manifests"
	promotionTargetDir = "helm-guestbook-promotion"
)

//go:embed manifests/*.yaml
var manifestsFS embed.FS

// Replacements holds the placeholder values substituted into the embedded manifests.
type Replacements struct {
	RepoName   string
	Username   string
	AppID      string
	PrivateKey string
}

// apply substitutes every known placeholder in content.
func (r Replacements) apply(content string) string {
	return strings.NewReplacer(
		"<REPO_NAME>", r.RepoName,
		"<GITHUB_ORG_USERNAME>", r.Username,
		"<your-app-id>", r.AppID,
		"<your-private-key>", r.PrivateKey,
	).Replace(content)
}

// UploadManifests uploads the embedded promotion manifests (with placeholders replaced) to
// helm-guestbook-promotion/ in repo, creating or updating each file.
func UploadManifests(ctx context.Context, client *github.Client, repo *github.Repository, replacements Replacements) error {
	owner := repo.GetOwner().GetLogin()
	name := repo.GetName()

	entries, err := manifestsFS.ReadDir(manifestsDir)
	if err != nil {
		return fmt.Errorf("failed to read manifests directory: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fileName := entry.Name()

		raw, err := manifestsFS.ReadFile(path.Join(manifestsDir, fileName))
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", fileName, err)
		}
		content := replacements.apply(string(raw))
		targetPath := path.Join(promotionTargetDir, fileName)

		opts := &github.RepositoryContentFileOptions{
			Message: github.Ptr("Add " + fileName),
			Content: []byte(content),
		}

		existing, _, _, getErr := client.Repositories.GetContents(ctx, owner, name, targetPath, nil)
		if getErr == nil && existing != nil {
			opts.SHA = existing.SHA
			if _, _, err := client.Repositories.UpdateFile(ctx, owner, name, targetPath, opts); err != nil {
				return fmt.Errorf("failed to update %s: %w", targetPath, err)
			}
			continue
		}

		if _, _, err := client.Repositories.CreateFile(ctx, owner, name, targetPath, opts); err != nil {
			return fmt.Errorf("failed to create %s: %w", targetPath, err)
		}
	}

	return nil
}
