package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ClientOAuthConfig configures the gateway as an OAuth 2 authorization
// server for its own MCP clients: servers with client_auth: oauth. The
// client (Claude Code) runs its normal MCP OAuth flow against the gateway:
// RFC 9728 metadata, RFC 8414 metadata, dynamic registration, PKCE. The
// gateway runs any upstream logins that are needed inside that browser
// flow, keeps the upstream tokens, and gives the client only a gateway
// token, which is useless anywhere else.
type ClientOAuthConfig struct {
	// KeyFile holds the HMAC key that signs client ids and tokens. Created
	// on first use. Deleting it revokes every client token.
	// Default: <user config dir>/watchword-gateway/client-oauth.key.
	KeyFile         string   `yaml:"key_file"`
	AccessTokenTTL  Duration `yaml:"access_token_ttl"`  // default 1h
	RefreshTokenTTL Duration `yaml:"refresh_token_ttl"` // default 720h (30 days)
	// RedirectHosts are extra hosts allowed in client redirect URIs.
	// Loopback hosts (localhost, 127.0.0.1, ::1) are always allowed.
	RedirectHosts []string `yaml:"redirect_hosts"`
}

func (c *ClientOAuthConfig) finalize(used bool) error {
	if c.AccessTokenTTL == 0 {
		c.AccessTokenTTL = Duration(time.Hour)
	}
	if c.RefreshTokenTTL == 0 {
		c.RefreshTokenTTL = Duration(30 * 24 * time.Hour)
	}
	if strings.HasPrefix(c.KeyFile, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			c.KeyFile = filepath.Join(home, c.KeyFile[2:])
		}
	}
	if c.KeyFile == "" && used {
		dir, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("client_oauth.key_file not set and no user config dir: %w", err)
		}
		c.KeyFile = filepath.Join(dir, "watchword-gateway", "client-oauth.key")
	}
	return nil
}

// clientAuthority implements the authorization server side.
type clientAuthority struct {
	g   *Gateway
	cfg *Config
	log *slog.Logger

	keyMu sync.Mutex
	key   []byte

	mu    sync.Mutex
	codes map[string]*authCode
}

type authCode struct {
	clientID, redirectURI, challenge, server string
	expires                                  time.Time
}

// registeredClient is sealed into the client_id, so registrations need no
// storage and survive restarts.
type registeredClient struct {
	RedirectURIs []string `json:"r"`
	Name         string   `json:"n,omitempty"`
	IssuedAt     int64    `json:"iat"`
}

// clientToken is sealed into access and refresh tokens.
type clientToken struct {
	Server   string `json:"s"`
	Client   string `json:"c"` // clientHash(client_id)
	IssuedAt int64  `json:"iat"`
	Expires  int64  `json:"exp"`
}

const (
	sealClient  = "client"
	sealAccess  = "access"
	sealRefresh = "refresh"
)

func newClientAuthority(g *Gateway) *clientAuthority {
	return &clientAuthority{g: g, cfg: g.cfg, log: g.log.With("component", "client-oauth"), codes: map[string]*authCode{}}
}

func (a *clientAuthority) enabled() bool {
	for _, s := range a.cfg.Servers {
		if s.ClientAuth == "oauth" {
			return true
		}
	}
	return false
}

// Register mounts the metadata, registration, authorization and token
// endpoints.
func (a *clientAuthority) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", a.handleResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{rest...}", a.handleResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.handleServerMetadata)
	mux.HandleFunc("POST /oauth/client/register", a.handleRegister)
	mux.HandleFunc("GET /oauth/client/authorize", a.handleAuthorize)
	mux.HandleFunc("POST /oauth/client/token", a.handleToken)
}

// base is the gateway's own URL as this client sees it. Metadata must use
// the same origin the client connected to, or clients reject it.
func (a *clientAuthority) base(r *http.Request) string {
	if pu, err := url.Parse(a.cfg.PublicBaseURL); err == nil && strings.EqualFold(pu.Host, r.Host) {
		return a.cfg.PublicBaseURL
	}
	return "http://" + r.Host
}

// resolve maps an MCP path ("mcp" or "mcp/<name>", without slashes) to a
// server that uses client_auth: oauth.
func (a *clientAuthority) resolve(path string) (*serverRuntime, string) {
	path = strings.Trim(path, "/")
	name := ""
	switch {
	case path == "" || path == "mcp":
		name, path = a.cfg.DefaultServer, "mcp"
	case strings.HasPrefix(path, "mcp/"):
		name = strings.TrimPrefix(path, "mcp/")
	default:
		return nil, ""
	}
	rt := a.g.servers[name]
	if rt == nil || rt.cfg.ClientAuth != "oauth" {
		return nil, ""
	}
	return rt, "/" + path
}

