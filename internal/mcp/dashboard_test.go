package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/anuradhe/obsidian-headless-syncer/internal/logbuf"
)

func TestObsidianDashboardFlow(t *testing.T) {
	h := newTestOAuthHandler(t)

	// 1. Unauthenticated /obsidian/ renders login form
	req := httptest.NewRequest(http.MethodGet, "/obsidian/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `action="/obsidian/login"`) {
		t.Fatalf("expected login page on /obsidian/, got %d", rec.Code)
	}

	// 2. Unauthenticated API request returns 401
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/files", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /obsidian/api/files, got %d", rec.Code)
	}

	// 3. Login via /obsidian/login sets obs_mcp_session cookie
	loginForm := url.Values{"password": {"super-secret-mcp-token"}}
	req = httptest.NewRequest(http.MethodPost, "/obsidian/login", strings.NewReader(loginForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/obsidian/" {
		t.Fatalf("expected 302 to /obsidian/, got %d (%s)", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie")
	}
	sess := cookies[0]

	// 4. Authenticated /obsidian/ renders Vault Board
	req = httptest.NewRequest(http.MethodGet, "/obsidian/", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Obsidian Vault Board") {
		t.Fatalf("expected dashboard HTML, got %d", rec.Code)
	}
	for _, needle := range []string{"buildFolderTree", "expandAllFolders", "collapseAllFolders", "tree-children", "showContextMenu", "setSortMode", "imageViewer", "isImagePath"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("expected dashboard HTML to contain %q", needle)
		}
	}

	// 5. Create note via POST /obsidian/api/note
	createBody := `{"path":"notes/hello.md","content":"# Hello\n\nWorld"}`
	req = httptest.NewRequest(http.MethodPost, "/obsidian/api/note", strings.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create note failed: %d %s", rec.Code, rec.Body.String())
	}
	var saveResp struct {
		OK          bool   `json:"ok"`
		Path        string `json:"path"`
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &saveResp); err != nil || !saveResp.OK || saveResp.ContentHash == "" {
		t.Fatalf("unexpected saveResp: %s", rec.Body.String())
	}

	// 6. List files via GET /obsidian/api/files
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/files", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "notes/hello.md") {
		t.Fatalf("expected notes/hello.md in files list, got %d %s", rec.Code, rec.Body.String())
	}

	// 7. Read note via GET /obsidian/api/note
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/note?path=notes/hello.md", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# Hello") {
		t.Fatalf("expected note content, got %d %s", rec.Code, rec.Body.String())
	}

	// 7b. Raw asset endpoint /obsidian/api/raw requires auth and serves file bytes
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/raw?path=notes/hello.md", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /obsidian/api/raw, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/raw?path=notes/hello.md", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# Hello") {
		t.Fatalf("expected raw file content, got %d %s", rec.Code, rec.Body.String())
	}

	// 8. Stale expected_hash returns 409 Conflict
	conflictBody := `{"path":"notes/hello.md","content":"overwrite","expected_hash":"wrong-hash"}`
	req = httptest.NewRequest(http.MethodPost, "/obsidian/api/note", strings.NewReader(conflictBody))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", rec.Code)
	}

	// 9. Update with matching expected_hash succeeds
	updateBody, _ := json.Marshal(map[string]string{
		"path":          "notes/hello.md",
		"content":       "# Updated",
		"expected_hash": saveResp.ContentHash,
	})
	req = httptest.NewRequest(http.MethodPost, "/obsidian/api/note", bytes.NewReader(updateBody))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on update, got %d %s", rec.Code, rec.Body.String())
	}

	// 10. Status & Logs endpoints
	_, _ = logbuf.Default().Write([]byte("time=2026-12-03 level=INFO msg=\"test log line\"\n"))
	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/logs?limit=10", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "test log line") {
		t.Fatalf("expected test log line, got %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/obsidian/api/status", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active_files":1`) {
		t.Fatalf("expected active_files:1 in status, got %d %s", rec.Code, rec.Body.String())
	}

	// 11. Token creation & revocation via /obsidian/api/tokens
	req = httptest.NewRequest(http.MethodPost, "/obsidian/api/tokens", strings.NewReader(`{"name":"board-test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "obs_mcp_") {
		t.Fatalf("expected created token, got %d %s", rec.Code, rec.Body.String())
	}

	// 12. Delete note
	req = httptest.NewRequest(http.MethodDelete, "/obsidian/api/note?path=notes/hello.md", nil)
	req.AddCookie(sess)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete, got %d %s", rec.Code, rec.Body.String())
	}

	// 13. HTTPS X-Forwarded-Proto sets Secure cookie, and dashboard HTML avoids inline onclick wikilink XSS
	req = httptest.NewRequest(http.MethodPost, "/obsidian/login", strings.NewReader(loginForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 on HTTPS login, got %d", rec.Code)
	}
	httpsCookies := rec.Result().Cookies()
	if len(httpsCookies) == 0 || !httpsCookies[0].Secure {
		t.Fatalf("expected Secure flag on session cookie over HTTPS")
	}
	if strings.Contains(dashboardAppHTML, `onclick="openWikilink`) {
		t.Fatalf("dashboard HTML must not use inline onclick for wikilinks")
	}
}
