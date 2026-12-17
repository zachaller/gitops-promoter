package scmserver

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Credential is an access token or a user/password pair accepted by one provider.
type Credential struct {
	Provider Provider `json:"provider"`
	Token    string   `json:"token,omitempty"`    // personal access token
	Username string   `json:"username,omitempty"` // basic auth user (with Password)
	Password string   `json:"password,omitempty"`
}

// TokenUser is the user name the server associates with any access token of p: string(p)+"-user".
func TokenUser(p Provider) string { return string(p) + "-user" }

// RegisterGitHubAppRequest registers a GitHub App and its installations.
type RegisterGitHubAppRequest struct {
	PublicKeyPEM  string               `json:"publicKeyPEM"` // RSA key: PKCS#1/PKCS#8 private or PKCS#1/PKIX public
	ClientID      string               `json:"clientID,omitempty"`
	Installations []GitHubInstallation `json:"installations"`
	AppID         int64                `json:"appID"`
}

// GitHubInstallation is one installation of a GitHub App.
type GitHubInstallation struct {
	Account string `json:"account"` // org/user login the installation can access
	ID      int64  `json:"id"`
}

// githubApp is a registered GitHub App.
type githubApp struct {
	key           *rsa.PublicKey
	clientID      string
	installations []GitHubInstallation
	id            int64
}

// installationToken is an issued GitHub installation access token.
type installationToken struct {
	expiresAt      time.Time
	account        string
	installationID int64
	appID          int64
}

// GitHub App installation principal name and slug.
const (
	githubAppBot  = "promoter-app[bot]"
	githubAppSlug = "promoter-app"
)

// AddCredential registers a token or user/password pair for a provider.
func (s *Server) AddCredential(c Credential) error {
	if !c.Provider.Valid() {
		return fmt.Errorf("unknown provider %q", c.Provider)
	}
	if c.Token == "" && c.Username == "" {
		return errors.New("a token or a username is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Token != "" {
		if s.tokens[c.Provider] == nil {
			s.tokens[c.Provider] = map[string]bool{}
		}
		s.tokens[c.Provider][c.Token] = true
	}
	if c.Username != "" {
		if s.passwords[c.Provider] == nil {
			s.passwords[c.Provider] = map[string]string{}
		}
		s.passwords[c.Provider][c.Username] = c.Password
	}
	return nil
}

// RegisterGitHubApp registers (or replaces) a GitHub App with its public key and installations.
func (s *Server) RegisterGitHubApp(req RegisterGitHubAppRequest) error {
	key, err := parseRSAPublicKey(req.PublicKeyPEM)
	if err != nil {
		return err
	}
	app := &githubApp{
		id:            req.AppID,
		clientID:      req.ClientID,
		key:           key,
		installations: append([]GitHubInstallation(nil), req.Installations...),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.githubApps[req.AppID] = app
	return nil
}

// parseRSAPublicKey extracts an RSA public key from a PEM private or public key.
func parseRSAPublicKey(pemText string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("no PEM block found in public key")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#1 private key: %w", err)
		}
		return &k.PublicKey, nil
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#8 private key: %w", err)
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key is not an RSA key")
		}
		return &rk.PublicKey, nil
	case "RSA PUBLIC KEY":
		k, err := x509.ParsePKCS1PublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#1 public key: %w", err)
		}
		return k, nil
	case "PUBLIC KEY":
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKIX public key: %w", err)
		}
		rk, ok := k.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("public key is not an RSA key")
		}
		return rk, nil
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
}

// tokenPrincipal returns the principal of a personal access token or installation token of p. Caller holds s.mu.
func (s *Server) tokenPrincipalLocked(p Provider, token string) (*principal, bool) {
	if token == "" {
		return nil, false
	}
	if s.tokens[p][token] {
		return &principal{name: TokenUser(p), key: "token:" + token}, true
	}
	if p == GitHub {
		if it, ok := s.installTokens[token]; ok && s.now().Before(it.expiresAt) {
			return &principal{
				name:           githubAppBot,
				key:            "installation:" + strconv.FormatInt(it.installationID, 10),
				installationID: it.installationID,
				appID:          it.appID,
			}, true
		}
	}
	return nil, false
}

// userPrincipalLocked returns the principal of a registered user/password pair. Caller holds s.mu.
func (s *Server) userPrincipalLocked(p Provider, user, password string) (*principal, bool) {
	if user == "" {
		return nil, false
	}
	if pw, ok := s.passwords[p][user]; ok && pw == password {
		return &principal{name: user, key: "user:" + user}, true
	}
	return nil, false
}

// basicPrincipalLocked authenticates basic auth credentials: a registered pair, or any user with a token password
// (Bitbucket Data Center: only the token user). Caller holds s.mu.
func (s *Server) basicPrincipalLocked(p Provider, user, password string) (*principal, bool) {
	if pr, ok := s.userPrincipalLocked(p, user, password); ok {
		return pr, true
	}
	if p == BitbucketDataCenter && !strings.EqualFold(user, TokenUser(p)) {
		return nil, false
	}
	return s.tokenPrincipalLocked(p, password)
}

// authHeaderToken splits an Authorization header into its scheme and credentials.
func authHeaderToken(r *http.Request) (scheme, value string) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return "", ""
	}
	scheme, value, _ = strings.Cut(h, " ")
	return strings.ToLower(scheme), strings.TrimSpace(value)
}

