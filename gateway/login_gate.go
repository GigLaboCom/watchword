package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// This file decides what the client sees when an upstream OAuth secret
// needs an interactive login (no refresh token, or the refresh token was
// rejected). Per server, login_prompt picks one of:
//
//	error       - a JSON-RPC error whose text carries the login link
//	elicitation - MCP URL elicitation (-32042): the client offers to open
//	              the link, and gets notifications/elicitation/complete
//	challenge   - HTTP 401 + WWW-Authenticate for client_auth: oauth, so
//	              the client re-runs its OAuth flow against the gateway,
//	              which includes the upstream login
//	auto        - elicitation if the client supports URL elicitation, else
//	              challenge for client_auth: oauth, else error
//
// At connect time (initialize) there is no session to elicit in yet: auto
// and elicitation fall back to challenge (client_auth: oauth) or error.

const codeURLElicitationRequired = -32042

// loginNeed is one upstream OAuth secret that needs an interactive login.
type loginNeed struct {
	secret  string
	reason  string
	command string
}

// oauthSecretNames lists the authorization_code OAuth secrets a server uses
// in its url, headers, env or args.
func oauthSecretNames(cfg *ServerConfig, secrets *Secrets) []string {
	seen := map[string]bool{}
	add := func(tmpl string) {
		for _, n := range secretNames(tmpl) {
			if p := secrets.OAuth(n); p != nil && p.cfg.Grant == "authorization_code" {
				seen[n] = true
			}
		}
	}
	add(cfg.URL)
	for _, v := range cfg.Headers {
		add(v)
	}
	for _, v := range cfg.Env {
		add(v)
	}
	for _, v := range cfg.Args {
		add(v)
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// loginNeeded returns the server's OAuth secrets that need a login. It
// resolves each secret, which refreshes tokens as a side effect; other
// errors (network, misconfiguration) are left to the normal request path.
func (rt *serverRuntime) loginNeeded(ctx context.Context) []loginNeed {
	var out []loginNeed
	for _, name := range rt.oauthSecrets {
		if _, err := rt.secrets.Get(ctx, name); err != nil {
			var lr *LoginRequiredError
			if errors.As(err, &lr) {
				out = append(out, lr.need())
			}
		}
	}
	return out
}

func (e *LoginRequiredError) need() loginNeed {
	return loginNeed{secret: e.Secret, reason: e.Reason, command: e.Command}
}

type frontendKind int

const (
	frontendHTTP frontendKind = iota
	frontendStdio
)

// clientCaps is what the gateway needs to know about the MCP client.
type clientCaps struct {
	urlElicitation bool
}

// parseClientCaps reads the capabilities of an initialize request.
func parseClientCaps(initialize json.RawMessage) clientCaps {
	var m struct {
		Params struct {
			Capabilities struct {
				Elicitation *struct {
					URL json.RawMessage `json:"url"`
				} `json:"elicitation"`
			} `json:"capabilities"`
		} `json:"params"`
	}
	if json.Unmarshal(initialize, &m) != nil {
		return clientCaps{}
	}
	e := m.Params.Capabilities.Elicitation
	return clientCaps{urlElicitation: e != nil && len(e.URL) > 0 && string(e.URL) != "null"}
}

// promptMode resolves login_prompt for one situation.
func promptMode(cfg *ServerConfig, caps clientCaps, fe frontendKind, atConnect bool) string {
	canChallenge := fe == frontendHTTP && cfg.ClientAuth == "oauth"
	switch cfg.LoginPrompt {
	case "error":
		return "error"
	case "challenge":
		if canChallenge {
			return "challenge"
		}
		return "error"
	}
	// auto, elicitation
	if !atConnect && caps.urlElicitation {
		return "elicitation"
	}
	if canChallenge && (atConnect || cfg.LoginPrompt == "auto") {
		return "challenge"
	}
	return "error"
}

// loginURL is the link a user opens to log in for secret, or "" when the
// gateway cannot serve one (then only the CLI command helps).
func (g *Gateway) loginURL(secret string, fe frontendKind) string {
	if fe == frontendHTTP {
		return g.cfg.LoginBaseURL + "/oauth/login/" + url.PathEscape(secret)
	}
	return g.stdioLoginURL(secret)
}

// loginMessage is the human-readable prompt, for the user and the model.
func loginMessage(server string, need loginNeed, link string) string {
	how := fmt.Sprintf("run `%s`", need.command)
	if link != "" {
		how = fmt.Sprintf("open %s in a browser (or %s)", link, how)
	}
	return fmt.Sprintf("The MCP server %q needs you to log in (OAuth secret %q: %s). To log in, %s, then retry.",
		server, need.secret, need.reason, how)
}

// loginPromptResponse answers one client request while a login is needed,
// using the error or elicitation mode.
func (g *Gateway) loginPromptResponse(sess *Session, id json.RawMessage, need loginNeed, mode string, fe frontendKind) json.RawMessage {
	link := g.loginURL(need.secret, fe)
	msg := loginMessage(sess.rt.name, need, link)
	if mode != "elicitation" || link == "" {
		return errorResponse(id, codeGatewayError, msg)
	}
	eid := g.elicitationFor(sess, need.secret)
	return errorResponseData(id, codeURLElicitationRequired, "URL elicitation required: "+msg, map[string]any{
		"elicitations": []map[string]any{{
			"mode":          "url",
			"elicitationId": eid,
			"url":           link,
			"message":       fmt.Sprintf("Log in to %q for watchword-gateway (OAuth secret %q).", sess.rt.name, need.secret),
		}},
	})
}

// elicitationFor returns the session's pending elicitation id for secret,
// creating one, and arranges notifications/elicitation/complete once this
// process sees the login finish.
func (g *Gateway) elicitationFor(sess *Session, secret string) string {
	sess.mu.Lock()
	if sess.elicitations == nil {
		sess.elicitations = map[string]string{}
	}
	eid, ok := sess.elicitations[secret]
	if !ok {
		eid = randomID(16)
		sess.elicitations[secret] = eid
	}
	sess.mu.Unlock()
	if ok {
		return eid
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		go func() {
			select {
			case <-sess.Done():
				cancel()
			case <-ctx.Done():
			}
		}()
		if err := g.logins.Wait(ctx, secret); err == nil {
			sess.completeElicitations(secret)
		}
	}()
	return eid
}

// completeElicitations sends notifications/elicitation/complete for the
// given secrets (all pending ones when none are given) and forgets them.
func (s *Session) completeElicitations(secrets ...string) {
	s.mu.Lock()
	var done []string
	if len(secrets) == 0 {
		for k := range s.elicitations {
			secrets = append(secrets, k)
		}
	}
	for _, k := range secrets {
		if eid, ok := s.elicitations[k]; ok {
			done = append(done, eid)
			delete(s.elicitations, k)
		}
	}
	s.mu.Unlock()
	for _, eid := range done {
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/elicitation/complete",
			"params":  map[string]any{"elicitationId": eid},
		})
		s.deliver(b)
	}
}

