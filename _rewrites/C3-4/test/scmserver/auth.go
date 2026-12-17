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
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Credential is a token or a username/password pair accepted by one provider.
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
	expires        time.Time
	account        string
	installationID int64
	appID          int64
}

const githubAppPrincipal = "promoter-app[bot]"

// AddCredential registers a token or username/password pair for a provider.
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
	key, err := parseRSAPublicKey(req.PublicKeyPEM)
	if err != nil {
		return err
	}
	app := &githubApp{
		key:           key,
		clientID:      req.ClientID,
		installations: append([]GitHubInstallation(nil), req.Installations...),
		id:            req.AppID,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apps[req.AppID] = app
	return nil
}

func parseRSAPublicKey(pemText string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("no PEM block found in public key")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse RSA private key: %w", err)
		}
		return &k.PublicKey, nil
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse private key: %w", err)
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("the private key is not an RSA key")
		}
		return &rk.PublicKey, nil
	case "RSA PUBLIC KEY":
		k, err := x509.ParsePKCS1PublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse RSA public key: %w", err)
		}
		return k, nil
	case "PUBLIC KEY":
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse public key: %w", err)
		}
		rk, ok := k.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("the public key is not an RSA key")
		}
		return rk, nil
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q in public key", block.Type)
	}
}

// tokenPrincipal authenticates an access token of p (personal or GitHub installation token).
func (s *Server) tokenPrincipal(p Provider, token string) (principal, bool) {
	if token == "" {
		return principal{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens[p][token] {
		return principal{name: TokenUser(p), key: "token:" + token}, true
	}
	if p == GitHub {
		if it, ok := s.instTokens[token]; ok && s.now().Before(it.expires) {
			return principal{
				name:           githubAppPrincipal,
				key:            "installation:" + strconv.FormatInt(it.installationID, 10),
				installationID: it.installationID,
				appID:          it.appID,
			}, true
		}
	}
	return principal{}, false
}

// basicPrincipal authenticates a basic auth pair of p.
func (s *Server) basicPrincipal(p Provider, user, password string) (principal, bool) {
	s.mu.Lock()
	if pw, ok := s.users[p][user]; ok && user != "" && pw == password {
		s.mu.Unlock()
		return principal{name: user, key: "user:" + user}, true
	}
	s.mu.Unlock()
	if p == BitbucketDataCenter && !strings.EqualFold(user, TokenUser(p)) {
		return principal{}, false
	}
	return s.tokenPrincipal(p, password)
}

// authToken returns the token of an Authorization header with one of the given schemes.
func authToken(r *http.Request, schemes ...string) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(h, " ")
	if !ok {
		return "", false
	}
	for _, sc := range schemes {
		if strings.EqualFold(scheme, sc) {
			return strings.TrimSpace(token), true
		}
	}
	return "", false
}

// restPrincipal authenticates a REST request of p (B-AUTH3).
func (s *Server) restPrincipal(p Provider, r *http.Request) (principal, bool) {
	switch p {
	case GitHub:
		if t, ok := authToken(r, "token", "Bearer"); ok {
			return s.tokenPrincipal(p, t)
		}
	case GitLab:
		if t := r.Header.Get("Private-Token"); t != "" {
			return s.tokenPrincipal(p, t)
		}
		if t, ok := authToken(r, "Bearer"); ok {
			return s.tokenPrincipal(p, t)
		}
	case AzureDevOps:
		if user, pw, ok := r.BasicAuth(); ok {
			return s.basicPrincipal(p, user, pw)
		}
		if t, ok := authToken(r, "Bearer"); ok {
			return s.tokenPrincipal(p, t)
		}
	case BitbucketCloud:
		if t, ok := authToken(r, "Bearer"); ok {
			return s.tokenPrincipal(p, t)
		}
	case Gitea, Forgejo:
		if t, ok := authToken(r, "token", "Bearer"); ok {
			if pr, ok := s.tokenPrincipal(p, t); ok {
				return pr, true
			}
		}
		if user, pw, ok := r.BasicAuth(); ok {
			if pr, ok := s.basicPrincipal(p, user, pw); ok {
				return pr, true
			}
		}
		if t := r.URL.Query().Get("access_token"); t != "" {
			return s.tokenPrincipal(p, t)
		}
	case BitbucketDataCenter:
		if t, ok := authToken(r, "Bearer"); ok {
			return s.tokenPrincipal(p, t)
		}
		if user, pw, ok := r.BasicAuth(); ok {
			return s.basicPrincipal(p, user, pw)
		}
	default:
	}
	return principal{}, false
}

// gitPrincipal authenticates a git smart HTTP request of p (B-AUTH4).
func (s *Server) gitPrincipal(p Provider, r *http.Request) (principal, bool) {
	if p == BitbucketDataCenter {
		if t, ok := authToken(r, "Bearer"); ok {
			if pr, ok := s.tokenPrincipal(p, t); ok {
				return pr, true
			}
		}
	}
	if user, pw, ok := r.BasicAuth(); ok {
		return s.basicPrincipal(p, user, pw)
	}
	return principal{}, false
}

// writeUnauthorized writes p's 401 response (B-AUTH5).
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
		writeBitbucketError(w, http.StatusUnauthorized, "Token is invalid or not supported for this endpoint.", nil)
	case BitbucketDataCenter:
		writeBBDCError(w, http.StatusUnauthorized,
			"Authentication failed. Please check your credentials and try again.",
			"com.atlassian.bitbucket.auth.IncorrectPasswordAuthenticationException", nil)
	default:
		writeProviderError(w, p, http.StatusUnauthorized, "token is required")
	}
}

