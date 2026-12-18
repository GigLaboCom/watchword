package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Logins runs OAuth authorization-code + PKCE logins. The gateway serves it
// at /oauth/login/{secret} and /oauth/callback; `watchword-gateway login`
// serves the same handlers on a temporary listener.
type Logins struct {
	secrets *Secrets

	mu      sync.Mutex
	pending map[string]*pendingLogin
	waiters map[string][]chan error
}

type pendingLogin struct {
	secret   string
	verifier string
	redirect string
	created  time.Time
	// done, when set, answers the browser after the callback instead of
	// the default "Logged in" page (used to chain logins into the client
	// OAuth flow).
	done func(w http.ResponseWriter, r *http.Request, err error)
}

func NewLogins(secrets *Secrets) *Logins {
	return &Logins{secrets: secrets, pending: map[string]*pendingLogin{}, waiters: map[string][]chan error{}}
}

// Start returns the authorization URL to open in a browser.
func (l *Logins) Start(ctx context.Context, secret string) (string, error) {
	return l.StartWith(ctx, secret, nil)
}

// StartWith is Start with a completion handler that answers the browser
// once the callback has been processed (err is the login result).
func (l *Logins) StartWith(ctx context.Context, secret string, done func(http.ResponseWriter, *http.Request, error)) (string, error) {
	p := l.secrets.OAuth(secret)
	if p == nil {
		return "", fmt.Errorf("%q is not an oauth secret", secret)
	}
	if p.cfg.Grant != "authorization_code" {
		return "", fmt.Errorf("secret %q uses grant %s; no login needed", secret, p.cfg.Grant)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	meta, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	if meta.AuthorizationEndpoint == "" {
		return "", fmt.Errorf("oauth secret %q: no authorization endpoint (set oauth.authorization_url)", secret)
	}
	redirect := p.cfg.RedirectURI
	if err := p.ensureClient(ctx, meta, redirect); err != nil {
		return "", err
	}

	verifier := base64.RawURLEncoding.EncodeToString([]byte(randomID(32)))
	sum := sha256.Sum256([]byte(verifier))
	state := randomID(16)

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {p.clientID(p.tok)},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	p.addScopeAndResource(q)

	l.mu.Lock()
	now := time.Now()
	for k, v := range l.pending {
		if now.Sub(v.created) > 10*time.Minute {
			delete(l.pending, k)
		}
	}
	l.pending[state] = &pendingLogin{secret: secret, verifier: verifier, redirect: redirect, created: now, done: done}
	l.mu.Unlock()

	sep := "?"
	if strings.Contains(meta.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return meta.AuthorizationEndpoint + sep + q.Encode(), nil
}

// Callback finishes a login: exchanges the code and stores the tokens.
func (l *Logins) Callback(ctx context.Context, state, code string) (string, error) {
	pl, err := l.callback(ctx, state, code)
	if pl == nil {
		return "", err
	}
	return pl.secret, err
}

func (l *Logins) take(state string) *pendingLogin {
	l.mu.Lock()
	defer l.mu.Unlock()
	pl := l.pending[state]
	delete(l.pending, state)
	return pl
}

func (l *Logins) callback(ctx context.Context, state, code string) (*pendingLogin, error) {
	pl := l.take(state)
	if pl == nil {
		return nil, errors.New("unknown or expired login (state mismatch); start the login again")
	}
	err := l.exchange(ctx, pl, code)
	l.notify(pl.secret, err)
	return pl, err
}

func (l *Logins) exchange(ctx context.Context, pl *pendingLogin, code string) error {
	p := l.secrets.OAuth(pl.secret)
	p.mu.Lock()
	meta, err := p.discover(ctx)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {pl.redirect},
		"code_verifier": {pl.verifier},
	}
	if r := p.resourceValue(); r != "" {
		form.Set("resource", r)
	}
	tok, err := p.tokenRequest(ctx, meta.TokenEndpoint, form, p.tok)
	p.mu.Unlock()
	if err != nil {
		return err
	}
	if err := p.storeLogin(tok); err != nil {
		return err
	}
	p.log.Info("login complete", "refresh_token", tok.RefreshToken != "")
	if tok.RefreshToken == "" {
		p.log.Warn("the authorization server issued no refresh token; add the offline_access scope or enable refresh tokens for the client, or you will have to log in again when the access token expires")
	}
	return nil
}

// Wait blocks until a login for secret completes.
func (l *Logins) Wait(ctx context.Context, secret string) error {
	ch := make(chan error, 1)
	l.mu.Lock()
	l.waiters[secret] = append(l.waiters[secret], ch)
	l.mu.Unlock()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Logins) notify(secret string, err error) {
	l.mu.Lock()
	ws := l.waiters[secret]
	delete(l.waiters, secret)
	l.mu.Unlock()
	for _, ch := range ws {
		ch <- err
	}
}

// Register mounts /oauth/login/{secret} and /oauth/callback.
func (l *Logins) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /oauth/login/{secret}", func(w http.ResponseWriter, r *http.Request) {
		authURL, err := l.Start(r.Context(), r.PathValue("secret"))
		if err != nil {
			writePage(w, http.StatusBadRequest, "Login failed", err.Error())
			return
		}
		http.Redirect(w, r, authURL, http.StatusFound)
	})
	mux.HandleFunc("GET /oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var pl *pendingLogin
		var err error
		if e := q.Get("error"); e != "" {
			pl = l.take(q.Get("state"))
			err = fmt.Errorf("authorization server: %s %s", e, q.Get("error_description"))
			if pl != nil {
				l.notify(pl.secret, err)
			}
		} else {
			pl, err = l.callback(r.Context(), q.Get("state"), q.Get("code"))
		}
		switch {
		case pl != nil && pl.done != nil:
			pl.done(w, r, err)
		case err != nil:
			writePage(w, http.StatusBadRequest, "Login failed", err.Error())
		default:
			writePage(w, http.StatusOK, "Logged in", fmt.Sprintf("watchword-gateway stored the tokens for %q and will refresh them itself. You can close this tab.", pl.secret))
		}
	})
}

