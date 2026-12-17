package demo

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"strings"

	"github.com/fatih/color"
	"github.com/google/go-github/v93/github"
)

//go:embed all:helm-guestbook
var helmGuestbookFS embed.FS

const helmGuestbookRoot = "helm-guestbook"

// CopyEmbeddedDirToRepo copies every file of the embedded helm-guestbook chart into destPath of the repository.
func CopyEmbeddedDirToRepo(ctx context.Context, client *github.Client, destOwner, destRepo, destPath string) error {
	green := color.New(color.FgGreen)

	err := fs.WalkDir(helmGuestbookFS, helmGuestbookRoot, func(filePath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		content, err := helmGuestbookFS.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", filePath, err)
		}

		dest := destPath + "/" + strings.TrimPrefix(filePath, helmGuestbookRoot+"/")

		// The lookup only decides between update and create; its error is intentionally ignored.
		existing, _, _, _ := client.Repositories.GetContents(ctx, destOwner, destRepo, dest, nil) //nolint:dogsled
		if existing != nil {
			if _, _, err := client.Repositories.UpdateFile(ctx, destOwner, destRepo, dest, &github.RepositoryContentFileOptions{
				Message: github.Ptr("Update " + dest),
				Content: content,
				SHA:     existing.SHA,
			}); err != nil {
				return fmt.Errorf("failed to update %s: %w", dest, err)
			}
		} else {
			if _, _, err := client.Repositories.CreateFile(ctx, destOwner, destRepo, dest, &github.RepositoryContentFileOptions{
				Message: github.Ptr("Add " + dest),
				Content: content,
			}); err != nil {
				return fmt.Errorf("failed to create %s: %w", dest, err)
			}
		}

		_, _ = green.Printf("✓ %s\n", dest)
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk embedded directory: %w", err)
	}
	return nil
}
