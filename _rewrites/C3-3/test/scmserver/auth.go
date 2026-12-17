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

// Credential is an access token, or a username and password, accepted by a provider.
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

// GitHubInstallation is an installation of a GitHub App on an account.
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
	expires        time.Time
	account        string
	appID          int64
	installationID int64
}

// principal is an authenticated caller.
type principal struct {
	name           string
	key            string
	account        string // installation account (GitHub installation tokens)
	installationID int64
	appID          int64
}

const installationPrincipal = "promoter-app[bot]"

// AddCredential registers a token or a username/password pair for a provider.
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
		if s.users[c.Provider] == nil {
			s.users[c.Provider] = map[string]string{}
		}
		s.users[c.Provider][c.Username] = c.Password
	}
	return nil
}

// RegisterGitHubApp registers (or replaces) a GitHub App.
func (s *Server) RegisterGitHubApp(req RegisterGitHubAppRequest) error {
	if req.AppID <= 0 {
		return errors.New("appID is required")
	}
	key, err := parseRSAPublicKey(req.PublicKeyPEM)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apps[req.AppID] = &githubApp{
		id: req.AppID, clientID: req.ClientID, key: key,
		installations: append([]GitHubInstallation(nil), req.Installations...),
	}
	return nil
}

// parseRSAPublicKey extracts an RSA public key from a PEM private or public key.
func parseRSAPublicKey(data string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(data))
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
			return nil, errors.New("the key is not an RSA key")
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
			return nil, errors.New("the key is not an RSA key")
		}
		return rk, nil
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
}

// tokenPrincipalLocked authenticates an access token of p. Callers hold s.mu.
func (s *Server) tokenPrincipalLocked(p Provider, token string) (*principal, bool) {
	if token == "" {
		return nil, false
	}
	if s.tokens[p][token] {
		return &principal{name: TokenUser(p), key: "token:" + token}, true
	}
	if p == GitHub {
		if it, ok := s.instTokens[token]; ok && s.now().Before(it.expires) {
			return &principal{
				name: installationPrincipal, key: "installation:" + strconv.FormatInt(it.installationID, 10),
				account: it.account, installationID: it.installationID, appID: it.appID,
			}, true
		}
	}
	return nil, false
}

// basicPrincipalLocked authenticates basic credentials. A token password is accepted with any user name except on
// Bitbucket Data Center, which requires TokenUser. Callers hold s.mu.
func (s *Server) basicPrincipalLocked(p Provider, user, pass string) (*principal, bool) {
	if pw, ok := s.users[p][user]; ok && user != "" && pw == pass {
		return &principal{name: user, key: "user:" + user}, true
	}
	if p == BitbucketDataCenter && !strings.EqualFold(user, TokenUser(p)) {
		return nil, false
	}
	return s.tokenPrincipalLocked(p, pass)
}

// authScheme splits an Authorization header into its lower-cased scheme and value.
func authScheme(r *http.Request) (scheme, value string) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	scheme, value, _ = strings.Cut(h, " ")
	return strings.ToLower(scheme), strings.TrimSpace(value)
}

// authenticate authenticates a REST request of p (B-AUTH3).
func (s *Server) authenticate(p Provider, r *http.Request) (*principal, bool) {
	scheme, value := authScheme(r)
	user, pass, hasBasic := r.BasicAuth()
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
			return s.basicPrincipalLocked(p, user, pass)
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
			return s.basicPrincipalLocked(p, user, pass)
		}
		if t := r.URL.Query().Get("access_token"); t != "" {
			return s.tokenPrincipalLocked(p, t)
		}
		if t := r.URL.Query().Get("token"); t != "" {
			return s.tokenPrincipalLocked(p, t)
		}
	case BitbucketDataCenter:
		if scheme == "bearer" {
			return s.tokenPrincipalLocked(p, value)
		}
		if hasBasic {
			return s.basicPrincipalLocked(p, user, pass)
		}
	}
	return nil, false
}

