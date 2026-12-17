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

const embeddedHelmGuestbookRoot = "helm-guestbook"

// CopyEmbeddedDirToRepo copies every file of the embedded helm-guestbook chart to destPath in the
// given repository, creating or updating each file.
func CopyEmbeddedDirToRepo(ctx context.Context, client *github.Client, destOwner, destRepo, destPath string) error {
	green := color.New(color.FgGreen)

	err := fs.WalkDir(helmGuestbookFS, embeddedHelmGuestbookRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		content, err := helmGuestbookFS.ReadFile(p)
		if err != nil {
			return fmt.Errorf("failed to read embedded file %s: %w", p, err)
		}

		rel := strings.TrimPrefix(p, embeddedHelmGuestbookRoot+"/")
		dest := destPath + "/" + rel

		existing, _, _, getErr := client.Repositories.GetContents(ctx, destOwner, destRepo, dest, nil)
		if getErr == nil && existing != nil {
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
