package cli

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	oauthScope             = "mcp:tools"
	oauthAccessTokenTTL    = time.Hour
	oauthRefreshTokenTTL   = 30 * 24 * time.Hour
	oauthAuthCodeTTL       = 2 * time.Minute
	oauthMaxBodyBytes      = 64 << 10 // 64 KiB
	oauthMaxAuthCodes      = 256
	oauthMaxDynamicClients = 64
	oauthCSRFCookie        = "cortexdb_oauth_csrf"
	oauthFailWindow        = 15 * time.Minute
	oauthMaxFailsPerWindow = 5
	oauthDCRWindow         = time.Hour
	oauthMaxDCRPerWindow   = 10
)

// oauthConfig configures the built-in OAuth 2.1 server protecting /mcp.
type oauthConfig struct {
	PublicURL        string   // e.g. "https://cortexdb.superleo.app" (no trailing slash)
	MasterToken      string   // passphrase for /oauth/authorize and optional static Bearer
	ClientID         string   // optional pre-registered confidential client_id
	ClientSecret     string   // optional pre-registered confidential client_secret
	RedirectPatterns []string // optional allowlist of redirect_uri patterns (exact or glob)
	AllowDCR         bool     // enable RFC 7591 /oauth/register
	AllowStaticToken bool     // accept MasterToken directly as Authorization: Bearer
	StateDir         string   // optional directory for persisting hashed refresh tokens / dynamic clients
}

type oauthServer struct {
	cfg        oauthConfig
	resource   string // PublicURL + "/mcp"
	signingKey []byte // derived from MasterToken
	masterTag  string // derived from MasterToken; rotation invalidates stored refresh tokens
	statePath  string

	mu        sync.Mutex
	codes     map[string]*oauthAuthCode
	refreshes map[string]*persistedRefreshToken
	clients   map[string]*registeredClient
	fails     map[string][]time.Time
	dcrHits   map[string][]time.Time
	now       func() time.Time
}

type oauthAuthCode struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	Scope               string
	ExpiresAt           time.Time
}

type persistedRefreshToken struct {
	Hash      string    `json:"hash"`
	FamilyID  string    `json:"family_id"`
	ClientID  string    `json:"client_id"`
	Resource  string    `json:"resource,omitempty"`
	Scope     string    `json:"scope"`
	MasterTag string    `json:"master_tag"`
	ExpiresAt time.Time `json:"expires_at"`
	Used      bool      `json:"used"`
	Revoked   bool      `json:"revoked"`
}

type registeredClient struct {
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret,omitempty"` // SHA-256 hex for dynamic clients, empty for public clients
	ClientName   string    `json:"client_name,omitempty"`
	RedirectURIs []string  `json:"redirect_uris"`
	AuthMethod   string    `json:"token_endpoint_auth_method"`
	CreatedAt    time.Time `json:"created_at"`
}

type oauthPersistedState struct {
	Version int                               `json:"version"`
	Tokens  map[string]*persistedRefreshToken `json:"tokens,omitempty"`
	Clients map[string]*registeredClient      `json:"clients,omitempty"`
}

type oauthAccessPayload struct {
	V   int    `json:"v"`
	JTI string `json:"jti"`
	CID string `json:"cid"`
	AUD string `json:"aud,omitempty"`
	SCP string `json:"scp"`
	IAT int64  `json:"iat"`
	EXP int64  `json:"exp"`
}

