package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

type rawResp struct {
	status int
	header http.Header
	body   string
}

func postRPC(t *testing.T, endpoint, token, sid, body string) rawResp {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return rawResp{resp.StatusCode, resp.Header, string(b)}
}

// messages decodes a JSON or SSE response body into JSON-RPC messages.
func (r rawResp) messages(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	body := strings.TrimSpace(r.body)
	if strings.HasPrefix(body, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatalf("bad JSON body: %s", body)
		}
		return append(out, m)
	}
	for _, line := range strings.Split(body, "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok {
			var m map[string]any
			if err := json.Unmarshal([]byte(d), &m); err == nil {
				out = append(out, m)
			}
		}
	}
	return out
}

// rpcError returns the error object of the first response carrying one.
func (r rawResp) rpcError(t *testing.T) map[string]any {
	t.Helper()
	for _, m := range r.messages(t) {
		if e, ok := m["error"].(map[string]any); ok {
			return e
		}
	}
	t.Fatalf("no JSON-RPC error in HTTP %d response: %s", r.status, r.body)
	return nil
}

func initBody(urlElicitation bool) string {
	caps := `{}`
	if urlElicitation {
		caps = `{"elicitation":{"form":{},"url":{}}}`
	}
	return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":` + caps + `,"clientInfo":{"name":"t","version":"1"}}}`
}

const (
	toolsListBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	toolsCallBody = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"download_file","arguments":{"word":"x"}}}`
)

func openSession(t *testing.T, endpoint, token, init string) string {
	t.Helper()
	r := postRPC(t, endpoint, token, "", init)
	sid := r.header.Get("Mcp-Session-Id")
	if r.status != 200 || sid == "" {
		t.Fatalf("initialize: HTTP %d %s", r.status, r.body)
	}
	postRPC(t, endpoint, token, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return sid
}

func getJSON(t *testing.T, u string, v any) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// browse plays the user's browser: it follows every redirect.
func browse(t *testing.T, u string) *http.Response {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// callbackServer plays the MCP client's loopback redirect listener.
type callbackServer struct {
	url     string
	queries chan url.Values
}

func newCallbackServer(t *testing.T) *callbackServer {
	cb := &callbackServer{queries: make(chan url.Values, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cb.queries <- r.URL.Query()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	cb.url = srv.URL + "/callback"
	return cb
}

type clientTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Error   string `json:"error"`
	Desc    string `json:"error_description"`
	status  int
}

func tokenPost(t *testing.T, endpoint string, form url.Values) clientTokens {
	t.Helper()
	resp, err := http.PostForm(endpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ct clientTokens
	_ = json.NewDecoder(resp.Body).Decode(&ct)
	ct.status = resp.StatusCode
	return ct
}

type asMeta struct {
	Issuer       string `json:"issuer"`
	Authorize    string `json:"authorization_endpoint"`
	Token        string `json:"token_endpoint"`
	Registration string `json:"registration_endpoint"`
}

// authorizeClient runs the browser part of the client's OAuth flow and
// exchanges the code, like Claude Code does.
func authorizeClient(t *testing.T, meta asMeta, clientID string, cb *callbackServer, resource string) clientTokens {
	t.Helper()
	code, verifier := authorizeCode(t, meta, clientID, cb, resource)
	tok := tokenPost(t, meta.Token, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {cb.url},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	if tok.status != 200 || tok.Access == "" || tok.Refresh == "" {
		t.Fatalf("token exchange: %+v", tok)
	}
	return tok
}

// authorizeCode runs the browser part and returns the code and verifier.
func authorizeCode(t *testing.T, meta asMeta, clientID string, cb *callbackServer, resource string) (string, string) {
	t.Helper()
	verifier := randomID(32)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {cb.url},
		"state":                 {"st-1"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
	}
	browse(t, meta.Authorize+"?"+q.Encode())
	var got url.Values
	select {
	case got = <-cb.queries:
	case <-time.After(5 * time.Second):
		t.Fatal("the client callback was never called")
	}
	if got.Get("state") != "st-1" || got.Get("code") == "" || got.Get("iss") != meta.Issuer {
		t.Fatalf("bad callback: %v", got)
	}
	return got.Get("code"), verifier
}

func revokeUpstreamLogin(as *fakeAS, gw *Gateway, secret string) {
	as.mu.Lock()
	as.refresh, as.access = map[string]bool{}, map[string]bool{}
	as.mu.Unlock()
	gw.secrets.Invalidate(secret)
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// --- client_auth: oauth ----------------------------------------------------

func TestClientOAuthRunsUpstreamLoginInsideClientFlow(t *testing.T) {
	as := newFakeAS(t)
	res := mcpResource(t, as)
	dir := t.TempDir()
	store := filepath.Join(dir, "ww.json")
	gw, base := startGateway(t, fmt.Sprintf(`