// gitPrincipal authenticates a git smart HTTP request (B-AUTH4).
func (s *Server) gitPrincipal(p Provider, r *http.Request) (*principal, bool) {
	scheme, value := authScheme(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if scheme == "bearer" && (p == BitbucketDataCenter || p == AzureDevOps) {
		return s.tokenPrincipalLocked(p, value)
	}
	if user, pass, ok := r.BasicAuth(); ok {
		return s.basicPrincipalLocked(p, user, pass)
	}
	return nil, false
}

// writeUnauthorized writes the provider's 401 response (B-AUTH5).
func writeUnauthorized(w http.ResponseWriter, p Provider) {
	switch p {
	case GitHub:
		writeProviderError(w, p, http.StatusUnauthorized, "Bad credentials")
	case GitLab:
		writeJSON(w, http.StatusUnauthorized, obj{"message": "401 Unauthorized"})
	case AzureDevOps:
		w.Header().Set("X-Tfs-Fedauthrealm", "Microsoft.TeamFoundation.Server")
		w.Header().Set("WWW-Authenticate", `Basic realm="https://dev.azure.com/"`)
		writeEmpty(w, http.StatusUnauthorized)
	case BitbucketCloud:
		writeProviderError(w, p, http.StatusUnauthorized, "Token is invalid or not supported for this endpoint.")
	case BitbucketDataCenter:
		writeBBDCError(w, http.StatusUnauthorized, "Authentication failed. Please check your credentials and try again.",
			"com.atlassian.bitbucket.auth.IncorrectPasswordAuthenticationException", nil)
	case Gitea, Forgejo:
		writeProviderError(w, p, http.StatusUnauthorized, "token is required")
	default:
		writeProviderError(w, p, http.StatusUnauthorized, "Unauthorized")
	}
}

// newInstallationToken issues a GitHub installation token valid for the provider's TokenTTL.
func (s *Server) newInstallationToken(app *githubApp, inst GitHubInstallation) (string, time.Time) {
	buf := make([]byte, 20)
	_, _ = rand.Read(buf)
	token := "ghs_" + hex.EncodeToString(buf)
	s.mu.Lock()
	defer s.mu.Unlock()
	ttl := s.behaviorLocked(GitHub).TokenTTL.Duration
	if ttl <= 0 {
		ttl = time.Hour
	}
	expires := s.now().Add(ttl)
	s.instTokens[token] = &installationToken{expires: expires, account: inst.Account, appID: app.id, installationID: inst.ID}
	return token, expires
}

// jwtError is a GitHub App JWT verification failure.
type jwtError struct{ msg string }

func (e *jwtError) Error() string { return e.msg }

// verifyAppJWT verifies a GitHub App JWT bearer token (B-GH2).
func (s *Server) verifyAppJWT(r *http.Request) (*githubApp, error) {
	scheme, token := authScheme(r)
	if scheme != "bearer" || token == "" {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}
	dec := func(s string) ([]byte, error) {
		return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	headerJSON, err1 := dec(parts[0])
	payloadJSON, err2 := dec(parts[1])
	sig, err3 := dec(parts[2])
	var header struct {
		Alg string `json:"alg"`
	}
	var claims map[string]any
	if err1 != nil || err2 != nil || err3 != nil || json.Unmarshal(headerJSON, &header) != nil || json.Unmarshal(payloadJSON, &claims) != nil {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}

	s.mu.Lock()
	var app *githubApp
	switch iss := claims["iss"].(type) {
	case float64:
		app = s.apps[int64(iss)]
		if app == nil {
			s.mu.Unlock()
			return nil, &jwtError{"Integration not found"}
		}
	case string:
		if id, err := strconv.ParseInt(iss, 10, 64); err == nil {
			app = s.apps[id]
			if app == nil {
				s.mu.Unlock()
				return nil, &jwtError{"Integration not found"}
			}
		} else {
			for _, a := range s.apps {
				if a.clientID != "" && a.clientID == iss {
					app = a
					break
				}
			}
		}
	}
	s.mu.Unlock()
	if app == nil {
		return nil, &jwtError{"'Issuer' claim ('iss') must be an Integer"}
	}

	now := s.now()
	exp, ok := claims["exp"].(float64)
	if !ok {
		return nil, &jwtError{"'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires"}
	}
	expT := time.Unix(int64(exp), 0)
	if !expT.After(now) {
		return nil, &jwtError{"'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires"}
	}
	if expT.After(now.Add(10*time.Minute + 30*time.Second)) {
		return nil, &jwtError{"'Expiration time' claim ('exp') is too far in the future"}
	}
	if iat, ok := claims["iat"].(float64); ok {
		if time.Unix(int64(iat), 0).After(now.Add(60 * time.Second)) {
			return nil, &jwtError{"'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued"}
		}
	}
	if !strings.EqualFold(header.Alg, "RS256") {
		return nil, &jwtError{"Integration not found"}
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(app.key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, &jwtError{"Integration not found"}
	}
	return app, nil
}
