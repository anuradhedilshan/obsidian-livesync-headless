package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/sync"
)

func newTestOAuthHandler(t *testing.T) http.Handler {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.VaultDir = filepath.Join(tmp, "vault")
	cfg.DBPath = filepath.Join(tmp, "metadata.db")
	cfg.MCP.AuthToken = "super-secret-mcp-token"
	cfg.MCP.OAuthEnabled = true

	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	idx := memindex.New()
	eng, err := sync.NewEngine(context.Background(), cfg, db, idx, nil)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}
	return NewServer(eng, db, idx).HTTPHandler()
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestOAuth21PKCEFlow(t *testing.T) {
	h := newTestOAuthHandler(t)

	// 1. Unauthenticated /mcp returns 401 with resource_metadata WWW-Authenticate
	req := httptest.NewRequest(http.MethodPost, "http://mcp.local/mcp", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	wwwAuth := rec.Header().Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, `resource_metadata="http://mcp.local/.well-known/oauth-protected-resource"`) {
		t.Fatalf("unexpected WWW-Authenticate header: %q", wwwAuth)
	}

	// 2. Protected resource metadata
	req = httptest.NewRequest(http.MethodGet, "http://mcp.local/.well-known/oauth-protected-resource", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("protected-resource status = %d", rec.Code)
	}
	var prm map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &prm); err != nil {
		t.Fatalf("decode prm: %v", err)
	}
	if prm["resource"] != "http://mcp.local/mcp" {
		t.Fatalf("unexpected resource: %v", prm["resource"])
	}

	// 3. Authorization server metadata
	req = httptest.NewRequest(http.MethodGet, "http://mcp.local/.well-known/oauth-authorization-server", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth-server status = %d", rec.Code)
	}
	var asm map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &asm); err != nil {
		t.Fatalf("decode asm: %v", err)
	}
	if asm["token_endpoint"] != "http://mcp.local/oauth/token" {
		t.Fatalf("unexpected token_endpoint: %v", asm["token_endpoint"])
	}

	// 4. Dynamic client registration
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/register", strings.NewReader(`{"client_name":"test-client","redirect_uris":["http://127.0.0.1:9999/cb"]}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("invalid register response: %s (%v)", rec.Body.String(), err)
	}

	verifier := "test-pkce-verifier-string-1234567890"
	challenge := pkceS256(verifier)

	// 5. Authorize with wrong password -> stays on HTML form, no redirect
	form := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:9999/cb"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"mcp:tools"},
		"password":              {"wrong-pass"},
	}
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Invalid password") {
		t.Fatalf("expected login error page, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Authorize with valid password -> 302 redirect with code & state
	authorizeAndGetCode := func() string {
		form.Set("password", "super-secret-mcp-token")
		req := httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302 redirect, got %d: %s", rec.Code, rec.Body.String())
		}
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse redirect: %v", err)
		}
		if loc.Query().Get("state") != "xyz" {
			t.Fatalf("state mismatch: %q", loc.Query().Get("state"))
		}
		code := loc.Query().Get("code")
		if code == "" {
			t.Fatalf("missing code in redirect %q", loc.String())
		}
		return code
	}

	// 7. Token exchange with wrong PKCE verifier fails
	badCode := authorizeAndGetCode()
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {badCode},
		"redirect_uri":  {"http://127.0.0.1:9999/cb"},
		"code_verifier": {"wrong-verifier"},
	}
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong PKCE verifier, got %d", rec.Code)
	}

	// 8. Token exchange with valid PKCE verifier succeeds
	goodCode := authorizeAndGetCode()
	tokForm.Set("code", goodCode)
	tokForm.Set("code_verifier", verifier)
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid token exchange, got %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token resp: %v", err)
	}
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" || tokResp.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// 9. Use OAuth access_token on /mcp
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected OAuth access_token to pass /mcp auth, got 401")
	}

	// 10. Refresh token flow
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
	}
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/oauth/token", strings.NewReader(refreshForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh token status = %d: %s", rec.Code, rec.Body.String())
	}
	var refResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refResp); err != nil || refResp.AccessToken == "" {
		t.Fatalf("invalid refresh response: %s", rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "http://mcp.local/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+refResp.AccessToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected refreshed access_token to pass /mcp auth, got 401")
	}
}

func TestOAuthWebUIPersonalTokens(t *testing.T) {
	h := newTestOAuthHandler(t)

	// 1. Unauthenticated /oauth/ui shows login page
	req := httptest.NewRequest(http.MethodGet, "/oauth/ui", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="password"`) {
		t.Fatalf("expected login page, got %d", rec.Code)
	}

	// 2. Unauthenticated create_token fails with 401
	createForm := url.Values{"action": {"create_token"}, "name": {"claude"}}
	req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(createForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated create_token, got %d", rec.Code)
	}

	// 3. Login with MCP auth token sets session cookie
	loginForm := url.Values{"action": {"login"}, "password": {"super-secret-mcp-token"}}
	req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(loginForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 on login, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie after login")
	}
	sessCookie := cookies[0]

	// 4. Create personal token using session cookie
	req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(createForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on create_token, got %d", rec.Code)
	}
	body := rec.Body.String()
	tokMatch := regexp.MustCompile(`obs_mcp_[0-9a-f]+`).FindString(body)
	if tokMatch == "" {
		t.Fatalf("expected generated obs_mcp_ token in response body")
	}
	idMatch := regexp.MustCompile(`name="id" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if len(idMatch) < 2 {
		t.Fatalf("expected revoke token id in response body")
	}
	tokenID := idMatch[1]

	// 5. Personal token works on /mcp
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokMatch)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected personal token to pass /mcp auth, got 401")
	}

	// 6. Revoke personal token
	revokeForm := url.Values{"action": {"revoke_token"}, "id": {tokenID}}
	req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(revokeForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on revoke_token, got %d", rec.Code)
	}

	// 7. Revoked personal token is rejected on /mcp
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokMatch)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected revoked personal token to return 401, got %d", rec.Code)
	}
}

func TestOAuthSecurityHardening(t *testing.T) {
	h := newTestOAuthHandler(t)

	// 1. Reject javascript: redirect URI during registration
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"evil","redirect_uris":["javascript:alert(1)"]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for javascript: redirect_uri, got %d", rec.Code)
	}

	// 2. Register legitimate client, then reject unregistered redirect_uri on /oauth/authorize
	req = httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"good","redirect_uris":["http://127.0.0.1:9999/cb"]}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", rec.Code)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &reg)

	req = httptest.NewRequest(http.MethodGet, "/oauth/authorize?client_id="+reg.ClientID+"&redirect_uri=https://evil.example/cb&code_challenge=abc&code_challenge_method=S256", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched redirect_uri, got %d", rec.Code)
	}

	// 3. Reject missing PKCE code_challenge
	req = httptest.NewRequest(http.MethodGet, "/oauth/authorize?client_id="+reg.ClientID+"&redirect_uri=http://127.0.0.1:9999/cb", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when code_challenge is missing, got %d", rec.Code)
	}

	// 4. Rate-limit repeated failed logins from same IP -> 429
	badForm := url.Values{"action": {"login"}, "password": {"wrong"}}
	for i := 0; i < 10; i++ {
		req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(badForm.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "203.0.113.10:12345"
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/ui", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.10:12345"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 10 failed logins, got %d", rec.Code)
	}
}
