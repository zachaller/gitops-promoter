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
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Credential is an access token or a username/password pair accepted by one provider.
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

type githubApp struct {
	id            int64
	clientID      string
	key           *rsa.PublicKey
	installations []GitHubInstallation
}

type installationToken struct {
	installationID int64
	appID          int64
	account        string
	expires        time.Time
}

// principal is the authenticated caller.
type principal struct {
	name           string
	key            string
	installationID int64
	appID          int64
	account        string // installation account (GitHub installation tokens)
}

// AddCredential registers a token or a username/password pair for a provider (B-AUTH1).
func (s *Server) AddCredential(c Credential) error {
	if !c.Provider.Valid() {
		return fmt.Errorf("unknown provider %q", c.Provider)
	}
	if c.Token == "" && c.Username == "" {
		return errors.New("a token or a username is required")
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if c.Token != "" {
		if s.tokens[c.Provider] == nil {
			s.tokens[c.Provider] = map[string]bool{}
		}
		s.tokens[c.Provider][c.Token] = true
	}
	if c.Username != "" {
		if s.basics[c.Provider] == nil {
			s.basics[c.Provider] = map[string]string{}
		}
		s.basics[c.Provider][c.Username] = c.Password
	}
	return nil
}

// RegisterGitHubApp registers (or replaces) a GitHub App (B-GH1).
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
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.apps[req.AppID] = app
	return nil
}

func parseRSAPublicKey(pemText string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("no PEM block found in public key")
	}
	var parsed any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PUBLIC KEY":
		parsed, err = x509.ParsePKCS1PublicKey(block.Bytes)
	case "PUBLIC KEY":
		parsed, err = x509.ParsePKIXPublicKey(block.Bytes)
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	switch k := parsed.(type) {
	case *rsa.PrivateKey:
		return &k.PublicKey, nil
	case *rsa.PublicKey:
		return k, nil
	default:
		return nil, errors.New("the key is not an RSA key")
	}
}

// clearAuth removes every credential, app and installation token.
func (s *Server) clearAuth() {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.tokens = map[Provider]map[string]bool{}
	s.basics = map[Provider]map[string]string{}
	s.apps = map[int64]*githubApp{}
	s.installTokens = map[string]*installationToken{}
}

// tokenPrincipal resolves an access token of p.
func (s *Server) tokenPrincipal(p Provider, token string) *principal {
	if token == "" {
		return nil
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.tokens[p][token] {
		return &principal{name: TokenUser(p), key: "token:" + token}
	}
	if p == GitHub {
		if it, ok := s.installTokens[token]; ok {
			if s.now().Before(it.expires) {
				return &principal{
					name:           "promoter-app[bot]",
					key:            "installation:" + strconv.FormatInt(it.installationID, 10),
					installationID: it.installationID,
					appID:          it.appID,
					account:        it.account,
				}
			}
			delete(s.installTokens, token)
		}
	}
	return nil
}

// basicPrincipal resolves basic auth: a registered user/password pair, or a token as password (B-AUTH3/4).
func (s *Server) basicPrincipal(p Provider, user, password string) *principal {
	s.authMu.Lock()
	pw, ok := s.basics[p][user]
	s.authMu.Unlock()
	if ok && pw == password {
		return &principal{name: user, key: "user:" + user}
	}
	if p == BitbucketDataCenter && !strings.EqualFold(user, TokenUser(p)) {
		return nil
	}
	return s.tokenPrincipal(p, password)
}

// authorizationToken returns the token of an "Authorization: <scheme> <token>" header for one of schemes.
func authorizationToken(r *http.Request, schemes ...string) string {
	h := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok {
		return ""
	}
	for _, sc := range schemes {
		if strings.EqualFold(scheme, sc) {
			return strings.TrimSpace(token)
		}
	}
	return ""
}

// authenticate resolves the principal of a REST request (B-AUTH3).
func (s *Server) authenticate(p Provider, r *http.Request) *principal {
	switch p {
	case GitHub:
		return s.tokenPrincipal(p, authorizationToken(r, "token", "Bearer"))
	case GitLab:
		if t := r.Header.Get("Private-Token"); t != "" {
			return s.tokenPrincipal(p, t)
		}
		return s.tokenPrincipal(p, authorizationToken(r, "Bearer"))
	case AzureDevOps:
		if user, pw, ok := r.BasicAuth(); ok {
			return s.basicPrincipal(p, user, pw)
		}
		return s.tokenPrincipal(p, authorizationToken(r, "Bearer"))
	case BitbucketCloud:
		return s.tokenPrincipal(p, authorizationToken(r, "Bearer"))
	case Gitea, Forgejo:
		if t := authorizationToken(r, "token", "Bearer"); t != "" {
			return s.tokenPrincipal(p, t)
		}
		if user, pw, ok := r.BasicAuth(); ok {
			return s.basicPrincipal(p, user, pw)
		}
		if t := r.URL.Query().Get("access_token"); t != "" {
			return s.tokenPrincipal(p, t)
		}
		return nil
	case BitbucketDataCenter:
		if t := authorizationToken(r, "Bearer"); t != "" {
			return s.tokenPrincipal(p, t)
		}
		if user, pw, ok := r.BasicAuth(); ok {
			return s.basicPrincipal(p, user, pw)
		}
		return nil
	}
	return nil
}

// authenticateGit resolves the principal of a git smart HTTP request (B-AUTH4).
func (s *Server) authenticateGit(p Provider, r *http.Request) *principal {
	if user, pw, ok := r.BasicAuth(); ok {
		return s.basicPrincipal(p, user, pw)
	}
	if p == BitbucketDataCenter {
		return s.tokenPrincipal(p, authorizationToken(r, "Bearer"))
	}
	return nil
}

// writeUnauthorized writes p's 401 response (B-AUTH5).
func writeUnauthorized(w http.ResponseWriter, p Provider) {
	switch p {
	case GitHub:
		writeGitHubError(w, http.StatusUnauthorized, "Bad credentials", nil)
	case GitLab:
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "401 Unauthorized"})
	case AzureDevOps:
		w.Header().Set("X-Tfs-Fedauthrealm", "Microsoft.TeamFoundation.Server")
		w.Header().Set("WWW-Authenticate", `Basic realm="https://dev.azure.com/"`)
		writeEmpty(w, http.StatusUnauthorized)
	case BitbucketCloud:
		writeBitbucketError(w, http.StatusUnauthorized, "Token is invalid or not supported for this endpoint.", nil)
	case BitbucketDataCenter:
		writeBBDCError(w, http.StatusUnauthorized, "Authentication failed. Please check your credentials and try again.",
			"com.atlassian.bitbucket.auth.IncorrectPasswordAuthenticationException", nil)
	case Gitea, Forgejo:
		writeProviderError(w, p, http.StatusUnauthorized, "token is required")
	}
}

