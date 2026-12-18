package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OAuthConfig makes the gateway the OAuth client of an upstream MCP server.
// The gateway logs in once (browser or device flow), stores the tokens,
// and from then on refreshes the access token itself: proactively before
// expiry and again when the upstream answers 401. The MCP client (Claude
// Code) never sees an OAuth challenge or a token.
type OAuthConfig struct {
	// Grant: authorization_code (default; user login + refresh_token) or
	// client_credentials (service account; no login, no refresh token).
	Grant string `yaml:"grant"`

	// Discovery. Server names an upstream from `servers`; its RFC 9728
	// protected resource metadata gives the authorization server and the
	// resource. Issuer skips that step. Explicit endpoints override both.
	Server                 string `yaml:"server"`
	Issuer                 string `yaml:"issuer"`
	AuthorizationURL       string `yaml:"authorization_url"`
	TokenURL               string `yaml:"token_url"`
	DeviceAuthorizationURL string `yaml:"device_authorization_url"`
	RegistrationURL        string `yaml:"registration_url"`

	// Client. Without client_id the gateway registers itself (RFC 7591
	// dynamic client registration) when the server supports it.
	ClientID        string `yaml:"client_id"`
	ClientSecret    string `yaml:"client_secret"`     // template, e.g. ${secret:watchword_client_secret}
	TokenAuthMethod string `yaml:"token_auth_method"` // client_secret_basic (default) | client_secret_post

	Scopes   []string `yaml:"scopes"`
	Audience string   `yaml:"audience"` // Auth0-style audience parameter
	Resource string   `yaml:"resource"` // RFC 8707; defaults to the discovered resource

	// RedirectURI for the browser flow; must be registered at the IdP.
	// Default: http://127.0.0.1:<listen port>/oauth/callback.
	RedirectURI string `yaml:"redirect_uri"`
	// TokenStore is the file holding the refresh token (mode 0600).
	// Default: <user config dir>/watchword-gateway/tokens/<secret>.json.
	TokenStore string `yaml:"token_store"`
	// RefreshSkew: refresh this long before the access token expires.
	RefreshSkew Duration `yaml:"refresh_skew"`
}

func (o *OAuthConfig) finalize(name string, c *Config) error {
	switch o.Grant {
	case "":
		o.Grant = "authorization_code"
	case "authorization_code", "client_credentials":
	default:
		return fmt.Errorf("oauth.grant must be authorization_code or client_credentials")
	}
	if o.Server != "" {
		s := c.Servers[o.Server]
		if s == nil || s.Type != "http" {
			return fmt.Errorf("oauth.server %q must name an http server", o.Server)
		}
	}
	if o.Server == "" && o.Issuer == "" && o.TokenURL == "" {
		return fmt.Errorf("oauth needs server, issuer or token_url")
	}
	if o.Grant == "client_credentials" && (o.ClientID == "" || o.ClientSecret == "") {
		return fmt.Errorf("oauth grant client_credentials needs client_id and client_secret")
	}
	for _, n := range secretNames(o.ClientSecret) {
		if n == name {
			return fmt.Errorf("oauth.client_secret must not reference its own secret")
		}
	}
	switch o.TokenAuthMethod {
	case "":
		o.TokenAuthMethod = "client_secret_basic"
	case "client_secret_basic", "client_secret_post":
	default:
		return fmt.Errorf("oauth.token_auth_method must be client_secret_basic or client_secret_post")
	}
	if o.RedirectURI == "" {
		_, port, _ := net.SplitHostPort(c.Listen)
		o.RedirectURI = "http://127.0.0.1:" + port + "/oauth/callback"
	}
	if o.TokenStore == "" && o.Grant == "authorization_code" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("oauth.token_store not set and no user config dir: %w", err)
		}
		o.TokenStore = filepath.Join(dir, "watchword-gateway", "tokens", name+".json")
	}
	if strings.HasPrefix(o.TokenStore, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			o.TokenStore = filepath.Join(home, o.TokenStore[2:])
		}
	}
	if o.RefreshSkew == 0 {
		o.RefreshSkew = Duration(60 * time.Second)
	}
	return nil
}

// tokenSet is what the token store file holds.
type tokenSet struct {
	ClientID     string    `json:"client_id,omitempty"`     // from dynamic registration
	ClientSecret string    `json:"client_secret,omitempty"` // from dynamic registration
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
}

