package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newTestHTTPMCP(t *testing.T, mutCfg func(*httpMCPConfig)) (*httptest.Server, httpMCPConfig, *cortexdb.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "brain.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	srv := newLocalHTTPMCPServer(db)
	tools, err := parseToolSelection("core")
	if err != nil {
		t.Fatalf("parse tools: %v", err)
	}
	limitTools(srv, tools)

	cfg := httpMCPConfig{
		ListenAddr:        "127.0.0.1:0",
		PublicURL:         "https://cortexdb.example.test",
		Token:             "master-passphrase-for-tests-1234567890",
		OAuthClientID:     "gemini-client-1",
		OAuthClientSecret: "gemini-secret-abcdef123456",
		OAuthRedirectURIs: []string{"https://vertexaisearch.cloud.google.com/*", "https://oauth-redirect.googleusercontent.com/*"},
		AllowDCR:          false,
		AllowStaticToken:  true,
		StateDir:          t.TempDir(),
		Tools:             tools,
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}

	handler, err := buildHTTPMCPHandler(srv, cfg)
	if err != nil {
		t.Fatalf("buildHTTPMCPHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, cfg, db
}

func doHostReq(t *testing.T, client *http.Client, method, rawURL, host string, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if host != "" {
		req.Host = host
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	return resp
}

var csrfInputRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func completeOAuthFlow(t *testing.T, ts *httptest.Server, host, clientID, clientSecret, redirectURI, passphrase, verifier string, useBasic bool) (accessToken, refreshToken string) {
	t.Helper()
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st-xyz-123"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://" + host + "/mcp"},
	}
	resp := doHostReq(t, noRedirect, http.MethodGet, ts.URL+"/oauth/authorize?"+q.Encode(), host, "", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /oauth/authorize status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	rawHTML := make([]byte, 16384)
	n, _ := resp.Body.Read(rawHTML)
	m := csrfInputRe.FindSubmatch(rawHTML[:n])
	if len(m) != 2 {
		t.Fatalf("consent HTML missing csrf token")
	}
	csrf := string(m[1])
	var csrfCookie string
	for _, c := range resp.Cookies() {
		if c.Name == oauthCSRFCookie {
			csrfCookie = c.Value
			if !c.HttpOnly || !c.Secure {
				t.Fatalf("csrf cookie must be HttpOnly and Secure over HTTPS: %+v", c)
			}
		}
	}
	if csrfCookie == "" || csrfCookie != csrf {
		t.Fatalf("csrf cookie mismatch: cookie=%q field=%q", csrfCookie, csrf)
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st-xyz-123"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://" + host + "/mcp"},
		"csrf":                  {csrf},
		"token":                 {passphrase},
		"decision":              {"approve"},
	}
	postResp := doHostReq(t, noRedirect, http.MethodPost, ts.URL+"/oauth/authorize", host, form.Encode(), map[string]string{
		"Content-Type":      "application/x-www-form-urlencoded",
		"Cookie":            oauthCSRFCookie + "=" + csrfCookie,
		"X-Forwarded-Proto": "https",
	})
	defer postResp.Body.Close()
	if postResp.StatusCode != http.StatusFound {
		t.Fatalf("POST /oauth/authorize status = %d, want 302", postResp.StatusCode)
	}
	loc, err := url.Parse(postResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect Location: %v", err)
	}
	if loc.Query().Get("state") != "st-xyz-123" {
		t.Fatalf("redirect state = %q, want st-xyz-123", loc.Query().Get("state"))
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("redirect missing authorization code")
	}

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {"https://" + host + "/mcp"},
	}
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if useBasic {
		cred := base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(clientID) + ":" + url.QueryEscape(clientSecret)))
		headers["Authorization"] = "Basic " + cred
	} else {
		tokForm.Set("client_id", clientID)
		tokForm.Set("client_secret", clientSecret)
	}
	tokResp := doHostReq(t, noRedirect, http.MethodPost, ts.URL+"/oauth/token", host, tokForm.Encode(), headers)
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /oauth/token status = %d, want 200", tokResp.StatusCode)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&out); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if out.TokenType != "Bearer" || out.AccessToken == "" || out.RefreshToken == "" || out.ExpiresIn <= 0 {
		t.Fatalf("unexpected token response: %+v", out)
	}
	return out.AccessToken, out.RefreshToken
}