func newOAuthServer(cfg oauthConfig) (*oauthServer, error) {
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if cfg.PublicURL == "" {
		return nil, errors.New("oauth requires a public URL (--public-url or CORTEXDB_MCP_PUBLIC_URL)")
	}
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("invalid public URL %q: want https://host", cfg.PublicURL)
	}
	if cfg.MasterToken == "" {
		return nil, errors.New("oauth requires an access token (--token-file or CORTEXDB_MCP_TOKEN)")
	}
	if (cfg.ClientID == "") != (cfg.ClientSecret == "") {
		return nil, errors.New("pre-registered OAuth client needs both --oauth-client-id and --oauth-client-secret-file")
	}

	s := &oauthServer{
		cfg:        cfg,
		resource:   cfg.PublicURL + "/mcp",
		signingKey: deriveOAuthKey(cfg.MasterToken, "cortexdb-mcp-oauth-v1-signing-key"),
		masterTag:  hex.EncodeToString(deriveOAuthKey(cfg.MasterToken, "cortexdb-mcp-oauth-v1-master-tag")[:16]),
		codes:      make(map[string]*oauthAuthCode),
		refreshes:  make(map[string]*persistedRefreshToken),
		clients:    make(map[string]*registeredClient),
		fails:      make(map[string][]time.Time),
		dcrHits:    make(map[string][]time.Time),
		now:        time.Now,
	}
	if strings.TrimSpace(cfg.StateDir) != "" {
		if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create oauth state dir: %w", err)
		}
		s.statePath = filepath.Join(cfg.StateDir, "oauth_state.json")
		if err := s.loadState(); err != nil {
			return nil, fmt.Errorf("load oauth state: %w", err)
		}
	}
	return s, nil
}