// hasPendingElicitations reports whether completeElicitations has work.
func (s *Session) hasPendingElicitations() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.elicitations) > 0
}

// stdioConnectLoginURL is the login link offered when the stdio frontend
// refuses initialize. The client usually stops the process right after, so
// a temporary listener here would vanish: offer the link only when another
// gateway already serves the redirect address.
func (g *Gateway) stdioConnectLoginURL(secret string) string {
	p := g.secrets.OAuth(secret)
	if p == nil {
		return ""
	}
	ru, err := url.Parse(p.cfg.RedirectURI)
	if err != nil || !isLoopbackHost(ru.Hostname()) {
		return ""
	}
	ln, err := net.Listen("tcp", ru.Host)
	if err == nil {
		_ = ln.Close()
		return ""
	}
	return ru.Scheme + "://" + ru.Host + "/oauth/login/" + url.PathEscape(secret)
}

// stdioLoginURL serves /oauth/login and /oauth/callback for the stdio
// frontend on the secret's redirect_uri address (loopback only), so a login
// link works while the stdio process runs. If the port is taken, a running
// `watchword-gateway serve` with the same token store most likely owns it,
// and the same link works there.
func (g *Gateway) stdioLoginURL(secret string) string {
	p := g.secrets.OAuth(secret)
	if p == nil {
		return ""
	}
	ru, err := url.Parse(p.cfg.RedirectURI)
	if err != nil || !isLoopbackHost(ru.Hostname()) {
		return ""
	}
	link := ru.Scheme + "://" + ru.Host + "/oauth/login/" + url.PathEscape(secret)

	g.loginSrvMu.Lock()
	defer g.loginSrvMu.Unlock()
	if g.loginSrvs == nil {
		g.loginSrvs = map[string]bool{}
	}
	if g.loginSrvs[ru.Host] {
		return link
	}
	ln, err := net.Listen("tcp", ru.Host)
	if err != nil {
		g.log.Debug("login callback address busy; assuming another gateway serves it", "addr", ru.Host, "error", err)
		return link
	}
	g.loginSrvs[ru.Host] = true
	mux := http.NewServeMux()
	g.logins.Register(mux)
	srv := &http.Server{Handler: g.guard(mux), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	time.AfterFunc(15*time.Minute, func() {
		_ = srv.Close()
		g.loginSrvMu.Lock()
		delete(g.loginSrvs, ru.Host)
		g.loginSrvMu.Unlock()
	})
	g.log.Info("serving OAuth login for the stdio session", "url", link)
	return link
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
