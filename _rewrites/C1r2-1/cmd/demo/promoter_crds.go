package demo

import (
	"context"
	"embed"
	"fmt"
	"path"
	"strings"

	"github.com/google/go-github/v93/github"
)

//go:embed manifests/*.yaml
var manifestsFS embed.FS

const (
	manifestsDir          = "manifests"
	promotionManifestsDir = "helm-guestbook-promotion"
)

// Replacements holds the placeholder values substituted into the embedded manifests.
type Replacements struct {
	RepoName   string
	Username   string
	AppID      string
	PrivateKey string
}

// apply substitutes every placeholder in content.
func (r Replacements) apply(content string) string {
	return strings.NewReplacer(
		"<REPO_NAME>", r.RepoName,
		"<GITHUB_ORG_USERNAME>", r.Username,
		"<your-app-id>", r.AppID,
		"<your-private-key>", r.PrivateKey,
	).Replace(content)
}

// UploadManifests uploads the embedded promotion manifests, with placeholders substituted, to the repository.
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

		targetPath := promotionManifestsDir + "/" + fileName
		opts := &github.RepositoryContentFileOptions{
			Message: github.Ptr("Add " + fileName),
			Content: []byte(content),
		}

		// The lookup only decides between update and create; its error is intentionally ignored.
		existing, _, _, _ := client.Repositories.GetContents(ctx, owner, name, targetPath, nil) //nolint:dogsled
		if existing != nil {
			opts.SHA = existing.SHA
			if _, _, err := client.Repositories.UpdateFile(ctx, owner, name, targetPath, opts); err != nil {
				return fmt.Errorf("failed to update %s: %w", targetPath, err)
			}
		} else {
			if _, _, err := client.Repositories.CreateFile(ctx, owner, name, targetPath, opts); err != nil {
				return fmt.Errorf("failed to create %s: %w", targetPath, err)
			}
		}
		setupLog.V(1).Info("uploaded manifest", "path", targetPath)
	}
	return nil
}