func deriveOAuthKey(master, domain string) []byte {
	m := hmac.New(sha256.New, []byte(master))
	m.Write([]byte(domain))
	return m.Sum(nil)
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func randomToken(prefix string, nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// register mounts OAuth discovery and authorization endpoints on mux.
func (s *oauthServer) register(mux *http.ServeMux) {
	prm := &oauthex.ProtectedResourceMetadata{
		Resource:               s.resource,
		AuthorizationServers:   []string{s.cfg.PublicURL},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        []string{oauthScope},
		ResourceName:           "CortexDB",
	}
	prmHandler := auth.ProtectedResourceMetadataHandler(prm)
	mux.Handle("/.well-known/oauth-protected-resource", prmHandler)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", prmHandler)
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server/mcp", s.handleAuthServerMetadata)
	mux.HandleFunc("/.well-known/openid-configuration", s.handleAuthServerMetadata)
	mux.HandleFunc("/.well-known/openid-configuration/mcp", s.handleAuthServerMetadata)
	mux.HandleFunc("/oauth/authorize", s.handleAuthorize)
	mux.HandleFunc("/oauth/token", s.handleToken)
	if s.cfg.AllowDCR {
		mux.HandleFunc("/oauth/register", s.handleRegister)
	}
}

func (s *oauthServer) resourceMetadataURL() string {
	return s.cfg.PublicURL + "/.well-known/oauth-protected-resource/mcp"
}

// verifyBearer verifies either an OAuth access token issued by this server or,
// when AllowStaticToken is enabled, the configured MasterToken.
func (s *oauthServer) verifyBearer(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if s.cfg.AllowStaticToken && constantTimeEqual(token, s.cfg.MasterToken) {
		return &auth.TokenInfo{
			Scopes:     []string{oauthScope},
			Expiration: s.now().Add(oauthAccessTokenTTL),
			UserID:     "static",
		}, nil
	}
	payload, err := s.parseAccessToken(token)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	if payload.AUD != "" && !s.matchesResource(payload.AUD) {
		return nil, fmt.Errorf("%w: resource mismatch", auth.ErrInvalidToken)
	}
	return &auth.TokenInfo{
		Scopes:     strings.Fields(payload.SCP),
		Expiration: time.Unix(payload.EXP, 0),
		UserID:     payload.CID,
	}, nil
}

func (s *oauthServer) issueAccessToken(clientID, resource, scope string) (string, int, error) {
	jti, err := randomToken("", 16)
	if err != nil {
		return "", 0, err
	}
	now := s.now().UTC()
	if scope == "" {
		scope = oauthScope
	}
	if resource == "" {
		resource = s.resource
	}
	p := oauthAccessPayload{
		V:   1,
		JTI: jti,
		CID: clientID,
		AUD: resource,
		SCP: scope,
		IAT: now.Unix(),
		EXP: now.Add(oauthAccessTokenTTL).Unix(),
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", 0, err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.sign([]byte(encoded))
	return "cdb_at_" + encoded + "." + base64.RawURLEncoding.EncodeToString(sig), int(oauthAccessTokenTTL / time.Second), nil
}

func (s *oauthServer) parseAccessToken(token string) (*oauthAccessPayload, error) {
	const prefix = "cdb_at_"
	if !strings.HasPrefix(token, prefix) {
		return nil, errors.New("unknown token format")
	}
	rest := strings.TrimPrefix(token, prefix)
	encoded, sigB64, ok := strings.Cut(rest, ".")
	if !ok || encoded == "" || sigB64 == "" {
		return nil, errors.New("malformed token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	wantSig := s.sign([]byte(encoded))
	if !hmac.Equal(gotSig, wantSig) {
		return nil, errors.New("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("malformed payload")
	}
	var p oauthAccessPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("bad payload")
	}
	if p.V != 1 || p.CID == "" || p.EXP == 0 {
		return nil, errors.New("incomplete payload")
	}
	return &p, nil
}

func (s *oauthServer) sign(data []byte) []byte {
	m := hmac.New(sha256.New, s.signingKey)
	m.Write(data)
	return m.Sum(nil)
}

func (s *oauthServer) matchesResource(raw string) bool {
	got := strings.TrimRight(strings.TrimSpace(raw), "/")
	return got == s.resource || got == s.cfg.PublicURL
}

func (s *oauthServer) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authMethods := []string{"client_secret_basic", "client_secret_post"}
	if s.cfg.AllowDCR {
		authMethods = append(authMethods, "none")
	}
	meta := map[string]any{
		"issuer":                                s.cfg.PublicURL,
		"authorization_endpoint":                s.cfg.PublicURL + "/oauth/authorize",
		"token_endpoint":                        s.cfg.PublicURL + "/oauth/token",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": authMethods,
		"scopes_supported":                      []string{oauthScope},
	}
	if s.cfg.AllowDCR {
		meta["registration_endpoint"] = s.cfg.PublicURL + "/oauth/register"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(meta)
}

func (s *oauthServer) handleRegister(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	ip := clientIP(r)
	if !s.allowRateLimit(s.dcrHits, ip, oauthDCRWindow, oauthMaxDCRPerWindow) {
		w.Header().Set("Retry-After", "3600")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registration attempts")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes)
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "1 to 10 redirect_uris required")
		return
	}
	for _, ru := range req.RedirectURIs {
		if err := s.validateRedirectURI(ru, nil); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	cid, err := randomToken("cdb_cid_", 16)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	var plainSecret, secretHash string
	if authMethod != "none" {
		plainSecret, err = randomToken("cdb_cs_", 24)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_secret")
			return
		}
		secretHash = sha256Hex(plainSecret)
	}

	s.mu.Lock()
	if len(s.clients) >= oauthMaxDynamicClients {
		// Evict oldest dynamic client to keep state bounded.
		var oldestID string
		var oldestTime time.Time
		for id, c := range s.clients {
			if oldestID == "" || c.CreatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = c.CreatedAt
			}
		}
		if oldestID != "" {
			delete(s.clients, oldestID)
		}
	}
	now := s.now().UTC()
	s.clients[cid] = &registeredClient{
		ClientID:     cid,
		ClientSecret: secretHash,
		ClientName:   strings.TrimSpace(req.ClientName),
		RedirectURIs: req.RedirectURIs,
		AuthMethod:   authMethod,
		CreatedAt:    now,
	}
	_ = s.saveStateLocked()
	s.mu.Unlock()

	resp := map[string]any{
		"client_id":                  cid,
		"client_id_issued_at":        now.Unix(),
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
	}
	if req.ClientName != "" {
		resp["client_name"] = strings.TrimSpace(req.ClientName)
	}
	if plainSecret != "" {
		resp["client_secret"] = plainSecret
		resp["client_secret_expires_at"] = 0
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

type authorizeParams struct {
	ClientID            string
	RedirectURI         string
	State               string
	Scope               string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
}

func (s *oauthServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	setHTMLSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		p, errMsg := s.parseAndValidateAuthorize(r.URL.Query())
		if errMsg != "" {
			// RFC 6749 §4.1.2.1: never redirect on invalid client_id or redirect_uri.
			log.Printf("cortexdb oauth: authorize GET rejected: %s (client=%q redirect_host=%q)", errMsg, p.ClientID, safeURLHost(p.RedirectURI))
			s.renderAuthorizeError(w, http.StatusBadRequest, errMsg)
			return
		}
		s.renderConsentPage(w, r, p, http.StatusOK, "")
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes)
		if err := r.ParseForm(); err != nil {
			s.renderAuthorizeError(w, http.StatusBadRequest, "invalid form submission")
			return
		}
		p, errMsg := s.parseAndValidateAuthorize(r.PostForm)
		if errMsg != "" {
			log.Printf("cortexdb oauth: authorize POST rejected: %s (client=%q redirect_host=%q)", errMsg, p.ClientID, safeURLHost(p.RedirectURI))
			s.renderAuthorizeError(w, http.StatusBadRequest, errMsg)
			return
		}
		// Verify CSRF double-submit token before anything else.
		csrfCookie, err := r.Cookie(oauthCSRFCookie)
		csrfField := r.PostForm.Get("csrf")
		if err != nil || csrfCookie.Value == "" || !constantTimeEqual(csrfCookie.Value, csrfField) {
			s.renderConsentPage(w, r, p, http.StatusForbidden, "Session expired — try again")
			return
		}
		if r.PostForm.Get("decision") == "deny" {
			s.clearCSRFCookie(w, r)
			redirectWithError(w, r, p.RedirectURI, p.State, "access_denied", "user denied authorization")
			return
		}

		ip := clientIP(r)
		if s.isRateLimited(s.fails, ip, oauthFailWindow, oauthMaxFailsPerWindow) {
			w.Header().Set("Retry-After", "900")
			s.renderConsentPage(w, r, p, http.StatusTooManyRequests, "Too many failed attempts — try again later")
			return
		}

		token := r.PostForm.Get("token")
		if !constantTimeEqual(token, s.cfg.MasterToken) {
			s.recordHit(s.fails, ip, oauthFailWindow)
			s.renderConsentPage(w, r, p, http.StatusUnauthorized, "Wrong token")
			return
		}
		s.clearHits(s.fails, ip)
		s.clearCSRFCookie(w, r)

		code, err := s.mintAuthCode(p)
		if err != nil {
			s.renderAuthorizeError(w, http.StatusInternalServerError, "failed to issue authorization code")
			return
		}
		u, err := url.Parse(p.RedirectURI)
		if err != nil {
			s.renderAuthorizeError(w, http.StatusBadRequest, "invalid redirect_uri")
			return
		}
		q := u.Query()
		q.Set("code", code)
		if p.State != "" {
			q.Set("state", p.State)
		}
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *oauthServer) parseAndValidateAuthorize(vals url.Values) (authorizeParams, string) {
	p := authorizeParams{
		ClientID:            strings.TrimSpace(vals.Get("client_id")),
		RedirectURI:         strings.TrimSpace(vals.Get("redirect_uri")),
		State:               vals.Get("state"),
		Scope:               strings.TrimSpace(vals.Get("scope")),
		CodeChallenge:       strings.TrimSpace(vals.Get("code_challenge")),
		CodeChallengeMethod: strings.TrimSpace(vals.Get("code_challenge_method")),
		Resource:            strings.TrimSpace(vals.Get("resource")),
	}
	if vals.Get("response_type") != "code" {
		return p, "response_type must be code"
	}
	if p.ClientID == "" {
		return p, "missing client_id"
	}
	isPublic, allowedURIs, ok := s.lookupClient(p.ClientID)
	if !ok {
		return p, "unknown client_id"
	}
	if err := s.validateRedirectURI(p.RedirectURI, allowedURIs); err != nil {
		return p, "invalid redirect_uri: " + err.Error()
	}
	if p.CodeChallenge != "" {
		if p.CodeChallengeMethod != "S256" {
			return p, "code_challenge_method must be S256"
		}
	} else if isPublic {
		return p, "PKCE code_challenge (S256) is required"
	}
	if p.Resource != "" && !s.matchesResource(p.Resource) {
		return p, "resource does not match this MCP server"
	}
	// Single-user MCP gateway grants only the fixed mcp:tools scope.
	p.Scope = oauthScope
	return p, ""
}

func (s *oauthServer) lookupClient(clientID string) (isPublic bool, allowedURIs []string, ok bool) {
	if s.cfg.ClientID != "" && constantTimeEqual(clientID, s.cfg.ClientID) {
		return false, nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, exists := s.clients[clientID]; exists {
		return c.AuthMethod == "none", c.RedirectURIs, true
	}
	return false, nil, false
}

func (s *oauthServer) validateRedirectURI(raw string, clientURIs []string) error {
	if raw == "" {
		return errors.New("empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return errors.New("malformed URL")
	}
	host := u.Hostname()
	switch u.Scheme {
	case "https":
		// Allowed.
	case "http":
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return errors.New("must use https (or loopback http)")
		}
	default:
		return errors.New("unsupported scheme")
	}
	if len(clientURIs) > 0 {
		matched := false
		for _, allowed := range clientURIs {
			if raw == allowed {
				matched = true
				break
			}
		}
		if !matched {
			return errors.New("redirect_uri not registered for client")
		}
	}
	if len(s.cfg.RedirectPatterns) > 0 {
		matched := false
		for _, pat := range s.cfg.RedirectPatterns {
			if matchRedirectPattern(pat, raw) {
				matched = true
				break
			}
		}
		if !matched {
			return errors.New("redirect_uri not in allowlist")
		}
	}
	return nil
}

func matchRedirectPattern(pattern, candidate string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == candidate {
		return true
	}
	// Support subdomain wildcards like "https://*.google.com/*".
	if strings.Contains(pattern, "://*.") {
		scheme, rest, ok := strings.Cut(pattern, "://*.")
		if !ok {
			return false
		}
		domainPat, pathPat, hasPath := strings.Cut(rest, "/")
		u, err := url.Parse(candidate)
		if err != nil || !strings.EqualFold(u.Scheme, scheme) {
			return false
		}
		host := strings.ToLower(u.Hostname())
		domainPat = strings.ToLower(domainPat)
		if host != domainPat && !strings.HasSuffix(host, "."+domainPat) {
			return false
		}
		if !hasPath || pathPat == "" || pathPat == "*" {
			return true
		}
		candPath := strings.TrimPrefix(u.Path, "/")
		if strings.HasSuffix(pathPat, "*") {
			return strings.HasPrefix(candPath, strings.TrimSuffix(pathPat, "*"))
		}
		return candPath == pathPat
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(candidate, strings.TrimSuffix(pattern, "*"))
	}
	ok, _ := path.Match(pattern, candidate)
	return ok
}

func (s *oauthServer) mintAuthCode(p authorizeParams) (string, error) {
	code, err := randomToken("cdb_ac_", 32)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, c := range s.codes {
		if now.After(c.ExpiresAt) {
			delete(s.codes, k)
		}
	}
	if len(s.codes) >= oauthMaxAuthCodes {
		return "", errors.New("too many pending authorization codes")
	}
	s.codes[code] = &oauthAuthCode{
		ClientID:            p.ClientID,
		RedirectURI:         p.RedirectURI,
		CodeChallenge:       p.CodeChallenge,
		CodeChallengeMethod: p.CodeChallengeMethod,
		Resource:            p.Resource,
		Scope:               p.Scope,
		ExpiresAt:           now.Add(oauthAuthCodeTTL),
	}
	return code, nil
}

func (s *oauthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	ip := clientIP(r)
	if s.isRateLimited(s.fails, ip, oauthFailWindow, oauthMaxFailsPerWindow*4) {
		w.Header().Set("Retry-After", "900")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many failed token attempts")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	clientID, ok := s.authenticateTokenClient(r)
	if !ok {
		s.recordHit(s.fails, ip, oauthFailWindow)
		w.Header().Set("WWW-Authenticate", `Basic realm="cortexdb"`)
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		s.handleAuthCodeExchange(w, r, clientID, ip)
	case "refresh_token":
		s.handleRefreshExchange(w, r, clientID, ip)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported: authorization_code, refresh_token")
	}
}

func (s *oauthServer) authenticateTokenClient(r *http.Request) (string, bool) {
	var clientID, clientSecret string
	if basicID, basicSecret, hasBasic := r.BasicAuth(); hasBasic {
		// RFC 6749 §2.3.1: HTTP Basic client credentials are form-URL-encoded.
		if unescaped, err := url.QueryUnescape(basicID); err == nil {
			basicID = unescaped
		}
		if unescaped, err := url.QueryUnescape(basicSecret); err == nil {
			basicSecret = unescaped
		}
		clientID = basicID
		clientSecret = basicSecret
	} else {
		clientID = strings.TrimSpace(r.PostForm.Get("client_id"))
		clientSecret = r.PostForm.Get("client_secret")
	}
	if clientID == "" {
		return "", false
	}

	// Pre-registered confidential client.
	if s.cfg.ClientID != "" && constantTimeEqual(clientID, s.cfg.ClientID) {
		if clientSecret == "" || !constantTimeEqual(clientSecret, s.cfg.ClientSecret) {
			return "", false
		}
		return clientID, true
	}

	// Dynamically registered client.
	s.mu.Lock()
	c, exists := s.clients[clientID]
	s.mu.Unlock()
	if !exists {
		return "", false
	}
	if c.AuthMethod == "none" {
		return clientID, true
	}
	if clientSecret == "" || !constantTimeEqual(sha256Hex(clientSecret), c.ClientSecret) {
		return "", false
	}
	return clientID, true
}

func (s *oauthServer) handleAuthCodeExchange(w http.ResponseWriter, r *http.Request, clientID, ip string) {
	code := strings.TrimSpace(r.PostForm.Get("code"))
	redirectURI := strings.TrimSpace(r.PostForm.Get("redirect_uri"))
	codeVerifier := strings.TrimSpace(r.PostForm.Get("code_verifier"))
	resource := strings.TrimSpace(r.PostForm.Get("resource"))
	if code == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing code")
		return
	}

	s.mu.Lock()
	ac, ok := s.codes[code]
	delete(s.codes, code) // single-use: always consume atomically
	s.mu.Unlock()

	if !ok || s.now().After(ac.ExpiresAt) {
		s.recordHit(s.fails, ip, oauthFailWindow)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired authorization code")
		return
	}
	if ac.ClientID != clientID || ac.RedirectURI != redirectURI {
		s.recordHit(s.fails, ip, oauthFailWindow)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "code binding mismatch")
		return
	}
	if ac.CodeChallenge != "" {
		if !verifyPKCES256(codeVerifier, ac.CodeChallenge) {
			s.recordHit(s.fails, ip, oauthFailWindow)
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
			return
		}
	}
	if resource != "" && !s.matchesResource(resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		return
	}
	if resource == "" {
		resource = ac.Resource
	}
	if resource == "" {
		resource = s.resource
	}

	accessToken, expiresIn, err := s.issueAccessToken(clientID, resource, ac.Scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue access token")
		return
	}
	familyID, err := randomToken("fam_", 12)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue refresh token")
		return
	}
	refreshToken, err := s.issueRefreshToken(familyID, clientID, resource, ac.Scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store refresh token")
		return
	}

	writeTokenResponse(w, accessToken, refreshToken, ac.Scope, expiresIn)
}

func (s *oauthServer) handleRefreshExchange(w http.ResponseWriter, r *http.Request, clientID, ip string) {
	rawRT := strings.TrimSpace(r.PostForm.Get("refresh_token"))
	if rawRT == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing refresh_token")
		return
	}
	hash := sha256Hex(rawRT)

	s.mu.Lock()
	rec, ok := s.refreshes[hash]
	if !ok {
		s.mu.Unlock()
		s.recordHit(s.fails, ip, oauthFailWindow)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown refresh token")
		return
	}
	if !constantTimeEqual(rec.MasterTag, s.masterTag) {
		delete(s.refreshes, hash)
		_ = s.saveStateLocked()
		s.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token invalidated by secret rotation")
		return
	}
	if rec.Used || rec.Revoked {
		// OAuth 2.1 refresh token reuse detection: revoke the whole token family.
		log.Printf("cortexdb oauth: refresh token replay detected for client=%s family=%s; revoking family", rec.ClientID, rec.FamilyID)
		for _, other := range s.refreshes {
			if other.FamilyID == rec.FamilyID {
				other.Revoked = true
			}
		}
		_ = s.saveStateLocked()
		s.mu.Unlock()
		s.recordHit(s.fails, ip, oauthFailWindow)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token revoked")
		return
	}
	if s.now().After(rec.ExpiresAt) || rec.ClientID != clientID {
		if s.now().After(rec.ExpiresAt) {
			delete(s.refreshes, hash)
			_ = s.saveStateLocked()
		}
		s.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "expired or mismatched refresh token")
		return
	}
	rec.Used = true
	familyID := rec.FamilyID
	resource := rec.Resource
	scope := rec.Scope
	s.mu.Unlock()

	accessToken, expiresIn, err := s.issueAccessToken(clientID, resource, scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue access token")
		return
	}
	newRT, err := s.issueRefreshToken(familyID, clientID, resource, scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to rotate refresh token")
		return
	}
	writeTokenResponse(w, accessToken, newRT, scope, expiresIn)
}

func (s *oauthServer) issueRefreshToken(familyID, clientID, resource, scope string) (string, error) {
	raw, err := randomToken("cdb_rt_", 32)
	if err != nil {
		return "", err
	}
	hash := sha256Hex(raw)
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.refreshes {
		if now.After(v.ExpiresAt) {
			delete(s.refreshes, k)
		}
	}
	s.refreshes[hash] = &persistedRefreshToken{
		Hash:      hash,
		FamilyID:  familyID,
		ClientID:  clientID,
		Resource:  resource,
		Scope:     scope,
		MasterTag: s.masterTag,
		ExpiresAt: now.Add(oauthRefreshTokenTTL),
	}
	if err := s.saveStateLocked(); err != nil {
		return "", err
	}
	return raw, nil
}

func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return constantTimeEqual(got, challenge)
}