// authenticate authenticates a REST request of provider p.
func (s *Server) authenticate(p Provider, r *http.Request) (*principal, bool) {
	scheme, value := authHeaderToken(r)
	user, password, hasBasic := r.BasicAuth()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p {
	case GitHub:
		if scheme == "token" || scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
	case GitLab:
		if t := r.Header.Get("Private-Token"); t != "" {
			return s.tokenPrincipalLocked(p, t)
		}
		if scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
	case AzureDevOps:
		if hasBasic {
			if pr, ok := s.userPrincipalLocked(p, user, password); ok {
				return pr, true
			}
			return s.tokenPrincipalLocked(p, password)
		}
		if scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
	case BitbucketCloud:
		if scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
	case Gitea, Forgejo:
		if scheme == "token" || scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
		if hasBasic {
			if pr, ok := s.userPrincipalLocked(p, user, password); ok {
				return pr, true
			}
			return s.tokenPrincipalLocked(p, password)
		}
		if t := r.URL.Query().Get("access_token"); t != "" {
			return s.tokenPrincipalLocked(p, t)
		}
	case BitbucketDataCenter:
		if scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
		if hasBasic {
			return s.basicPrincipalLocked(p, user, password)
		}
	default:
	}
	return nil, false
}

// authenticateGit authenticates a git smart HTTP request of provider p.
func (s *Server) authenticateGit(p Provider, r *http.Request) (*principal, bool) {
	scheme, value := authHeaderToken(r)
	user, password, hasBasic := r.BasicAuth()
	s.mu.Lock()
	defer s.mu.Unlock()
	if hasBasic {
		if pr, ok := s.basicPrincipalLocked(p, user, password); ok {
			return pr, true
		}
	}
	if p == BitbucketDataCenter && scheme == "bearer" {
		return s.tokenPrincipalLocked(p, value)
	}
	return nil, false
}

// writeUnauthorized writes provider p's 401 response.
func writeUnauthorized(w http.ResponseWriter, p Provider) {
	switch p {
	case GitHub:
		writeProviderError(w, p, http.StatusUnauthorized, "Bad credentials")
	case GitLab:
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "401 Unauthorized"})
	case AzureDevOps:
		w.Header().Set("X-Tfs-Fedauthrealm", "Microsoft.TeamFoundation.Server")
		w.Header().Set("WWW-Authenticate", `Basic realm="https://dev.azure.com/"`)
		writeEmpty(w, http.StatusUnauthorized)
	case BitbucketCloud:
		writeProviderError(w, p, http.StatusUnauthorized, "Token is invalid or not supported for this endpoint.")
	case BitbucketDataCenter:
		writeProviderErrorExtra(w, p, http.StatusUnauthorized,
			"Authentication failed. Please check your credentials and try again.",
			map[string]any{"exceptionName": "com.atlassian.bitbucket.auth.IncorrectPasswordAuthenticationException"})
	default:
		writeProviderError(w, p, http.StatusUnauthorized, "token is required")
	}
}

// jwtError is a GitHub App JWT authentication failure.
type jwtError string

func (e jwtError) Error() string { return string(e) }

// GitHub JWT error messages.
const (
	jwtUndecodable = "A JSON web token could not be decoded"
	jwtBadIssuer   = "'Issuer' claim ('iss') must be an Integer"
	jwtBadExp      = "'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires."
	jwtBadIat      = "'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued."
	jwtFarExp      = "'Expiration time' claim ('exp') is too far in the future"
	jwtNoApp       = "Integration not found"
)

// authenticateJWT verifies a GitHub App JWT and returns the app's principal.
func (s *Server) authenticateJWT(r *http.Request) (*principal, *githubApp, error) {
	scheme, token := authHeaderToken(r)
	if scheme != "bearer" || token == "" {
		return nil, nil, jwtError(jwtUndecodable)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, jwtError(jwtUndecodable)
	}
	headerJSON, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[0], "="))
	payloadJSON, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	sig, err3 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, nil, jwtError(jwtUndecodable)
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims map[string]any
	dec := json.NewDecoder(strings.NewReader(string(payloadJSON)))
	dec.UseNumber()
	if json.Unmarshal(headerJSON, &header) != nil || dec.Decode(&claims) != nil {
		return nil, nil, jwtError(jwtUndecodable)
	}

	s.mu.Lock()
	var app *githubApp
	issuerOK := false
	switch iss := claims["iss"].(type) {
	case json.Number:
		if id, err := iss.Int64(); err == nil {
			issuerOK = true
			app = s.githubApps[id]
		}
	case string:
		if id, err := strconv.ParseInt(iss, 10, 64); err == nil {
			issuerOK = true
			app = s.githubApps[id]
		} else {
			for _, a := range s.githubApps {
				if a.clientID != "" && a.clientID == iss {
					issuerOK = true
					app = a
					break
				}
			}
		}
	default:
	}
	s.mu.Unlock()
	if !issuerOK {
		return nil, nil, jwtError(jwtBadIssuer)
	}

	now := s.now().Unix()
	exp, ok := numericClaim(claims["exp"])
	if !ok || exp <= now {
		return nil, nil, jwtError(jwtBadExp)
	}
	if iat, present := claims["iat"]; present {
		v, ok := numericClaim(iat)
		if !ok || v > now+60 {
			return nil, nil, jwtError(jwtBadIat)
		}
	}
	if exp > now+600 {
		return nil, nil, jwtError(jwtFarExp)
	}
	if app == nil || header.Alg != "RS256" {
		return nil, nil, jwtError(jwtNoApp)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(app.key, crypto.SHA256, digest[:], sig) != nil {
		return nil, nil, jwtError(jwtNoApp)
	}
	return &principal{name: githubAppSlug, key: "app:" + strconv.FormatInt(app.id, 10), appID: app.id}, app, nil
}

// numericClaim reads a numeric JWT claim.
func numericClaim(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		if f, err := n.Float64(); err == nil {
			return int64(f), true
		}
	default:
	}
	return 0, false
}

// newInstallationToken returns a fresh "ghs_" token.
func newInstallationToken() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return "ghs_" + hex.EncodeToString(b)
}
