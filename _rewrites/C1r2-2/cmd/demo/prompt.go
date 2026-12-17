package demo

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/AlecAivazis/survey/v2"
	"github.com/fatih/color"
)

// Credentials holds all user-provided authentication info.
type Credentials struct {
	Token          string
	AppID          string
	PrivateKey     string
	PrivateKeyPath string
}

// InteractivePrompter prompts the user for credentials via the terminal.
type InteractivePrompter struct {
	reader io.Reader
	writer io.Writer
}

// NewInteractivePrompter returns a prompter reading from stdin and writing to stdout.
func NewInteractivePrompter() *InteractivePrompter {
	return &InteractivePrompter{
		reader: os.Stdin,
		writer: os.Stdout,
	}
}

// GetCredentials interactively collects the GitHub token, app ID and app private key.
func (p *InteractivePrompter) GetCredentials() (*Credentials, error) {
	_, _ = p.prompt("Press Enter to continue...")

	printTokenInformation()
	token, err := p.promptHidden("Enter your GitHub personal access token: ")
	if err != nil {
		return nil, fmt.Errorf("failed to read token: %w", err)
	}

	printAppIDInformation()
	appID, err := p.prompt("Enter your GitHub application ID: ")
	if err != nil {
		return nil, fmt.Errorf("failed to read app ID: %w", err)
	}
	_, _ = fmt.Fprintf(p.writer, "Application ID: %s\n", appID)

	keyPath, err := p.prompt("Enter path to your GitHub App private key (.pem): ")
	if err != nil {
		return nil, fmt.Errorf("failed to read private key path: %w", err)
	}

	validator := &PEMValidator{}
	if err := validator.Validate(keyPath); err != nil {
		return nil, fmt.Errorf("invalid private key file: %w", err)
	}

	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read private key: %w", err)
	}

	return &Credentials{
		Token:          token,
		AppID:          appID,
		PrivateKey:     string(keyBytes),
		PrivateKeyPath: keyPath,
	}, nil
}

// PrintCLIInformation prints a banner describing what the demo CLI does.
func (p *InteractivePrompter) PrintCLIInformation() {
	c := color.New(color.FgCyan)
	_, _ = c.Println("==============================================================")
	_, _ = c.Println("                  GitOps Promoter Demo CLI")
	_, _ = c.Println("==============================================================")
	_, _ = c.Println("This CLI will:")
	_, _ = c.Println("  1. Install Argo CD (with the source hydrator) and GitOps Promoter on your local cluster")
	_, _ = c.Println("  2. Create a GitHub repository for the demo")
	_, _ = c.Println("  3. Upload the promotion manifests and a Helm guestbook app to that repository")
	_, _ = c.Println("  4. Create the Kubernetes Secrets the demo needs")
	_, _ = c.Println("  5. Port-forward the Argo CD UI so you can watch promotions happen")
	_, _ = c.Println()
	_, _ = c.Println("You will need a GitHub personal access token and a GitHub App.")
	_, _ = c.Println()
}

func (p *InteractivePrompter) prompt(message string) (string, error) {
	_, _ = fmt.Fprint(p.writer, message)
	line, err := readLine(p.reader)
	if err != nil {
		return "", fmt.Errorf("failed to read input: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// readLine reads up to and including the next newline one byte at a time, so that no input beyond the
// line is consumed from the shared reader (other prompts read the same terminal). A final line without
// a trailing newline is returned without error.
func readLine(r io.Reader) (string, error) {
	var sb strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				return sb.String(), nil
			}
			sb.WriteByte(buf[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && sb.Len() > 0 {
				return sb.String(), nil
			}
			return "", err
		}
	}
}

func (p *InteractivePrompter) promptHidden(message string) (string, error) {
	var out string
	if err := survey.AskOne(&survey.Password{Message: message}, &out); err != nil {
		return "", fmt.Errorf("failed to read password: %w", err)
	}
	return out, nil
}

// PEMValidator validates PEM private-key files.
type PEMValidator struct{}

// Validate checks that the file at path contains a parseable PEM-encoded private key.
func (v *PEMValidator) Validate(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return errors.New("file does not contain valid PEM data")
	}

	switch block.Type {
	case "RSA PRIVATE KEY":
		_, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		_, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		_, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return fmt.Errorf("unexpected PEM type: %s (expected private key)", block.Type)
	}
	if err != nil {
		return fmt.Errorf("failed to parse private key: %w", err)
	}
	return nil
}

func printTokenInformation() {
	c := color.New(color.FgYellow)
	_, _ = c.Println()
	_, _ = c.Println("GitHub personal access token")
	_, _ = c.Println("  Create a fine-grained token at https://github.com/settings/tokens with:")
	_, _ = c.Println("    - Repository access: All repositories")
	_, _ = c.Println("    - Administration: Read and write")
	_, _ = c.Println("    - Contents: Read and write")
	_, _ = c.Println("  The token is used to create the demo repository and upload its content.")
	_, _ = c.Println()
}

func printAppIDInformation() {
	c := color.New(color.FgYellow)
	_, _ = c.Println()
	_, _ = c.Println("GitHub App")
	_, _ = c.Println("  Create a GitHub App at https://github.com/settings/apps/new with these repository permissions:")
	_, _ = c.Println("    - Contents: Read and write")
	_, _ = c.Println("    - Pull requests: Read and write")
	_, _ = c.Println("    - Commit statuses: Read and write")
	_, _ = c.Println("  Generate a private key for the app, then install the app on your account (or on the demo repository).")
	_, _ = c.Println()
}