func TestHTTPMCP_FullOAuthAndStreamableMCP(t *testing.T) {
	ts, cfg, _ := newTestHTTPMCP(t, nil)
	host := "cortexdb.example.test"
	redirectURI := "https://vertexaisearch.cloud.google.com/oauth-redirect"
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMN"

	// 1. Unauthenticated /mcp returns 401 with RFC 9728 WWW-Authenticate header.
	resp := doHostReq(t, http.DefaultClient, http.MethodPost, ts.URL+"/mcp", host, `{}`, map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json, text/event-stream",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp = %d, want 401", resp.StatusCode)
	}
	if www := resp.Header.Get("WWW-Authenticate"); !strings.Contains(www, `resource_metadata="https://cortexdb.example.test/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("unexpected WWW-Authenticate: %q", www)
	}

	// 2. Protected resource metadata & auth server metadata match exact MCP resource URL.
	for _, metaPath := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		r := doHostReq(t, http.DefaultClient, http.MethodGet, ts.URL+metaPath, host, "", nil)
		var prm map[string]any
		_ = json.NewDecoder(r.Body).Decode(&prm)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || prm["resource"] != "https://cortexdb.example.test/mcp" {
			t.Fatalf("%s returned status=%d body=%v", metaPath, r.StatusCode, prm)
		}
	}
	asResp := doHostReq(t, http.DefaultClient, http.MethodGet, ts.URL+"/.well-known/oauth-authorization-server", host, "", nil)
	var asMeta map[string]any
	_ = json.NewDecoder(asResp.Body).Decode(&asMeta)
	asResp.Body.Close()
	if asResp.StatusCode != http.StatusOK || asMeta["issuer"] != cfg.PublicURL {
		t.Fatalf("auth server metadata status=%d body=%v", asResp.StatusCode, asMeta)
	}
	if _, hasReg := asMeta["registration_endpoint"]; hasReg {
		t.Fatalf("DCR disabled by default for pre-registered client, but registration_endpoint was advertised")
	}

	// 3. Complete OAuth 2.1 Authorization Code + PKCE S256 flow.
	accessToken, refreshToken := completeOAuthFlow(t, ts, host, cfg.OAuthClientID, cfg.OAuthClientSecret, redirectURI, cfg.Token, verifier, true)

	// 4. Connect with the official MCP Streamable HTTP client using the issued OAuth token.
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.Host = host
			cloned.Header.Set("Authorization", "Bearer "+accessToken)
			return http.DefaultTransport.RoundTrip(cloned)
		}),
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-gemini", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("MCP streamable connect: %v", err)
	}
	defer session.Close()

	// 5. Verify core tools are listed and NO local-filesystem tools are exposed!
	listed, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := map[string]bool{}
	for _, tl := range listed.Tools {
		names[tl.Name] = true
	}
	for _, mustHave := range []string{"knowledge_memory_recall", "memory_save", "find_tools", "call_read_tool", "call_write_tool"} {
		if !names[mustHave] {
			t.Fatalf("missing expected core tool %q", mustHave)
		}
	}
	for _, forbidden := range []string{"render_graph_html", "serve_graph_3d", "codex_activity", "import_agent_memory"} {
		if names[forbidden] {
			t.Fatalf("local-only tool %q must NOT be exposed over HTTP MCP", forbidden)
		}
	}

	// 6. Save & recall a memory over Streamable HTTP MCP, and test concurrent requests under -race.
	saveRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "memory_save",
		Arguments: map[string]any{
			"memory_id": "gemini-test-1",
			"content":   "Gemini connected to CortexDB via OAuth 2.1.",
		},
	})
	if err != nil || saveRes.IsError {
		t.Fatalf("memory_save failed: err=%v res=%+v", err, saveRes)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "memory_get",
				Arguments: map[string]any{"memory_id": "gemini-test-1"},
			})
			if err != nil || res.IsError {
				t.Errorf("concurrent memory_get failed: err=%v res=%+v", err, res)
			}
		}()
	}
	wg.Wait()

	// 7. Refresh token rotation + replay detection revokes entire token family.
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {cfg.OAuthClientID},
		"client_secret": {cfg.OAuthClientSecret},
	}
	r1 := doHostReq(t, http.DefaultClient, http.MethodPost, ts.URL+"/oauth/token", host, refreshForm.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	var rot struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r1.Body).Decode(&rot)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK || rot.RefreshToken == "" || rot.RefreshToken == refreshToken {
		t.Fatalf("refresh rotation failed: status=%d rot=%+v", r1.StatusCode, rot)
	}

	// Replaying the old refresh token MUST fail AND revoke the newly rotated token too.
	replay := doHostReq(t, http.DefaultClient, http.MethodPost, ts.URL+"/oauth/token", host, refreshForm.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	replay.Body.Close()
	if replay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed refresh token status = %d, want 400", replay.StatusCode)
	}
	// Newly rotated token in the same family must now be revoked too.
	afterReplayForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rot.RefreshToken},
		"client_id":     {cfg.OAuthClientID},
		"client_secret": {cfg.OAuthClientSecret},
	}
	revokedResp := doHostReq(t, http.DefaultClient, http.MethodPost, ts.URL+"/oauth/token", host, afterReplayForm.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("family token after replay status = %d, want 400 (revoked)", revokedResp.StatusCode)
	}
}

func TestHTTPMCP_SecurityHardening(t *testing.T) {
	ts, cfg, _ := newTestHTTPMCP(t, nil)
	host := "cortexdb.example.test"
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. DNS rebinding / invalid Host header blocked with 403.
	badHost := doHostReq(t, http.DefaultClient, http.MethodGet, ts.URL+"/.well-known/oauth-authorization-server", "evil.attacker.com", "", nil)
	badHost.Body.Close()
	if badHost.StatusCode != http.StatusForbidden {
		t.Fatalf("invalid Host status = %d, want 403", badHost.StatusCode)
	}
	// Local loopback health probe still allowed on /healthz.
	hz := doHostReq(t, http.DefaultClient, http.MethodGet, ts.URL+"/healthz", "127.0.0.1:43825", "", nil)
	hz.Body.Close()
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("loopback /healthz status = %d, want 200", hz.StatusCode)
	}

	// 2. Open redirect & non-allowlisted redirect_uri MUST return 400 without redirecting.
	if !matchRedirectPattern("https://*.google.com/*", "https://gemini.google.com/oauth/callback") {
		t.Fatalf("expected subdomain wildcard to match gemini.google.com")
	}
	if matchRedirectPattern("https://*.google.com/*", "https://evilgoogle.com/oauth/callback") {
		t.Fatalf("subdomain wildcard must not match lookalike suffix evilgoogle.com")
	}
	if matchRedirectPattern("https://*.google.com/*", "http://gemini.google.com/oauth/callback") {
		t.Fatalf("subdomain wildcard must enforce scheme")
	}
	for _, badURI := range []string{
		"https://evil.example.com/steal",
		"javascript:alert(1)",
		"http://vertexaisearch.cloud.google.com/oauth-redirect",
	} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {cfg.OAuthClientID},
			"redirect_uri":          {badURI},
			"code_challenge":        {pkceS256("abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMN")},
			"code_challenge_method": {"S256"},
		}
		r := doHostReq(t, noRedirect, http.MethodGet, ts.URL+"/oauth/authorize?"+q.Encode(), host, "", nil)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad redirect_uri %q status = %d, want 400", badURI, r.StatusCode)
		}
	}

	// 3. PKCE plain method rejected.
	plainQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {cfg.OAuthClientID},
		"redirect_uri":          {"https://vertexaisearch.cloud.google.com/oauth-redirect"},
		"code_challenge":        {"some-plain-challenge"},
		"code_challenge_method": {"plain"},
	}
	plainR := doHostReq(t, noRedirect, http.MethodGet, ts.URL+"/oauth/authorize?"+plainQ.Encode(), host, "", nil)
	plainR.Body.Close()
	if plainR.StatusCode != http.StatusBadRequest {
		t.Fatalf("PKCE plain status = %d, want 400", plainR.StatusCode)
	}

	// 4. Missing CSRF token rejected with 403.
	redirectURI := "https://vertexaisearch.cloud.google.com/oauth-redirect"
	verifier := "0123456789abcdefghijklmnopqrstuvwxyz-ABCDEFGHIJKLMN"
	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {cfg.OAuthClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"csrf":                  {"forged"},
		"token":                 {cfg.Token},
		"decision":              {"approve"},
	}
	noCSRF := doHostReq(t, noRedirect, http.MethodPost, ts.URL+"/oauth/authorize", host, form.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	noCSRF.Body.Close()
	if noCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF cookie status = %d, want 403", noCSRF.StatusCode)
	}

	// 5. Wrong passphrase triggers rate limit (429) after oauthMaxFailsPerWindow attempts,
	// even if attacker tries to spoof the leftmost X-Forwarded-For value.
	getQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {cfg.OAuthClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
	}
	for i := 0; i < oauthMaxFailsPerWindow+1; i++ {
		gr := doHostReq(t, noRedirect, http.MethodGet, ts.URL+"/oauth/authorize?"+getQ.Encode(), host, "", map[string]string{
			"X-Forwarded-For": "1.2.3." + string(rune('1'+i)) + ", 198.51.100.99",
		})
		var cval string
		for _, c := range gr.Cookies() {
			if c.Name == oauthCSRFCookie {
				cval = c.Value
			}
		}
		gr.Body.Close()
		badForm := url.Values{
			"response_type":         {"code"},
			"client_id":             {cfg.OAuthClientID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {pkceS256(verifier)},
			"code_challenge_method": {"S256"},
			"csrf":                  {cval},
			"token":                 {"wrong-password"},
			"decision":              {"approve"},
		}
		pr := doHostReq(t, noRedirect, http.MethodPost, ts.URL+"/oauth/authorize", host, badForm.Encode(), map[string]string{
			"Content-Type":    "application/x-www-form-urlencoded",
			"Cookie":          oauthCSRFCookie + "=" + cval,
			"X-Forwarded-For": "1.2.3." + string(rune('1'+i)) + ", 198.51.100.99",
		})
		pr.Body.Close()
		if i < oauthMaxFailsPerWindow && pr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i, pr.StatusCode)
		}
		if i == oauthMaxFailsPerWindow && pr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attempt %d after limit status = %d, want 429", i, pr.StatusCode)
		}
	}

	// 6. Exposure check refuses non-loopback without auth.
	if err := checkMCPHTTPExposure(httpMCPConfig{ListenAddr: "0.0.0.0:43825"}); err == nil {
		t.Fatalf("expected non-loopback without auth to be refused")
	}
	if err := checkMCPHTTPExposure(httpMCPConfig{ListenAddr: "127.0.0.1:43825"}); err != nil {
		t.Fatalf("loopback without auth should be allowed: %v", err)
	}
}

func TestHTTPMCP_SecretRotationInvalidatesTokens(t *testing.T) {
	stateDir := t.TempDir()
	host := "cortexdb.example.test"
	redirectURI := "https://vertexaisearch.cloud.google.com/oauth-redirect"
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMN"

	ts1, cfg1, _ := newTestHTTPMCP(t, func(c *httpMCPConfig) { c.StateDir = stateDir })
	at, rt := completeOAuthFlow(t, ts1, host, cfg1.OAuthClientID, cfg1.OAuthClientSecret, redirectURI, cfg1.Token, verifier, false)

	// Confirm state file is 0600 and does NOT contain the plaintext refresh token.
	stateFile := filepath.Join(stateDir, "oauth_state.json")
	info, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file perm = %o, want 0600", perm)
	}
	raw, _ := os.ReadFile(stateFile)
	if strings.Contains(string(raw), rt) {
		t.Fatalf("plaintext refresh token must never be written to disk")
	}

	// Restart with a rotated master token: both old access token AND old refresh token MUST fail.
	ts2, cfg2, _ := newTestHTTPMCP(t, func(c *httpMCPConfig) {
		c.StateDir = stateDir
		c.Token = "rotated-new-master-token-9876543210"
	})
	resp := doHostReq(t, http.DefaultClient, http.MethodPost, ts2.URL+"/mcp", host, `{}`, map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "application/json, text/event-stream",
		"Authorization": "Bearer " + at,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old access token after rotation status = %d, want 401", resp.StatusCode)
	}
	rf := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
		"client_id":     {cfg2.OAuthClientID},
		"client_secret": {cfg2.OAuthClientSecret},
	}
	r2 := doHostReq(t, http.DefaultClient, http.MethodPost, ts2.URL+"/oauth/token", host, rf.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	r2.Body.Close()
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("old refresh token after rotation status = %d, want 400", r2.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