client_oauth:
  key_file: %q
secrets:
  ww: {oauth: {server: watchword, token_store: %q}}
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
    client_auth: oauth
`, filepath.Join(dir, "client-oauth.key"), store, res.URL+"/mcp"))
	gw.cfg.Secrets["ww"].OAuth.RedirectURI = base + "/oauth/callback"
	mcpURL := base + "/mcp/watchword"

	// 1. Without a token the client is challenged with the gateway's own
	// metadata (never the upstream's).
	r := postRPC(t, mcpURL, "", "", initBody(false))
	wantMeta := base + "/.well-known/oauth-protected-resource/mcp/watchword"
	if r.status != 401 || !strings.Contains(r.header.Get("WWW-Authenticate"), `resource_metadata="`+wantMeta+`"`) {
		t.Fatalf("want 401 challenge for %s, got HTTP %d %q", wantMeta, r.status, r.header.Get("WWW-Authenticate"))
	}

	// 2. Discovery, as an MCP client does it.
	var prm struct {
		Resource string   `json:"resource"`
		AS       []string `json:"authorization_servers"`
	}
	getJSON(t, wantMeta, &prm)
	if prm.Resource != mcpURL || len(prm.AS) != 1 || prm.AS[0] != base {
		t.Fatalf("protected resource metadata: %+v", prm)
	}
	var meta asMeta
	getJSON(t, base+"/.well-known/oauth-authorization-server", &meta)
	if meta.Issuer != base || meta.Token != base+"/oauth/client/token" {
		t.Fatalf("authorization server metadata: %+v", meta)
	}

	// 3. Dynamic registration: loopback redirect URIs only.
	reg := func(redirect string) (int, string) {
		resp, err := http.Post(meta.Registration, "application/json", strings.NewReader(`{"client_name":"Claude Code","redirect_uris":["`+redirect+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			ClientID string `json:"client_id"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.ClientID
	}
	if code, _ := reg("https://evil.example/cb"); code != 400 {
		t.Errorf("non-loopback redirect URI registered (HTTP %d)", code)
	}
	cb := newCallbackServer(t)
	code, clientID := reg(cb.url)
	if code != 201 || clientID == "" {
		t.Fatalf("registration: HTTP %d", code)
	}

	// 4. Authorization: the upstream login happens inside the same browser flow.
	tok := authorizeClient(t, meta, clientID, cb, mcpURL)
	if _, err := os.Stat(store); err != nil {
		t.Fatalf("upstream login did not store tokens: %v", err)
	}

	// A code is bound to its PKCE verifier and usable once.
	code2, verifier2 := authorizeCode(t, meta, clientID, cb, mcpURL)
	exchange := func(verifier string) clientTokens {
		return tokenPost(t, meta.Token, url.Values{"grant_type": {"authorization_code"}, "code": {code2}, "redirect_uri": {cb.url}, "client_id": {clientID}, "code_verifier": {verifier}})
	}
	if bad := exchange(verifier2 + "x"); bad.Error != "invalid_grant" {
		t.Errorf("wrong PKCE verifier accepted: %+v", bad)
	}
	if again := exchange(verifier2); again.Error != "invalid_grant" {
		t.Errorf("authorization code reused: %+v", again)
	}

	// 5. The gateway token opens the endpoint; the upstream gets the upstream token.
	sid := openSession(t, mcpURL, tok.Access, initBody(false))
	if r := postRPC(t, mcpURL, tok.Access, sid, toolsListBody); !strings.Contains(r.body, "download_file") {
		t.Fatalf("tools/list through the gateway: HTTP %d %s", r.status, r.body)
	}
	if r := postRPC(t, mcpURL, tok.Access+"x", sid, toolsListBody); r.status != 401 || !strings.Contains(r.header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("tampered token: HTTP %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}

	// 6. Refresh grant.
	tok2 := tokenPost(t, meta.Token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {clientID}})
	if tok2.status != 200 || tok2.Access == "" {
		t.Fatalf("refresh: %+v", tok2)
	}

	// 7. The upstream refresh token dies: the client is challenged, its
	// refresh fails, and a new authorization runs the upstream login again.
	revokeUpstreamLogin(as, gw, "ww")
	if r := postRPC(t, mcpURL, tok2.Access, sid, toolsListBody); r.status != 401 || !strings.Contains(r.header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("want 401 challenge while the upstream login is missing, got HTTP %d %s", r.status, r.body)
	}
	if bad := tokenPost(t, meta.Token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok2.Refresh}, "client_id": {clientID}}); bad.Error != "invalid_grant" || !strings.Contains(bad.Desc, "upstream login required") {
		t.Fatalf("refresh while the upstream login is missing: %+v", bad)
	}
	tok3 := authorizeClient(t, meta, clientID, cb, mcpURL)
	sid = openSession(t, mcpURL, tok3.Access, initBody(false))
	if r := postRPC(t, mcpURL, tok3.Access, sid, toolsListBody); !strings.Contains(r.body, "download_file") {
		t.Fatalf("after re-authorization: HTTP %d %s", r.status, r.body)
	}

	// Client tokens survive a gateway restart: same key file, new process.
	cfg2, err := ParseConfig([]byte(fmt.Sprintf(`
client_oauth: {key_file: %q}
secrets: {ww: {oauth: {server: watchword, token_store: %q}}}
servers: {watchword: {url: %q, headers: {Authorization: "Bearer ${secret:ww}"}, client_auth: oauth}}
`, filepath.Join(dir, "client-oauth.key"), store, res.URL+"/mcp")), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp/watchword", nil)
	req.Header.Set("Authorization", "Bearer "+tok3.Access)
	gw2 := New(cfg2, testLogger())
	if ok, _ := gw2.clients.verify(req, gw2.servers["watchword"]); !ok {
		t.Error("client token rejected after restart with the same key file")
	}
}