func (s *oauthServer) loadState() error {
	if s.statePath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st oauthPersistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	now := s.now()
	for k, v := range st.Tokens {
		if v != nil && now.Before(v.ExpiresAt) && constantTimeEqual(v.MasterTag, s.masterTag) {
			s.refreshes[k] = v
		}
	}
	for k, c := range st.Clients {
		if c != nil {
			s.clients[k] = c
		}
	}
	return nil
}

func (s *oauthServer) saveStateLocked() error {
	if s.statePath == "" {
		return nil
	}
	st := oauthPersistedState{
		Version: 1,
		Tokens:  s.refreshes,
		Clients: s.clients,
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.statePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.statePath)
}

func (s *oauthServer) isRateLimited(buckets map[string][]time.Time, key string, window time.Duration, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-window)
	kept := pruneTimes(buckets[key], cutoff)
	if len(kept) == 0 {
		delete(buckets, key)
	} else {
		buckets[key] = kept
	}
	return len(kept) >= limit
}

func (s *oauthServer) allowRateLimit(buckets map[string][]time.Time, key string, window time.Duration, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := pruneTimes(buckets[key], now.Add(-window))
	if len(kept) >= limit {
		buckets[key] = kept
		return false
	}
	buckets[key] = append(kept, now)
	return true
}