// stableUserID derives a stable user number in 1..1000000 from a rate-limit key.
func stableUserID(key string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32()%1000000) + 1
}

// jwtError is a GitHub App JWT authentication failure.
type jwtError struct{ msg string }

func (e *jwtError) Error() string { return e.msg }

// appFromJWT authenticates a GitHub App JWT (B-GH2).
func (s *Server) appFromJWT(r *http.Request) (*githubApp, error) {
	token, ok := authToken(r, "Bearer")
	if !ok {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}
	headerJSON, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	payloadJSON, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims map[string]any
	if json.Unmarshal(headerJSON, &header) != nil || json.Unmarshal(payloadJSON, &claims) != nil {
		return nil, &jwtError{"A JSON web token could not be decoded"}
	}

	s.mu.Lock()
	var app *githubApp
	switch iss := claims["iss"].(type) {
	case float64:
		app = s.apps[int64(iss)]
		if app == nil {
			app = &githubApp{id: -1}
		}
	case string:
		if id, err := strconv.ParseInt(iss, 10, 64); err == nil {
			app = s.apps[id]
			if app == nil {
				app = &githubApp{id: -1}
			}
		} else {
			for _, a := range s.apps {
				if a.clientID != "" && a.clientID == iss {
					app = a
					break
				}
			}
		}
	default:
	}
	s.mu.Unlock()
	if app == nil {
		return nil, &jwtError{"'Issuer' claim ('iss') must be an Integer"}
	}

	now := s.now()
	exp, ok := claims["exp"].(float64)
	if !ok || time.Unix(int64(exp), 0).Before(now) {
		return nil, &jwtError{"'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires"}
	}
	if iat, ok := claims["iat"].(float64); ok && time.Unix(int64(iat), 0).After(now.Add(time.Minute)) {
		return nil, &jwtError{"'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued"}
	}
	if time.Unix(int64(exp), 0).After(now.Add(10*time.Minute + 30*time.Second)) {
		return nil, &jwtError{"'Expiration time' claim ('exp') is too far in the future"}
	}
	if app.key == nil || header.Alg != "RS256" {
		return nil, &jwtError{"Integration not found"}
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(app.key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, &jwtError{"Integration not found"}
	}
	return app, nil
}

// issueInstallationToken issues an installation token valid for TokenTTL.
func (s *Server) issueInstallationToken(app *githubApp, inst GitHubInstallation) (string, time.Time) {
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
	s.instTokens[token] = &installationToken{
		expires: expires, account: inst.Account, installationID: inst.ID, appID: app.id,
	}
	return token, expires
}

// installationAccount returns the account of an installation-token principal ("" for other principals).
func (s *Server) installationAccount(pr principal) (string, bool) {
	if pr.installationID == 0 {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if app, ok := s.apps[pr.appID]; ok {
		for _, inst := range app.installations {
			if inst.ID == pr.installationID {
				return inst.Account, true
			}
		}
	}
	for _, it := range s.instTokens {
		if it.installationID == pr.installationID {
			return it.account, true
		}
	}
	return "", true
}
