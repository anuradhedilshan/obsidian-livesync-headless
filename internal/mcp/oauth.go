package mcp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
)

type oauthClient struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
}

type authCodeEntry struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	ExpiresAt           time.Time
}

type oauthTokenClaims struct {
	Sub  string `json:"sub"`
	Kind string `json:"kind"` // "access" | "refresh"
	Exp  int64  `json:"exp"`
}

type loginFailEntry struct {
	Count        int
	BlockedUntil time.Time
}

type oauthManager struct {
	db        *store.DB
	getConfig func() *config.Config

	mu      sync.Mutex
	clients map[string]oauthClient
	codes   map[string]authCodeEntry
	fails   map[string]loginFailEntry
	randKey []byte
}

func newOAuthManager(db *store.DB, getCfg func() *config.Config) *oauthManager {
	rk := make([]byte, 32)
	_, _ = rand.Read(rk)
	return &oauthManager{
		db:        db,
		getConfig: getCfg,
		clients:   make(map[string]oauthClient),
		codes:     make(map[string]authCodeEntry),
		fails:     make(map[string]loginFailEntry),
		randKey:   rk,
	}
}

func (o *oauthManager) password() string {
	cfg := o.getConfig()
	if cfg.MCP.OAuthPassword != "" {
		return cfg.MCP.OAuthPassword
	}
	return cfg.MCP.AuthToken
}

func (o *oauthManager) signingKey() []byte {
	pw := o.password()
	if pw == "" {
		return o.randKey
	}
	mac := hmac.New(sha256.New, []byte(pw))
	mac.Write([]byte("obsidian-headless-syncer:mcp-oauth-v1"))
	return mac.Sum(nil)
}

func (o *oauthManager) baseURL(r *http.Request) string {
	if iss := strings.TrimRight(o.getConfig().MCP.OAuthIssuer, "/"); iss != "" {
		return iss
	}
	scheme := "http"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		p := strings.ToLower(strings.TrimSpace(strings.Split(proto, ",")[0]))
		if p == "https" || p == "http" {
			scheme = p
		}
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh
	}
	return scheme + "://" + host
}

func (o *oauthManager) checkPassword(input string) bool {
	want := o.password()
	if want == "" {
		return true
	}
	return len(input) == len(want) && subtle.ConstantTimeCompare([]byte(input), []byte(want)) == 1
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

func (o *oauthManager) checkPasswordWithRateLimit(r *http.Request, input string) (ok bool, blocked bool) {
	ip := clientIP(r)
	now := time.Now()

	o.mu.Lock()
	entry := o.fails[ip]
	if now.Before(entry.BlockedUntil) {
		o.mu.Unlock()
		return false, true
	}
	o.mu.Unlock()

	if o.checkPassword(input) {
		o.mu.Lock()
		delete(o.fails, ip)
		o.mu.Unlock()
		return true, false
	}

	o.mu.Lock()
	entry.Count++
	if entry.Count >= 10 {
		entry.BlockedUntil = now.Add(60 * time.Second)
		entry.Count = 0
	}
	o.fails[ip] = entry
	o.mu.Unlock()
	return false, false
}

func isSafeRedirectURI(rawURI string) bool {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "javascript", "data", "vbscript", "file":
		return false
	case "http", "https":
		return u.Host != ""
	default:
		return true
	}
}

func (o *oauthManager) validateRedirectURI(clientID, rawURI string) error {
	if rawURI == "" || !isSafeRedirectURI(rawURI) {
		return errors.New("invalid redirect_uri")
	}
	if clientID == "" {
		return nil
	}
	o.mu.Lock()
	c, exists := o.clients[clientID]
	o.mu.Unlock()
	if exists {
		for _, allowed := range c.RedirectURIs {
			if allowed == rawURI {
				return nil
			}
		}
		return errors.New("redirect_uri does not match registered client")
	}
	return nil
}