func (a *clientAuthority) handleResourceMetadata(w http.ResponseWriter, r *http.Request) {
	rt, path := a.resolve(r.PathValue("rest"))
	if rt == nil {
		http.NotFound(w, r)
		return
	}
	base := a.base(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + path,
		"authorization_servers":    []string{base},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "watchword-gateway: " + rt.name,
	})
}

func (a *clientAuthority) handleServerMetadata(w http.ResponseWriter, r *http.Request) {
	base := a.base(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/client/authorize",
		"token_endpoint":                        base + "/oauth/client/token",
		"registration_endpoint":                 base + "/oauth/client/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// handleRegister implements RFC 7591 dynamic client registration for
// public clients with loopback redirect URIs.
func (a *clientAuthority) handleRegister(w http.ResponseWriter, r *http.Request) {
	if mediaType(r.Header.Get("Content-Type")) != "application/json" {
		oauthErrorJSON(w, http.StatusBadRequest, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}
	var req struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		oauthErrorJSON(w, http.StatusBadRequest, "invalid_client_metadata", "body is not JSON")
		return
	}
	if len(req.RedirectURIs) == 0 {
		oauthErrorJSON(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	for _, u := range req.RedirectURIs {
		if !a.redirectAllowed(u) {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_redirect_uri",
				fmt.Sprintf("redirect URI %q must be http(s) on a loopback host (or a host in client_oauth.redirect_hosts)", u))
			return
		}
	}
	now := time.Now()
	id, err := a.seal(sealClient, registeredClient{RedirectURIs: req.RedirectURIs, Name: truncate(req.ClientName, 100), IssuedAt: now.Unix()})
	if err != nil {
		a.log.Error("cannot register client", "error", err)
		oauthErrorJSON(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	a.log.Info("registered MCP client", "client_name", req.ClientName)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  id,
		"client_id_issued_at":        now.Unix(),
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func (a *clientAuthority) redirectAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
		return false
	}
	if isLoopbackHost(u.Hostname()) {
		return true
	}
	for _, h := range a.cfg.ClientOAuth.RedirectHosts {
		if strings.EqualFold(h, u.Hostname()) {
			return true
		}
	}
	return false
}

// redirectMatches compares a redirect URI with a registered one. For
// loopback URIs the port may differ (RFC 8252 section 7.3).
func redirectMatches(registered, got string) bool {
	if registered == got {
		return true
	}
	ru, err1 := url.Parse(registered)
	gu, err2 := url.Parse(got)
	if err1 != nil || err2 != nil || !isLoopbackHost(ru.Hostname()) {
		return false
	}
	return ru.Scheme == gu.Scheme && strings.EqualFold(ru.Hostname(), gu.Hostname()) &&
		ru.Path == gu.Path && ru.RawQuery == gu.RawQuery
}

// authTxn is one client authorization in progress.
type authTxn struct {
	rt                                   *serverRuntime
	clientID, redirectURI, state, issuer string
	challenge                            string
	steps                                int
}

func (t *authTxn) redirect(w http.ResponseWriter, r *http.Request, params url.Values) {
	if t.state != "" {
		params.Set("state", t.state)
	}
	params.Set("iss", t.issuer) // RFC 9207
	sep := "?"
	if strings.Contains(t.redirectURI, "?") {
		sep = "&"
	}
	http.Redirect(w, r, t.redirectURI+sep+params.Encode(), http.StatusFound)
}

func (t *authTxn) fail(w http.ResponseWriter, r *http.Request, code, desc string) {
	t.redirect(w, r, url.Values{"error": {code}, "error_description": {desc}})
}

func (a *clientAuthority) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID, redirectURI := q.Get("client_id"), q.Get("redirect_uri")
	var rc registeredClient
	if err := a.open(sealClient, clientID, &rc); err != nil {
		writePage(w, http.StatusBadRequest, "Authorization failed", "Unknown client_id. Remove the server's stored login in the MCP client and sign in again.")
		return
	}
	registered := ""
	for _, u := range rc.RedirectURIs {
		if redirectURI == "" && len(rc.RedirectURIs) == 1 || redirectMatches(u, redirectURI) {
			registered = u
			break
		}
	}
	if registered == "" {
		writePage(w, http.StatusBadRequest, "Authorization failed", "redirect_uri is not registered for this client.")
		return
	}
	if redirectURI == "" {
		redirectURI = registered
	}
	txn := &authTxn{clientID: clientID, redirectURI: redirectURI, state: q.Get("state"), issuer: a.base(r), challenge: q.Get("code_challenge")}
	if q.Get("response_type") != "code" {
		txn.fail(w, r, "unsupported_response_type", "only response_type=code is supported")
		return
	}
	if txn.challenge == "" || q.Get("code_challenge_method") != "S256" {
		txn.fail(w, r, "invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	txn.rt = a.serverForResource(q.Get("resource"))
	if txn.rt == nil {
		txn.fail(w, r, "invalid_target", "resource must be the URL of an MCP endpoint with client_auth: oauth, e.g. "+a.base(r)+"/mcp/<server>")
		return
	}
	a.proceed(w, r, txn)
}

// serverForResource picks the server a client authorizes for: from the
// RFC 8707 resource parameter, or the only client_auth: oauth server.
func (a *clientAuthority) serverForResource(resource string) *serverRuntime {
	if resource != "" {
		u, err := url.Parse(resource)
		if err != nil {
			return nil
		}
		rt, _ := a.resolve(u.Path)
		return rt
	}
	var only *serverRuntime
	for _, rt := range a.g.servers {
		if rt.cfg.ClientAuth == "oauth" {
			if only != nil {
				return nil
			}
			only = rt
		}
	}
	return only
}

// proceed runs the upstream logins the server still needs, one browser
// redirect each, then sends the client its authorization code.
func (a *clientAuthority) proceed(w http.ResponseWriter, r *http.Request, txn *authTxn) {
	need := txn.rt.loginNeeded(r.Context())
	if len(need) == 0 {
		code := randomID(24)
		a.mu.Lock()
		now := time.Now()
		for k, c := range a.codes {
			if now.After(c.expires) {
				delete(a.codes, k)
			}
		}
		a.codes[code] = &authCode{clientID: txn.clientID, redirectURI: txn.redirectURI, challenge: txn.challenge, server: txn.rt.name, expires: now.Add(2 * time.Minute)}
		a.mu.Unlock()
		a.log.Info("MCP client authorized", "server", txn.rt.name)
		txn.redirect(w, r, url.Values{"code": {code}})
		return
	}
	txn.steps++
	if txn.steps > len(txn.rt.oauthSecrets)+1 {
		txn.fail(w, r, "access_denied", "the upstream login did not complete")
		return
	}
	secret := need[0].secret
	authURL, err := a.g.logins.StartWith(r.Context(), secret, func(w http.ResponseWriter, r *http.Request, err error) {
		if err != nil {
			txn.fail(w, r, "access_denied", fmt.Sprintf("upstream login for %q failed: %v", secret, err))
			return
		}
		a.proceed(w, r, txn)
	})
	if err != nil {
		txn.fail(w, r, "server_error", fmt.Sprintf("cannot start the upstream login for %q: %v", secret, err))
		return
	}
	a.log.Info("upstream login needed for MCP client authorization", "server", txn.rt.name, "secret", secret)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (a *clientAuthority) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		oauthErrorJSON(w, http.StatusBadRequest, "invalid_request", "cannot parse form")
		return
	}
	f := r.PostForm
	clientID := f.Get("client_id")
	switch f.Get("grant_type") {
	case "authorization_code":
		a.mu.Lock()
		ac := a.codes[f.Get("code")]
		delete(a.codes, f.Get("code"))
		a.mu.Unlock()
		if ac == nil || time.Now().After(ac.expires) {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "unknown or expired authorization code")
			return
		}
		if got := f.Get("redirect_uri"); clientID != ac.clientID || (got != "" && got != ac.redirectURI) {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri does not match the authorization request")
			return
		}
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != ac.challenge {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
			return
		}
		a.issue(w, ac.server, clientHash(clientID))
	case "refresh_token":
		var t clientToken
		if err := a.open(sealRefresh, f.Get("refresh_token"), &t); err != nil || time.Now().Unix() > t.Expires {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "invalid or expired refresh token")
			return
		}
		if clientID != "" && clientHash(clientID) != t.Client {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
			return
		}
		rt := a.g.servers[t.Server]
		if rt == nil || rt.cfg.ClientAuth != "oauth" {
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant", "server no longer uses client_auth: oauth")
			return
		}
		if need := rt.loginNeeded(r.Context()); len(need) > 0 {
			// Forces the client into a new authorization, which runs the
			// upstream login in the browser.
			oauthErrorJSON(w, http.StatusBadRequest, "invalid_grant",
				fmt.Sprintf("upstream login required for %q (%s); sign in again", need[0].secret, need[0].reason))
			return
		}
		a.issue(w, t.Server, t.Client)
	default:
		oauthErrorJSON(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
}

func (a *clientAuthority) issue(w http.ResponseWriter, server, client string) {
	now := time.Now()
	access, err := a.seal(sealAccess, clientToken{Server: server, Client: client, IssuedAt: now.Unix(), Expires: now.Add(a.cfg.ClientOAuth.AccessTokenTTL.D()).Unix()})
	if err == nil {
		var refresh string
		refresh, err = a.seal(sealRefresh, clientToken{Server: server, Client: client, IssuedAt: now.Unix(), Expires: now.Add(a.cfg.ClientOAuth.RefreshTokenTTL.D()).Unix()})
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"access_token":  access,
				"token_type":    "Bearer",
				"expires_in":    int(a.cfg.ClientOAuth.AccessTokenTTL.D().Seconds()),
				"refresh_token": refresh,
			})
			return
		}
	}
	a.log.Error("cannot issue client token", "error", err)
	oauthErrorJSON(w, http.StatusInternalServerError, "server_error", err.Error())
}

// verify checks a request's bearer token for server rt. presented tells
// whether the request carried a token at all.
func (a *clientAuthority) verify(r *http.Request, rt *serverRuntime) (ok, presented bool) {
	tok, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || tok == "" {
		return false, false
	}
	var t clientToken
	if err := a.open(sealAccess, tok, &t); err != nil {
		return false, true
	}
	return time.Now().Unix() <= t.Expires && t.Server == rt.name, true
}

// challenge answers 401 so the client starts (or repeats) its OAuth flow.
func (a *clientAuthority) challenge(w http.ResponseWriter, r *http.Request, errCode, desc string) {
	h := fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource%s"`, a.base(r), r.URL.Path)
	if errCode != "" {
		h += fmt.Sprintf(`, error="%s", error_description="%s"`, errCode, strings.ReplaceAll(desc, `"`, "'"))
	}
	w.Header().Set("WWW-Authenticate", h)
	oauthErrorJSON(w, http.StatusUnauthorized, firstNonEmpty(errCode, "invalid_token"), firstNonEmpty(desc, "authorization required"))
}

func (a *clientAuthority) signingKey() ([]byte, error) {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()
	if a.key != nil {
		return a.key, nil
	}
	path := a.cfg.ClientOAuth.KeyFile
	read := func() ([]byte, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		k, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(k) < 32 {
			return nil, fmt.Errorf("client_oauth.key_file %s: not a hex key of at least 32 bytes", path)
		}
		return k, nil
	}
	k, err := read()
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("client_oauth.key_file: %w", err)
		}
		nk := make([]byte, 32)
		if _, err := rand.Read(nk); err != nil {
			return nil, err
		}
		f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		switch {
		case cerr == nil:
			_, werr := f.WriteString(hex.EncodeToString(nk) + "\n")
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return nil, fmt.Errorf("client_oauth.key_file: %w", werr)
			}
			a.log.Info("created client OAuth signing key", "path", path)
			k, err = nk, nil
		case errors.Is(cerr, os.ErrExist): // another process won the race
			k, err = read()
		default:
			return nil, fmt.Errorf("client_oauth.key_file: %w", cerr)
		}
	}
	if err != nil {
		return nil, err
	}
	a.key = k
	return k, nil
}

func (a *clientAuthority) seal(kind string, v any) (string, error) {
	key, err := a.signingKey()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(b)
	return body + "." + base64.RawURLEncoding.EncodeToString(macOf(key, kind, body)), nil
}

func (a *clientAuthority) open(kind, s string, v any) error {
	key, err := a.signingKey()
	if err != nil {
		return err
	}
	body, sig, ok := strings.Cut(s, ".")
	if !ok {
		return errors.New("malformed")
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, macOf(key, kind, body)) {
		return errors.New("bad signature")
	}
	b, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func macOf(key []byte, kind, body string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(kind + "." + body))
	return m.Sum(nil)
}

func clientHash(clientID string) string {
	sum := sha256.Sum256([]byte(clientID))
	return hex.EncodeToString(sum[:12])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthErrorJSON(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