// --- login_prompt ------------------------------------------------------------

func TestLoginPromptErrorAndElicitation(t *testing.T) {
	as := newFakeAS(t)
	res := mcpResource(t, as)
	store := filepath.Join(t.TempDir(), "ww.json")
	gw, base := startGateway(t, fmt.Sprintf(`
secrets:
  ww: {oauth: {server: ww_auto, token_store: %q}}
servers:
  ww_auto:
    url: %[2]q
    headers: {Authorization: "Bearer ${secret:ww}"}
  ww_err:
    url: %[2]q
    headers: {Authorization: "Bearer ${secret:ww}"}
    login_prompt: error
`, store, res.URL+"/mcp"))
	gw.cfg.Secrets["ww"].OAuth.RedirectURI = base + "/oauth/callback"
	loginURL := base + "/oauth/login/ww"

	// Connect without a login: the initialize error carries the real link
	// (Claude Code shows it in `claude mcp list`), and no OAuth challenge.
	r := postRPC(t, base+"/mcp/ww_auto", "", "", initBody(true))
	if r.header.Get("WWW-Authenticate") != "" || r.status != 200 {
		t.Fatalf("connect without login: HTTP %d, WWW-Authenticate %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	if msg, _ := r.rpcError(t)["message"].(string); !strings.Contains(msg, loginURL) || !strings.Contains(msg, "watchword-gateway login ww") {
		t.Fatalf("initialize error lacks the login link: %q", msg)
	}

	// Log in through the link; open sessions that declare URL elicitation.
	if resp := browse(t, loginURL); resp.StatusCode != 200 {
		t.Fatalf("login: HTTP %d", resp.StatusCode)
	}
	sidAuto := openSession(t, base+"/mcp/ww_auto", "", initBody(true))
	sidErr := openSession(t, base+"/mcp/ww_err", "", initBody(true))

	revokeUpstreamLogin(as, gw, "ww")

	// auto + a client with URL elicitation: -32042 with the login link.
	e := postRPC(t, base+"/mcp/ww_auto", "", sidAuto, toolsCallBody).rpcError(t)
	if code, _ := e["code"].(float64); int(code) != codeURLElicitationRequired {
		t.Fatalf("want -32042, got %v", e)
	}
	els, _ := e["data"].(map[string]any)["elicitations"].([]any)
	if len(els) != 1 {
		t.Fatalf("elicitations: %v", e["data"])
	}
	el := els[0].(map[string]any)
	eid, _ := el["elicitationId"].(string)
	if el["mode"] != "url" || el["url"] != loginURL || eid == "" {
		t.Fatalf("elicitation: %v", el)
	}

	// login_prompt: error answers with a plain error even though the client could elicit.
	e = postRPC(t, base+"/mcp/ww_err", "", sidErr, toolsCallBody).rpcError(t)
	if code, _ := e["code"].(float64); int(code) != codeGatewayError || !strings.Contains(e["message"].(string), loginURL) {
		t.Fatalf("error mode: %v", e)
	}

	// After the login the client gets notifications/elicitation/complete
	// and requests go through again.
	browse(t, loginURL)
	waitFor(t, func() bool { return !anyPendingElicitations(gw) })
	r = postRPC(t, base+"/mcp/ww_auto", "", sidAuto, toolsListBody)
	if !strings.Contains(r.body, "notifications/elicitation/complete") || !strings.Contains(r.body, eid) || !strings.Contains(r.body, "download_file") {
		t.Fatalf("after login: %s", r.body)
	}
}

func anyPendingElicitations(gw *Gateway) bool {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	for _, s := range gw.sessions {
		if s.hasPendingElicitations() {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStdioFrontendLoginPrompt(t *testing.T) {
	as := newFakeAS(t)
	res := mcpResource(t, as)
	port := freePort(t)
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
secrets:
  ww: {oauth: {server: watchword, token_store: %q, redirect_uri: "http://127.0.0.1:%d/oauth/callback"}}
servers:
  watchword: {url: %q, headers: {Authorization: "Bearer ${secret:ww}"}}
`, filepath.Join(t.TempDir(), "ww.json"), port, res.URL+"/mcp")), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	gw := New(cfg, testLogger())
	send, recv, closeIn := runStdio(t, gw)

	// Connect without a login: CLI hint; no link, because nothing serves
	// the redirect address and the process may exit right after.
	send(initBody(true))
	m := recv()
	msg, _ := m["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, "watchword-gateway login ww") || strings.Contains(msg, "/oauth/login/") {
		t.Fatalf("stdio connect without login: %v", m)
	}

	// Log in from the CLI side (as `watchword-gateway login` would).
	as.mu.Lock()
	as.access["at-seed"], as.refresh["rt-seed"] = true, true
	as.mu.Unlock()
	if err := gw.secrets.OAuth("ww").storeLogin(&tokenSet{AccessToken: "at-seed", RefreshToken: "rt-seed", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	send(initBody(true))
	if m := recv(); m["result"] == nil {
		t.Fatalf("initialize after login: %v", m)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	// The refresh token dies mid-session: URL elicitation with a link the
	// stdio process serves itself.
	revokeUpstreamLogin(as, gw, "ww")
	send(toolsCallBody)
	m = recv()
	e, _ := m["error"].(map[string]any)
	if code, _ := e["code"].(float64); int(code) != codeURLElicitationRequired {
		t.Fatalf("want -32042, got %v", m)
	}
	el := e["data"].(map[string]any)["elicitations"].([]any)[0].(map[string]any)
	link := fmt.Sprintf("http://127.0.0.1:%d/oauth/login/ww", port)
	if el["url"] != link {
		t.Fatalf("elicitation url %v, want %s", el["url"], link)
	}
	if resp := browse(t, link); resp.StatusCode != 200 {
		t.Fatalf("login through the stdio process: HTTP %d", resp.StatusCode)
	}
	m = recv()
	if m["method"] != "notifications/elicitation/complete" || m["params"].(map[string]any)["elicitationId"] != el["elicitationId"] {
		t.Fatalf("want elicitation/complete, got %v", m)
	}
	send(toolsListBody)
	if m := recv(); m["result"] == nil {
		t.Fatalf("tools/list after login: %v", m)
	}
	closeIn()
}

// runStdio runs gw.RunStdio on pipes and returns line-oriented helpers.
func runStdio(t *testing.T, gw *Gateway) (send func(string), recv func() map[string]any, closeIn func()) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gw.RunStdio(ctx, "", inR, outW) }()
	lines := make(chan map[string]any, 16)
	go func() {
		dec := json.NewDecoder(outR)
		for {
			var m map[string]any
			if dec.Decode(&m) != nil {
				return
			}
			lines <- m
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("RunStdio did not return")
		}
	})
	send = func(s string) {
		if _, err := io.WriteString(inW, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	recv = func() map[string]any {
		select {
		case m := <-lines:
			return m
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for stdout")
			return nil
		}
	}
	return send, recv, func() { _ = inW.Close() }
}

// --- config and guards -------------------------------------------------------

func TestClientAuthConfigValidation(t *testing.T) {
	cases := map[string]string{
		"client_auth local_token needs local_token": `servers: {a: {url: "http://x/mcp", client_auth: local_token}}`,
		"client_auth must be":                       `servers: {a: {url: "http://x/mcp", client_auth: magic}}`,
		"login_prompt challenge needs client_auth":  `servers: {a: {url: "http://x/mcp", login_prompt: challenge}}`,
		"login_prompt must be":                      `servers: {a: {url: "http://x/mcp", login_prompt: popup}}`,
	}
	for want, y := range cases {
		if _, err := ParseConfig([]byte(y), Overrides{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	cfg, err := ParseConfig([]byte(`
local_token: "${secret:t}"
secrets: {t: {value: x}}
servers:
  a: {url: "http://x/mcp"}
  b: {url: "http://x/mcp", client_auth: none}
`), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Servers["a"].ClientAuth != "local_token" || cfg.Servers["b"].ClientAuth != "none" || cfg.Servers["a"].LoginPrompt != "auto" {
		t.Errorf("defaults: a=%s/%s b=%s", cfg.Servers["a"].ClientAuth, cfg.Servers["a"].LoginPrompt, cfg.Servers["b"].ClientAuth)
	}
}

func TestClientOAuthEndpointsRefuseBrowsers(t *testing.T) {
	_, base := startGateway(t, fmt.Sprintf(`
client_oauth: {key_file: %q}
servers: {a: {url: "http://127.0.0.1:1/mcp", client_auth: oauth}}
`, filepath.Join(t.TempDir(), "k")))
	req, _ := http.NewRequest(http.MethodPost, base+"/oauth/client/register", strings.NewReader(`{"redirect_uris":["http://127.0.0.1:9/cb"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin registration: HTTP %d, want 403", resp.StatusCode)
	}
	// A form POST (no preflight in browsers) is refused, too.
	resp, err = http.Post(base+"/oauth/client/register", "text/plain", strings.NewReader(`{"redirect_uris":["http://127.0.0.1:9/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("text/plain registration: HTTP %d, want 400", resp.StatusCode)
	}
}