func (s *oauthServer) recordHit(buckets map[string][]time.Time, key string, window time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := pruneTimes(buckets[key], now.Add(-window))
	buckets[key] = append(kept, now)
}

func (s *oauthServer) clearHits(buckets map[string][]time.Time, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(buckets, key)
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			// Take the rightmost proxy-appended hop so clients cannot spoof XFF to bypass rate limits.
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if h := strings.TrimSpace(parts[i]); h != "" {
					return h
				}
			}
		}
	}
	return host
}

func requestOverTLS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func setHTMLSecurityHeaders(w http.ResponseWriter) {
	setNoStoreHeaders(w)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https: http://localhost:* http://127.0.0.1:*; frame-ancestors 'none'")
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	log.Printf("cortexdb oauth: error status=%d code=%s desc=%q", status, code, desc)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func safeURLHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func writeTokenResponse(w http.ResponseWriter, accessToken, refreshToken, scope string, expiresIn int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	resp := map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   expiresIn,
		"scope":        scope,
	}
	if refreshToken != "" {
		resp["refresh_token"] = refreshToken
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func redirectWithError(w http.ResponseWriter, r *http.Request, redirectURI, state, errCode, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, errCode, http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("error", errCode)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *oauthServer) clearCSRFCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthCSRFCookie,
		Value:    "",
		Path:     "/oauth/authorize",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestOverTLS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *oauthServer) renderConsentPage(w http.ResponseWriter, r *http.Request, p authorizeParams, status int, errMsg string) {
	csrf, err := randomToken("", 16)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oauthCSRFCookie,
		Value:    csrf,
		Path:     "/oauth/authorize",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   requestOverTLS(r),
		SameSite: http.SameSiteLaxMode,
	})
	redirectHost := p.RedirectURI
	if u, err := url.Parse(p.RedirectURI); err == nil && u.Host != "" {
		redirectHost = u.Scheme + "://" + u.Host
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = oauthConsentTmpl.Execute(w, struct {
		Params       authorizeParams
		RedirectHost string
		CSRF         string
		Error        string
	}{
		Params:       p,
		RedirectHost: redirectHost,
		CSRF:         csrf,
		Error:        errMsg,
	})
}