type asMetadata struct {
	Issuer                      string `json:"issuer"`
	AuthorizationEndpoint       string `json:"authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	RegistrationEndpoint        string `json:"registration_endpoint"`
}

// ErrLoginRequired means there is no usable refresh token.
var ErrLoginRequired = errors.New("login required")

// LoginRequiredError is returned when an OAuth secret needs an interactive
// login. errors.Is(err, ErrLoginRequired) matches it. Frontends turn it into
// a login prompt with a real URL (see login_gate.go).
type LoginRequiredError struct {
	Secret string
	Reason string
}

func (e *LoginRequiredError) Error() string {
	return fmt.Sprintf("oauth secret %q: %s: login required (run `watchword-gateway login %s`)", e.Secret, e.Reason, e.Secret)
}

func (e *LoginRequiredError) Is(target error) bool { return target == ErrLoginRequired }

type oauthProvider struct {
	name         string
	cfg          *OAuthConfig
	discoveryURL string // MCP server URL template, for RFC 9728 discovery
	secrets      *Secrets
	client       *http.Client
	log          *slog.Logger

	mu       sync.Mutex
	meta     *asMetadata
	resource string
	tok      *tokenSet
	loaded   bool
	stale    bool
}

func newOAuthProvider(name string, cfg *OAuthConfig, discoveryURL string, secrets *Secrets, log *slog.Logger) *oauthProvider {
	return &oauthProvider{
		name:         name,
		cfg:          cfg,
		discoveryURL: discoveryURL,
		secrets:      secrets,
		client:       &http.Client{Timeout: 30 * time.Second},
		log:          log.With("oauth", name),
	}
}

func (p *oauthProvider) loginRequired(reason string) error {
	return &LoginRequiredError{Secret: p.name, Reason: reason}
}

// markStale forces a refresh on the next Token call (after an upstream 401).
func (p *oauthProvider) markStale() {
	p.mu.Lock()
	p.stale = true
	p.mu.Unlock()
}

func (p *oauthProvider) fresh(t *tokenSet) bool {
	if t == nil || t.AccessToken == "" {
		return false
	}
	return t.ExpiresAt.IsZero() || time.Now().Add(p.cfg.RefreshSkew.D()).Before(t.ExpiresAt)
}

// Token returns a valid access token, refreshing it when needed. Only one
// refresh runs at a time per process; across processes (several `stdio`
// gateways share one token store) a file lock serializes refreshes, so a
// rotated refresh token is never used twice.
func (p *oauthProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.loaded && p.cfg.TokenStore != "" {
		p.tok, _ = p.load()
		p.loaded = true
	}
	if !p.stale && p.fresh(p.tok) {
		return p.tok.AccessToken, nil
	}
	if p.cfg.Grant == "client_credentials" {
		return p.clientCredentials(ctx)
	}
	return p.refresh(ctx)
}

func (p *oauthProvider) clientCredentials(ctx context.Context) (string, error) {
	meta, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	p.addScopeAndResource(form)
	tok, err := p.tokenRequest(ctx, meta.TokenEndpoint, form, nil)
	if err != nil {
		return "", err
	}
	p.tok, p.stale = tok, false
	return tok.AccessToken, nil
}

func (p *oauthProvider) refresh(ctx context.Context) (string, error) {
	unlock, err := lockFile(p.cfg.TokenStore + ".lock")
	if err != nil {
		return "", fmt.Errorf("oauth secret %q: locking token store: %w", p.name, err)
	}
	defer unlock()

	// Another process may have refreshed while we waited for the lock.
	if disk, err := p.load(); err == nil && disk != nil {
		rotated := p.tok == nil || disk.AccessToken != p.tok.AccessToken
		p.tok = disk
		if rotated && p.fresh(disk) {
			p.stale = false
			return disk.AccessToken, nil
		}
	}
	if p.tok == nil || p.tok.RefreshToken == "" {
		return "", p.loginRequired("no refresh token")
	}
	meta, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {p.tok.RefreshToken},
	}
	if p.resourceValue() != "" {
		form.Set("resource", p.resourceValue())
	}
	tok, err := p.tokenRequest(ctx, meta.TokenEndpoint, form, p.tok)
	if err != nil {
		var oe *oauthError
		if errors.As(err, &oe) && oe.Code == "invalid_grant" {
			return "", p.loginRequired("refresh token rejected (" + oe.Error() + ")")
		}
		return "", err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = p.tok.RefreshToken // no rotation: keep the old one
	}
	tok.ClientID, tok.ClientSecret = p.tok.ClientID, p.tok.ClientSecret
	if err := p.save(tok); err != nil {
		return "", err
	}
	p.tok, p.stale = tok, false
	p.log.Info("access token refreshed", "expires_at", tok.ExpiresAt.Format(time.RFC3339))
	return tok.AccessToken, nil
}

// storeLogin saves tokens obtained by a login flow.
func (p *oauthProvider) storeLogin(tok *tokenSet) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	unlock, err := lockFile(p.cfg.TokenStore + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if p.tok != nil {
		tok.ClientID, tok.ClientSecret = p.tok.ClientID, p.tok.ClientSecret
	}
	if err := p.save(tok); err != nil {
		return err
	}
	p.tok, p.loaded, p.stale = tok, true, false
	return nil
}

// Status describes the stored login without revealing tokens.
func (p *oauthProvider) Status() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cfg.Grant == "client_credentials" {
		return "client_credentials (no login needed)"
	}
	t, err := p.load()
	switch {
	case err != nil:
		return "token store unreadable: " + err.Error()
	case t == nil || t.RefreshToken == "":
		return "not logged in (store " + p.cfg.TokenStore + ")"
	case t.ExpiresAt.IsZero():
		return "logged in (store " + p.cfg.TokenStore + ")"
	default:
		return fmt.Sprintf("logged in, access token expires %s (store %s)", t.ExpiresAt.Format(time.RFC3339), p.cfg.TokenStore)
	}
}

func (p *oauthProvider) load() (*tokenSet, error) {
	b, err := os.ReadFile(p.cfg.TokenStore)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t tokenSet
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("token store %s: %w", p.cfg.TokenStore, err)
	}
	return &t, nil
}

// save writes the token store atomically with mode 0600.
func (p *oauthProvider) save(t *tokenSet) error {
	t.UpdatedAt = time.Now().UTC()
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(p.cfg.TokenStore)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tokens-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p.cfg.TokenStore)
}

func (p *oauthProvider) clientID(t *tokenSet) string {
	if p.cfg.ClientID != "" {
		return p.cfg.ClientID
	}
	if t != nil {
		return t.ClientID
	}
	return ""
}

func (p *oauthProvider) clientSecret(ctx context.Context, t *tokenSet) (string, error) {
	if p.cfg.ClientSecret != "" {
		return p.secrets.Expand(ctx, p.cfg.ClientSecret)
	}
	if t != nil {
		return t.ClientSecret, nil
	}
	return "", nil
}

func (p *oauthProvider) resourceValue() string {
	if p.cfg.Resource != "" {
		return p.cfg.Resource
	}
	return p.resource
}

func (p *oauthProvider) addScopeAndResource(form url.Values) {
	if len(p.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(p.cfg.Scopes, " "))
	}
	if p.cfg.Audience != "" {
		form.Set("audience", p.cfg.Audience)
	}
	if r := p.resourceValue(); r != "" {
		form.Set("resource", r)
	}
}

type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
	status      int
}

func (e *oauthError) Error() string {
	if e.Description != "" {
		return e.Code + ": " + e.Description
	}
	return e.Code
}

// tokenRequest posts to the token endpoint with client authentication.
func (p *oauthProvider) tokenRequest(ctx context.Context, endpoint string, form url.Values, t *tokenSet) (*tokenSet, error) {
	clientID := p.clientID(t)
	secret, err := p.clientSecret(ctx, t)
	if err != nil {
		return nil, err
	}
	useBasic := secret != "" && p.cfg.TokenAuthMethod == "client_secret_basic"
	if !useBasic && clientID != "" {
		form.Set("client_id", clientID)
	}
	if secret != "" && !useBasic {
		form.Set("client_secret", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if useBasic {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth secret %q: token endpoint: %w", p.name, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		AccessToken  string      `json:"access_token"`
		TokenType    string      `json:"token_type"`
		ExpiresIn    json.Number `json:"expires_in"`
		RefreshToken string      `json:"refresh_token"`
		Scope        string      `json:"scope"`
		oauthError
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("oauth secret %q: token endpoint returned HTTP %d: %s", p.name, resp.StatusCode, truncate(string(body), 200))
	}
	if r.Code != "" || resp.StatusCode/100 != 2 || r.AccessToken == "" {
		oe := r.oauthError
		oe.status = resp.StatusCode
		if oe.Code == "" {
			oe.Code = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		return nil, &oe
	}
	tok := &tokenSet{
		AccessToken:  r.AccessToken,
		RefreshToken: r.RefreshToken,
		TokenType:    r.TokenType,
		Scope:        r.Scope,
	}
	if secs, err := r.ExpiresIn.Int64(); err == nil && secs > 0 {
		tok.ExpiresAt = time.Now().Add(time.Duration(secs) * time.Second)
	} else if exp, ok := jwtExpiry(r.AccessToken); ok {
		tok.ExpiresAt = exp
	}
	return tok, nil
}

// jwtExpiry reads exp from a JWT without verifying it (the gateway only
// needs to know when to refresh; the upstream verifies the token).
func jwtExpiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil || c.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(c.Exp, 0), true
}

// discover resolves the authorization server endpoints (cached).
func (p *oauthProvider) discover(ctx context.Context) (*asMetadata, error) {
	if p.meta != nil {
		return p.meta, nil
	}
	meta := &asMetadata{}
	issuer := p.cfg.Issuer
	if issuer == "" && p.cfg.TokenURL == "" && p.discoveryURL != "" {
		mcpURL, err := p.secrets.Expand(ctx, p.discoveryURL)
		if err != nil {
			return nil, err
		}
		prm, err := p.fetchProtectedResource(ctx, mcpURL)
		if err != nil {
			return nil, fmt.Errorf("oauth secret %q: %w", p.name, err)
		}
		if len(prm.AuthorizationServers) == 0 {
			return nil, fmt.Errorf("oauth secret %q: protected resource metadata lists no authorization_servers", p.name)
		}
		issuer = prm.AuthorizationServers[0]
		p.resource = prm.Resource
	}
	if issuer != "" && p.cfg.TokenURL == "" {
		m, err := p.fetchASMetadata(ctx, issuer)
		if err != nil {
			return nil, fmt.Errorf("oauth secret %q: %w", p.name, err)
		}
		meta = m
	}
	for _, o := range []struct {
		dst *string
		v   string
	}{
		{&meta.AuthorizationEndpoint, p.cfg.AuthorizationURL},
		{&meta.TokenEndpoint, p.cfg.TokenURL},
		{&meta.DeviceAuthorizationEndpoint, p.cfg.DeviceAuthorizationURL},
		{&meta.RegistrationEndpoint, p.cfg.RegistrationURL},
	} {
		if o.v != "" {
			*o.dst = o.v
		}
	}
	if meta.TokenEndpoint == "" {
		return nil, fmt.Errorf("oauth secret %q: no token endpoint (set oauth.token_url)", p.name)
	}
	p.meta = meta
	return meta, nil
}

type protectedResource struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
}

// fetchProtectedResource tries the RFC 9728 locations for an MCP URL.
func (p *oauthProvider) fetchProtectedResource(ctx context.Context, mcpURL string) (*protectedResource, error) {
	u, err := url.Parse(mcpURL)
	if err != nil {
		return nil, err
	}
	base := u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource"
	candidates := []string{base}
	if path := strings.TrimRight(u.Path, "/"); path != "" {
		candidates = []string{base + path, base}
	}
	var lastErr error
	for _, c := range candidates {
		var prm protectedResource
		if err := p.getJSON(ctx, c, &prm); err != nil {
			lastErr = err
			continue
		}
		return &prm, nil
	}
	return nil, fmt.Errorf("protected resource metadata not found: %w", lastErr)
}

// fetchASMetadata tries RFC 8414 and OpenID discovery locations.
func (p *oauthProvider) fetchASMetadata(ctx context.Context, issuer string) (*asMetadata, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil, err
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimRight(u.Path, "/")
	candidates := []string{
		origin + "/.well-known/oauth-authorization-server" + path,
		origin + "/.well-known/openid-configuration" + path,
	}
	if path != "" {
		candidates = append(candidates, origin+path+"/.well-known/openid-configuration")
	}
	var lastErr error
	for _, c := range candidates {
		var m asMetadata
		if err := p.getJSON(ctx, c, &m); err != nil {
			lastErr = err
			continue
		}
		if m.TokenEndpoint != "" {
			return &m, nil
		}
	}
	return nil, fmt.Errorf("authorization server metadata for %s not found: %w", issuer, lastErr)
}

func (p *oauthProvider) getJSON(ctx context.Context, target string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", target, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// ensureClient registers the gateway as a public client (RFC 7591) when no
// client_id is configured. The result is kept in the token store.
func (p *oauthProvider) ensureClient(ctx context.Context, meta *asMetadata, redirectURI string) error {
	if p.cfg.ClientID != "" {
		return nil
	}
	if !p.loaded && p.cfg.TokenStore != "" {
		p.tok, _ = p.load()
		p.loaded = true
	}
	if p.tok != nil && p.tok.ClientID != "" {
		return nil
	}
	if meta.RegistrationEndpoint == "" {
		return fmt.Errorf("oauth secret %q: no client_id configured and the server offers no dynamic registration", p.name)
	}
	reg := map[string]any{
		"client_name":                "watchword-gateway",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if len(p.cfg.Scopes) > 0 {
		reg["scope"] = strings.Join(p.cfg.Scopes, " ")
	}
	body, _ := json.Marshal(reg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, meta.RegistrationEndpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("oauth secret %q: client registration: %w", p.name, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if resp.StatusCode/100 != 2 || json.Unmarshal(rb, &r) != nil || r.ClientID == "" {
		return fmt.Errorf("oauth secret %q: client registration failed: HTTP %d: %s", p.name, resp.StatusCode, truncate(string(rb), 200))
	}
	if p.tok == nil {
		p.tok = &tokenSet{}
	}
	p.tok.ClientID, p.tok.ClientSecret = r.ClientID, r.ClientSecret
	p.log.Info("registered OAuth client", "client_id", r.ClientID)
	unlock, err := lockFile(p.cfg.TokenStore + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return p.save(p.tok)
}
