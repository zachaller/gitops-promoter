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
	manifestsDir        = "manifests"
	promotionTargetPath = "helm-guestbook-promotion"
)

// Replacements holds the placeholder values substituted into the embedded manifests.
type Replacements struct {
	RepoName   string
	Username   string
	AppID      string
	PrivateKey string
}

// UploadManifests uploads every embedded promotion manifest to helm-guestbook-promotion/ in the repository,
// substituting the placeholders with the given replacements.
func UploadManifests(ctx context.Context, client *github.Client, repo *github.Repository, replacements Replacements) error {
	owner := repo.GetOwner().GetLogin()
	repoName := repo.GetName()

	entries, err := manifestsFS.ReadDir(manifestsDir)
	if err != nil {
		return fmt.Errorf("failed to read manifests directory: %w", err)
	}

	replacer := strings.NewReplacer(
		"<REPO_NAME>", replacements.RepoName,
		"<GITHUB_ORG_USERNAME>", replacements.Username,
		"<your-app-id>", replacements.AppID,
		"<your-private-key>", replacements.PrivateKey,
	)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()

		raw, err := manifestsFS.ReadFile(path.Join(manifestsDir, name))
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", name, err)
		}
		content := replacer.Replace(string(raw))
		targetPath := promotionTargetPath + "/" + name
		message := "Add " + name

		// Only used to decide between update and create; lookup errors fall through to create.
		existing, _, _, _ := client.Repositories.GetContents(ctx, owner, repoName, targetPath, nil) //nolint:dogsled
		if existing != nil {
			_, _, err = client.Repositories.UpdateFile(ctx, owner, repoName, targetPath, &github.RepositoryContentFileOptions{
				Message: github.Ptr(message),
				Content: []byte(content),
				SHA:     existing.SHA,
			})
			if err != nil {
				return fmt.Errorf("failed to update %s: %w", targetPath, err)
			}
			continue
		}

		_, _, err = client.Repositories.CreateFile(ctx, owner, repoName, targetPath, &github.RepositoryContentFileOptions{
			Message: github.Ptr(message),
			Content: []byte(content),
		})
		if err != nil {
			return fmt.Errorf("failed to create %s: %w", targetPath, err)
		}
	}

	return nil
}