// ---- GitHub App JWTs (B-GH2) ----

// authenticateApp verifies a GitHub App JWT; it returns the principal or the GitHub error message.
func (s *Server) authenticateApp(r *http.Request) (*principal, string) {
	const undecodable = "A JSON web token could not be decoded"
	token := authorizationToken(r, "Bearer")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, undecodable
	}
	headerJSON, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[0], "="))
	payloadJSON, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	sig, err3 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, undecodable
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims map[string]any
	dec := json.NewDecoder(strings.NewReader(string(payloadJSON)))
	dec.UseNumber()
	if json.Unmarshal(headerJSON, &header) != nil || dec.Decode(&claims) != nil {
		return nil, undecodable
	}

	s.authMu.Lock()
	var app *githubApp
	issErr := "'Issuer' claim ('iss') must be an Integer"
	switch iss := claims["iss"].(type) {
	case json.Number:
		if id, err := iss.Int64(); err == nil {
			app = s.apps[id]
			issErr = ""
		}
	case string:
		if id, err := strconv.ParseInt(iss, 10, 64); err == nil {
			app = s.apps[id]
			issErr = ""
		} else {
			for _, a := range s.apps {
				if a.clientID != "" && a.clientID == iss {
					app = a
					issErr = ""
					break
				}
			}
		}
	}
	s.authMu.Unlock()
	if issErr != "" {
		return nil, issErr
	}

	now := s.now()
	exp, okExp := numericClaim(claims["exp"])
	if !okExp {
		return nil, "'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires."
	}
	if float64(now.Unix()) >= exp {
		return nil, "'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires."
	}
	if exp > float64(now.Add(10*time.Minute).Unix())+1 {
		return nil, "'Expiration time' claim ('exp') is too far in the future"
	}
	if iat, ok := numericClaim(claims["iat"]); ok {
		if iat > float64(now.Unix())+5 {
			return nil, "'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued."
		}
	} else if _, present := claims["iat"]; present {
		return nil, "'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued."
	}
	if app == nil || header.Alg != "RS256" {
		return nil, "Integration not found"
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(app.key, crypto.SHA256, digest[:], sig) != nil {
		return nil, "Integration not found"
	}
	return &principal{name: "promoter-app", key: "app:" + strconv.FormatInt(app.id, 10), appID: app.id}, ""
}

func numericClaim(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	case float64:
		return n, true
	}
	return 0, false
}

// appInstallations returns a copy of app's installations.
func (s *Server) appInstallations(appID int64) []GitHubInstallation {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	app := s.apps[appID]
	if app == nil {
		return nil
	}
	return append([]GitHubInstallation(nil), app.installations...)
}

// issueInstallationToken creates an installation token valid for TokenTTL.
func (s *Server) issueInstallationToken(appID int64, inst GitHubInstallation) (string, time.Time) {
	buf := make([]byte, 20)
	_, _ = rand.Read(buf)
	token := "ghs_" + hex.EncodeToString(buf)
	ttl := s.Behavior(GitHub).TokenTTL.Duration
	if ttl <= 0 {
		ttl = time.Hour
	}
	expires := s.now().Add(ttl)
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.installTokens[token] = &installationToken{installationID: inst.ID, appID: appID, account: inst.Account, expires: expires}
	return token, expires
}