func (o *oauthManager) signToken(sub, kind string, ttl time.Duration) (string, error) {
	claims := oauthTokenClaims{
		Sub:  sub,
		Kind: kind,
		Exp:  time.Now().Add(ttl).Unix(),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, o.signingKey())
	mac.Write([]byte(enc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return enc + "." + sig, nil
}

func (o *oauthManager) verifySignedToken(tok, expectedKind string) (*oauthTokenClaims, bool) {
	parts := strings.SplitN(tok, ".", 2)
	if len(parts) != 2 {
		return nil, false
	}
	mac := hmac.New(sha256.New, o.signingKey())
	mac.Write([]byte(parts[0]))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if len(parts[1]) != len(wantSig) || subtle.ConstantTimeCompare([]byte(parts[1]), []byte(wantSig)) != 1 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var claims oauthTokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if claims.Kind != expectedKind || time.Now().Unix() > claims.Exp {
		return nil, false
	}
	return &claims, true
}

// validateBearer checks static AuthToken, signed OAuth JWT, or SQLite-stored personal MCP tokens.
func (o *oauthManager) validateBearer(tok string) bool {
	if tok == "" {
		return false
	}
	if static := o.getConfig().MCP.AuthToken; static != "" {
		if len(tok) == len(static) && subtle.ConstantTimeCompare([]byte(tok), []byte(static)) == 1 {
			return true
		}
	}
	if _, ok := o.verifySignedToken(tok, "access"); ok {
		return true
	}
	if o.db != nil && strings.HasPrefix(tok, "obs_mcp_") {
		sum := sha256.Sum256([]byte(tok))
		h := hex.EncodeToString(sum[:])
		var revoked int
		err := o.db.SQL().QueryRow(`SELECT revoked FROM mcp_tokens WHERE token_hash = ?`, h).Scan(&revoked)
		if err == nil && revoked == 0 {
			return true
		}
	}
	return false
}

func (o *oauthManager) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", o.handleProtectedResource)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", o.handleProtectedResource)
	mux.HandleFunc("/.well-known/oauth-authorization-server", o.handleAuthServerMetadata)
	mux.HandleFunc("/oauth/register", o.handleRegister)
	mux.HandleFunc("/oauth/authorize", o.handleAuthorize)
	mux.HandleFunc("/oauth/token", o.handleToken)
	mux.HandleFunc("/oauth/ui", o.handleUI)
	mux.HandleFunc("/auth", o.handleUI)
}

func (o *oauthManager) handleProtectedResource(w http.ResponseWriter, r *http.Request) {
	base := o.baseURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"mcp:tools", "mcp:resources"},
	})
}

func (o *oauthManager) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	base := o.baseURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post"},
		"code_challenge_methods_supported":      []string{"S256"},
		"scopes_supported":                      []string{"mcp:tools", "mcp:resources"},
	})
}

func (o *oauthManager) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
		return
	}
	for _, ru := range req.RedirectURIs {
		if !isSafeRedirectURI(ru) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
			return
		}
	}
	cid := "mcp_" + randomHex(12)
	c := oauthClient{
		ClientID:     cid,
		ClientName:   req.ClientName,
		RedirectURIs: req.RedirectURIs,
	}
	o.mu.Lock()
	if len(o.clients) >= 1000 {
		o.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_clients"})
		return
	}
	o.clients[cid] = c
	o.mu.Unlock()

	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  cid,
		"client_name":                c.ClientName,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

func (o *oauthManager) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		q = r.Form
	}
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	codeChallenge := q.Get("code_challenge")
	challengeMethod := q.Get("code_challenge_method")
	scope := q.Get("scope")

	if err := o.validateRedirectURI(clientID, redirectURI); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if codeChallenge == "" || challengeMethod != "S256" {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}

	errMsg := ""
	if r.Method == http.MethodPost {
		pw := r.FormValue("password")
		ok, blocked := o.checkPasswordWithRateLimit(r, pw)
		if blocked {
			w.WriteHeader(http.StatusTooManyRequests)
			errMsg = "Too many failed attempts. Try again in 60 seconds."
		} else if !ok {
			errMsg = "Invalid password. Use your MCP auth token / password."
		} else {
			code := randomHex(24)
			now := time.Now()
			o.mu.Lock()
			for k, v := range o.codes {
				if now.After(v.ExpiresAt) {
					delete(o.codes, k)
				}
			}
			o.codes[code] = authCodeEntry{
				ClientID:            clientID,
				RedirectURI:         redirectURI,
				CodeChallenge:       codeChallenge,
				CodeChallengeMethod: "S256",
				Scope:               scope,
				ExpiresAt:           now.Add(5 * time.Minute),
			}
			o.mu.Unlock()

			u, err := url.Parse(redirectURI)
			if err != nil {
				http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
				return
			}
			uq := u.Query()
			uq.Set("code", code)
			if state != "" {
				uq.Set("state", state)
			}
			u.RawQuery = uq.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, authorizePageHTML,
		html.EscapeString(clientID),
		html.EscapeString(redirectURI),
		html.EscapeString(state),
		html.EscapeString(codeChallenge),
		html.EscapeString(challengeMethod),
		html.EscapeString(scope),
		renderErrorBanner(errMsg),
	)
}

