package demo

import (
	"bufio"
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

// GetCredentials interactively collects the GitHub token, App ID and App private key.
func (p *InteractivePrompter) GetCredentials() (*Credentials, error) {
	// The result is intentionally ignored: this only waits for the user to be ready.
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

	privateKey, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read private key: %w", err)
	}

	return &Credentials{
		Token:          token,
		AppID:          appID,
		PrivateKey:     string(privateKey),
		PrivateKeyPath: keyPath,
	}, nil
}

// PrintCLIInformation prints a banner describing what the demo CLI does.
func (p *InteractivePrompter) PrintCLIInformation() {
	cyan := color.New(color.FgCyan)
	_, _ = cyan.Fprintln(p.writer, "==============================================================")
	_, _ = cyan.Fprintln(p.writer, "                  GitOps Promoter Demo CLI")
	_, _ = cyan.Fprintln(p.writer, "==============================================================")
	_, _ = cyan.Fprintln(p.writer, "This CLI will set up a GitOps Promoter demo on your local Kubernetes cluster. It will:")
	_, _ = cyan.Fprintln(p.writer, "  1. Install Argo CD (with the source hydrator) and GitOps Promoter")
	_, _ = cyan.Fprintln(p.writer, "  2. Create a private GitHub repository using your personal access token")
	_, _ = cyan.Fprintln(p.writer, "  3. Upload the promotion manifests and a Helm guestbook application to it")
	_, _ = cyan.Fprintln(p.writer, "  4. Create the Kubernetes Secrets used by Argo CD and GitOps Promoter")
	_, _ = cyan.Fprintln(p.writer, "  5. Port-forward the Argo CD UI so you can watch promotions happen")
	_, _ = cyan.Fprintln(p.writer, "")
	_, _ = cyan.Fprintln(p.writer, "You will need a GitHub personal access token and a GitHub App (ID and private key).")
	_, _ = cyan.Fprintln(p.writer, "==============================================================")
}

// prompt writes message, reads one line and returns it trimmed.
func (p *InteractivePrompter) prompt(message string) (string, error) {
	_, _ = fmt.Fprint(p.writer, message)
	// Keep a single buffered reader so input buffered past the first line is not lost
	// between prompts.
	reader, ok := p.reader.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(p.reader)
		p.reader = reader
	}
	line, err := reader.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", fmt.Errorf("failed to read input: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// promptHidden asks for a value without echoing it to the terminal.
func (p *InteractivePrompter) promptHidden(message string) (string, error) {
	var out string
	if err := survey.AskOne(&survey.Password{Message: message}, &out); err != nil {
		return "", fmt.Errorf("failed to read password: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// PEMValidator validates PEM private-key files.
type PEMValidator struct{}

// Validate checks that path holds a PEM-encoded RSA, PKCS#8 or EC private key.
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
	yellow := color.New(color.FgYellow)
	_, _ = yellow.Println()
	_, _ = yellow.Println("Step 1: GitHub personal access token")
	_, _ = yellow.Println("Create a fine-grained personal access token at https://github.com/settings/tokens with:")
	_, _ = yellow.Println("  - Repository access: All repositories")
	_, _ = yellow.Println("  - Administration: Read and write (to create the demo repository)")
	_, _ = yellow.Println("  - Contents: Read and write (to upload the demo manifests)")
	_, _ = yellow.Println()
}

func printAppIDInformation() {
	yellow := color.New(color.FgYellow)
	_, _ = yellow.Println()
	_, _ = yellow.Println("Step 2: GitHub App")
	_, _ = yellow.Println("Create a GitHub App at https://github.com/settings/apps/new with these repository permissions:")
	_, _ = yellow.Println("  - Contents: Read and write")
	_, _ = yellow.Println("  - Pull requests: Read and write")
	_, _ = yellow.Println("  - Commit statuses: Read and write")
	_, _ = yellow.Println("Then generate a private key for the App and install it on your account (all repositories).")
	_, _ = yellow.Println()
}