func writePage(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>%s</title><body style=\"font-family:system-ui;max-width:40em;margin:4em auto\"><h1>%s</h1><p>%s</p>",
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
}

// LoginBrowser runs a browser login from the CLI: it listens on the
// redirect URI's address, prints the URL and waits for the callback.
func LoginBrowser(ctx context.Context, secrets *Secrets, secret string, out io.Writer) error {
	p := secrets.OAuth(secret)
	if p == nil {
		return fmt.Errorf("%q is not an oauth secret", secret)
	}
	ru, err := url.Parse(p.cfg.RedirectURI)
	if err != nil {
		return fmt.Errorf("redirect_uri: %w", err)
	}
	ln, err := net.Listen("tcp", ru.Host)
	if err != nil {
		return fmt.Errorf("cannot listen on %s for the OAuth callback (%v). If the gateway is already running there, open %s://%s/oauth/login/%s in a browser instead", ru.Host, err, ru.Scheme, ru.Host, secret)
	}
	logins := NewLogins(secrets)
	mux := http.NewServeMux()
	logins.Register(mux)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	authURL, err := logins.Start(ctx, secret)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Open this URL in a browser to log in:\n\n  %s\n\nWaiting for the redirect to %s ...\n", authURL, p.cfg.RedirectURI)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := logins.Wait(ctx, secret); err != nil {
		return err
	}
	fmt.Fprintf(out, "Logged in. %s\n", p.Status())
	return nil
}

// LoginDevice runs the OAuth device authorization grant (RFC 8628), for
// headless gateways (containers, remote hosts).
func LoginDevice(ctx context.Context, secrets *Secrets, secret string, out io.Writer) error {
	p := secrets.OAuth(secret)
	if p == nil {
		return fmt.Errorf("%q is not an oauth secret", secret)
	}
	p.mu.Lock()
	meta, err := p.discover(ctx)
	if err == nil && meta.DeviceAuthorizationEndpoint == "" {
		err = fmt.Errorf("oauth secret %q: no device authorization endpoint (set oauth.device_authorization_url)", secret)
	}
	if err == nil && p.clientID(p.tok) == "" {
		err = fmt.Errorf("oauth secret %q: the device flow needs oauth.client_id", secret)
	}
	if err != nil {
		p.mu.Unlock()
		return err
	}
	form := url.Values{"client_id": {p.clientID(p.tok)}}
	p.addScopeAndResource(form)
	var da struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	err = p.postFormJSON(ctx, meta.DeviceAuthorizationEndpoint, form, &da)
	p.mu.Unlock()
	if err != nil {
		return err
	}
	if da.Interval <= 0 {
		da.Interval = 5
	}
	if da.VerificationURIComplete != "" {
		fmt.Fprintf(out, "Open %s\n(or go to %s and enter the code %s)\n", da.VerificationURIComplete, da.VerificationURI, da.UserCode)
	} else {
		fmt.Fprintf(out, "Go to %s and enter the code %s\n", da.VerificationURI, da.UserCode)
	}
	deadline := time.Now().Add(time.Duration(da.ExpiresIn) * time.Second)
	if da.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}
	interval := time.Duration(da.Interval) * time.Second
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		p.mu.Lock()
		tok, err := p.tokenRequest(ctx, meta.TokenEndpoint, url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {da.DeviceCode},
		}, p.tok)
		p.mu.Unlock()
		var oe *oauthError
		switch {
		case err == nil:
			if err := p.storeLogin(tok); err != nil {
				return err
			}
			fmt.Fprintf(out, "Logged in. %s\n", p.Status())
			return nil
		case errors.As(err, &oe) && oe.Code == "authorization_pending":
		case errors.As(err, &oe) && oe.Code == "slow_down":
			interval += 5 * time.Second
		default:
			return err
		}
	}
	return errors.New("device code expired; run login again")
}

func (p *oauthProvider) postFormJSON(ctx context.Context, endpoint string, form url.Values, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("POST %s: HTTP %d: %s", endpoint, resp.StatusCode, truncate(string(body), 200))
	}
	return jsonUnmarshal(body, v)
}