func (o *oauthManager) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = r.ParseForm()
	grantType := r.FormValue("grant_type")

	switch grantType {
	case "authorization_code":
		code := r.FormValue("code")
		redirectURI := r.FormValue("redirect_uri")
		verifier := r.FormValue("code_verifier")

		o.mu.Lock()
		entry, ok := o.codes[code]
		if ok {
			delete(o.codes, code)
		}
		o.mu.Unlock()

		if !ok || time.Now().After(entry.ExpiresAt) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if entry.RedirectURI != "" && redirectURI != "" && entry.RedirectURI != redirectURI {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if entry.CodeChallenge != "" {
			sum := sha256.Sum256([]byte(verifier))
			got := base64.RawURLEncoding.EncodeToString(sum[:])
			if subtle.ConstantTimeCompare([]byte(got), []byte(entry.CodeChallenge)) != 1 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "PKCE verification failed"})
				return
			}
		}

		access, _ := o.signToken(entry.ClientID, "access", 24*time.Hour)
		refresh, _ := o.signToken(entry.ClientID, "refresh", 30*24*time.Hour)
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  access,
			"token_type":    "Bearer",
			"expires_in":    86400,
			"refresh_token": refresh,
			"scope":         entry.Scope,
		})

	case "refresh_token":
		rt := r.FormValue("refresh_token")
		claims, ok := o.verifySignedToken(rt, "refresh")
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		access, _ := o.signToken(claims.Sub, "access", 24*time.Hour)
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  access,
			"token_type":    "Bearer",
			"expires_in":    86400,
			"refresh_token": rt,
		})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (o *oauthManager) handleUI(w http.ResponseWriter, r *http.Request) {
	const cookieName = "obs_mcp_session"
	isAuthed := func() bool {
		if o.password() == "" {
			return true
		}
		c, err := r.Cookie(cookieName)
		if err != nil {
			return false
		}
		_, ok := o.verifySignedToken(c.Value, "session")
		return ok
	}

	errMsg := ""
	createdToken := ""

	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		action := r.FormValue("action")
		switch action {
		case "login":
			ok, blocked := o.checkPasswordWithRateLimit(r, r.FormValue("password"))
			if blocked {
				w.WriteHeader(http.StatusTooManyRequests)
				errMsg = "Too many failed attempts. Try again in 60 seconds."
			} else if ok {
				sess, _ := o.signToken("admin", "session", 12*time.Hour)
				http.SetCookie(w, &http.Cookie{
					Name:     cookieName,
					Value:    sess,
					Path:     "/",
					HttpOnly: true,
					Secure:   isHTTPS(r),
					SameSite: http.SameSiteLaxMode,
				})
				http.Redirect(w, r, r.URL.Path, http.StatusFound)
				return
			} else {
				errMsg = "Invalid password."
			}
		case "logout":
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return
		case "create_token":
			if !isAuthed() {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			name := strings.TrimSpace(r.FormValue("name"))
			if name == "" {
				name = "mcp-client"
			}
			tok, err := o.createPersonalToken(name)
			if err != nil {
				errMsg = err.Error()
			} else {
				createdToken = tok
			}
		case "revoke_token":
			if !isAuthed() {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = o.revokePersonalToken(r.FormValue("id"))
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !isAuthed() {
		fmt.Fprintf(w, uiLoginHTML, renderErrorBanner(errMsg))
		return
	}

	tokens, _ := o.listPersonalTokens()
	var rows strings.Builder
	for _, t := range tokens {
		status := `<span class="badge ok">Active</span>`
		actionBtn := fmt.Sprintf(`<form method="POST" style="display:inline"><input type="hidden" name="action" value="revoke_token"><input type="hidden" name="id" value="%s"><button class="btn-danger" type="submit">Revoke</button></form>`, html.EscapeString(t.ID))
		if t.Revoked {
			status = `<span class="badge rev">Revoked</span>`
			actionBtn = "-"
		}
		rows.WriteString(fmt.Sprintf(`<tr><td>%s</td><td><code>%s...</code></td><td>%s</td><td>%s</td><td>%s</td></tr>`,
			html.EscapeString(t.Name),
			html.EscapeString(t.Prefix),
			time.UnixMilli(t.CreatedAt).UTC().Format("2006-01-02 15:04"),
			status,
			actionBtn,
		))
	}

	newBanner := ""
	if createdToken != "" {
		base := o.baseURL(r)
		newBanner = fmt.Sprintf(`<div class="banner-ok"><strong>New MCP Auth Token Created</strong> (copy now — shown once):<pre>%s</pre><small>MCP URL: <code>%s/mcp</code> | Header: <code>Authorization: Bearer %s</code></small></div>`,
			html.EscapeString(createdToken), html.EscapeString(base), html.EscapeString(createdToken))
	}

	fmt.Fprintf(w, uiDashboardHTML,
		renderErrorBanner(errMsg),
		newBanner,
		html.EscapeString(o.baseURL(r)),
		rows.String(),
	)
}

type personalToken struct {
	ID        string
	Name      string
	Prefix    string
	CreatedAt int64
	Revoked   bool
}

func (o *oauthManager) createPersonalToken(name string) (string, error) {
	if o.db == nil {
		return "", errors.New("database not initialized")
	}
	tok := "obs_mcp_" + randomHex(20)
	sum := sha256.Sum256([]byte(tok))
	hash := hex.EncodeToString(sum[:])
	id := randomHex(8)
	now := time.Now().UnixMilli()
	_, err := o.db.SQL().Exec(
		`INSERT INTO mcp_tokens(id, name, token_hash, token_prefix, created_at, revoked) VALUES(?, ?, ?, ?, ?, 0)`,
		id, name, hash, tok[:14], now,
	)
	if err != nil {
		return "", err
	}
	return tok, nil
}

func (o *oauthManager) revokePersonalToken(id string) error {
	if o.db == nil || id == "" {
		return nil
	}
	_, err := o.db.SQL().Exec(`UPDATE mcp_tokens SET revoked = 1 WHERE id = ?`, id)
	return err
}

func (o *oauthManager) listPersonalTokens() ([]personalToken, error) {
	if o.db == nil {
		return nil, nil
	}
	rows, err := o.db.SQL().Query(`SELECT id, name, token_prefix, created_at, revoked FROM mcp_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []personalToken
	for rows.Next() {
		var t personalToken
		var rev int
		if rows.Scan(&t.ID, &t.Name, &t.Prefix, &t.CreatedAt, &rev) == nil {
			t.Revoked = rev != 0
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func renderErrorBanner(msg string) string {
	if msg == "" {
		return ""
	}
	return `<div class="err">` + html.EscapeString(msg) + `</div>`
}

const baseCSS = `<style>
body{font-family:system-ui,-apple-system,sans-serif;background:#0f172a;color:#e2e8f0;margin:0;padding:2rem;display:flex;justify-content:center}
.card{background:#1e293b;border:1px solid #334155;border-radius:12px;padding:1.75rem;max-width:680px;width:100%%;box-shadow:0 10px 30px rgba(0,0,0,.4)}
h1{margin-top:0;font-size:1.35rem;color:#f8fafc}
label{display:block;margin:.75rem 0 .25rem;font-size:.9rem;color:#94a3b8}
input[type=password],input[type=text]{width:100%%;box-sizing:border-box;padding:.65rem .8rem;border-radius:8px;border:1px solid #475569;background:#0f172a;color:#f8fafc;font-size:.95rem}
button{margin-top:1rem;padding:.65rem 1.2rem;border:0;border-radius:8px;background:#6366f1;color:#fff;font-weight:600;cursor:pointer}
button:hover{background:#4f46e5}
.btn-danger{margin:0;padding:.3rem .65rem;background:#dc2626;font-size:.8rem}
.err{background:#7f1d1d;border:1px solid #ef4444;color:#fecaca;padding:.75rem;border-radius:8px;margin-bottom:1rem}
.banner-ok{background:#064e3b;border:1px solid #10b981;color:#d1fae5;padding:.9rem;border-radius:8px;margin:1rem 0}
pre{background:#0f172a;padding:.65rem;border-radius:6px;overflow-x:auto;color:#38bdf8}
table{width:100%%;border-collapse:collapse;margin-top:1rem;font-size:.9rem}
th,td{text-align:left;padding:.55rem;border-bottom:1px solid #334155}
.badge{padding:.15rem .5rem;border-radius:999px;font-size:.75rem}
.badge.ok{background:#065f46;color:#a7f3d0}
.badge.rev{background:#475569;color:#cbd5e1}
.row{display:flex;gap:.5rem;align-items:center}
.row input{flex:1}
.row button{margin-top:0}
</style>`

const authorizePageHTML = `<!doctype html><html><head><meta charset="utf-8"><title>Authorize MCP Client</title>` + baseCSS + `</head><body><div class="card">
<h1>Authorize Obsidian MCP Access</h1>
<p>An MCP client is requesting access to your Obsidian vault. Enter your MCP password (<code>LIVESYNC_MCP_AUTH_TOKEN</code>) to approve.</p>
%[7]s
<form method="POST">
<input type="hidden" name="client_id" value="%[1]s">
<input type="hidden" name="redirect_uri" value="%[2]s">
<input type="hidden" name="state" value="%[3]s">
<input type="hidden" name="code_challenge" value="%[4]s">
<input type="hidden" name="code_challenge_method" value="%[5]s">
<input type="hidden" name="scope" value="%[6]s">
<label>MCP Password</label>
<input type="password" name="password" placeholder="Enter MCP auth password" required autofocus>
<button type="submit">Authorize Client</button>
</form>
</div></body></html>`

const uiLoginHTML = `<!doctype html><html><head><meta charset="utf-8"><title>Obsidian MCP Auth</title>` + baseCSS + `</head><body><div class="card">
<h1>Obsidian MCP Auth Manager</h1>
<p>Sign in with your MCP password (<code>LIVESYNC_MCP_AUTH_TOKEN</code>) to create and manage MCP auth tokens.</p>
%s
<form method="POST">
<input type="hidden" name="action" value="login">
<label>MCP Password</label>
<input type="password" name="password" placeholder="Enter MCP auth password" required autofocus>
<button type="submit">Sign In</button>
</form>
</div></body></html>`

const uiDashboardHTML = `<!doctype html><html><head><meta charset="utf-8"><title>Obsidian MCP Auth Manager</title>` + baseCSS + `</head><body><div class="card">
<div style="display:flex;justify-content:space-between;align-items:center">
<h1>Obsidian MCP Auth Manager</h1>
<div style="display:flex;gap:.5rem;align-items:center">
<a href="/obsidian/" style="color:#818cf8;font-size:.9rem;text-decoration:none;font-weight:600">Open Vault Board &rarr;</a>
<form method="POST"><input type="hidden" name="action" value="logout"><button type="submit" style="margin:0;background:#475569">Logout</button></form>
</div>
</div>
%s
%s
<p><strong>OAuth Discovery:</strong> <code>%s/.well-known/oauth-protected-resource</code></p>
<form method="POST" class="row">
<input type="hidden" name="action" value="create_token">
<input type="text" name="name" placeholder="Token label (e.g. claude-desktop, cursor)" required>
<button type="submit">Create New Token</button>
</form>
<table>
<thead><tr><th>Name</th><th>Prefix</th><th>Created (UTC)</th><th>Status</th><th>Action</th></tr></thead>
<tbody>%s</tbody>
</table>
</div></body></html>`