func (s *oauthServer) renderAuthorizeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><title>CortexDB</title><body style=\"font:15px system-ui;padding:32px;background:#faf9f6;color:#15171c\"><h1>CortexDB</h1><p>"+template.HTMLEscapeString(msg)+"</p></body>")
}

var oauthConsentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>CortexDB</title>
<style>
:root { color-scheme: light; --bg: #faf9f6; --card: #ffffff; --fg: #15171c; --muted: #646a75; --line: #e4e1d9; --accent: #0b6e59; --bad: #b91c1c; }
* { box-sizing: border-box; }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; padding: 16px; }
form { width: 100%; max-width: 380px; background: var(--card); border: 1px solid var(--line); border-radius: 14px; padding: 28px 24px; }
h1 { margin: 0 0 16px; font-size: 18px; }
dl { margin: 0 0 18px; display: grid; grid-template-columns: auto 1fr; gap: 6px 12px; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; overflow-wrap: anywhere; }
input[type=password] { width: 100%; padding: 10px 12px; border: 1px solid var(--line); border-radius: 8px; background: var(--card); color: var(--fg); font: inherit; }
input[type=password]:focus { outline: 2px solid var(--accent); outline-offset: 1px; }
.actions { margin-top: 16px; display: grid; grid-template-columns: 1fr 1fr; gap: 10px; }
button { padding: 10px; border-radius: 8px; font: inherit; font-weight: 600; cursor: pointer; }
.primary { border: 0; background: var(--accent); color: #fff; }
.secondary { border: 1px solid var(--line); background: var(--card); color: var(--fg); }
.bad { color: var(--bad); margin: 12px 0 0; font-size: 13px; }
</style>
</head>
<body>
<form method="post" action="/oauth/authorize" autocomplete="on">
<h1>CortexDB</h1>
<dl>
<dt>Client</dt><dd>{{.Params.ClientID}}</dd>
<dt>Redirect</dt><dd>{{.RedirectHost}}</dd>
<dt>Scope</dt><dd>{{.Params.Scope}}</dd>
</dl>
<input type="hidden" name="response_type" value="code">
<input type="hidden" name="client_id" value="{{.Params.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.Params.RedirectURI}}">
<input type="hidden" name="state" value="{{.Params.State}}">
<input type="hidden" name="scope" value="{{.Params.Scope}}">
<input type="hidden" name="code_challenge" value="{{.Params.CodeChallenge}}">
<input type="hidden" name="code_challenge_method" value="{{.Params.CodeChallengeMethod}}">
<input type="hidden" name="resource" value="{{.Params.Resource}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<input name="token" type="password" aria-label="Access token" placeholder="Access token" autocomplete="current-password" required autofocus>
<div class="actions">
<button class="secondary" type="submit" name="decision" value="deny" formnovalidate>Deny</button>
<button class="primary" type="submit" name="decision" value="approve">Authorize</button>
</div>
{{if .Error}}<p class="bad" role="alert">{{.Error}}</p>{{end}}
</form>
</body>
</html>
`))
