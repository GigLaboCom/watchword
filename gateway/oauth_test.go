package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAS is a minimal OAuth authorization server: discovery, dynamic client
// registration, authorization code + PKCE, refresh with rotation.
type fakeAS struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	clients    map[string]bool
	codes      map[string]string // code -> code_challenge
	refresh    map[string]bool   // valid refresh tokens
	access     map[string]bool   // valid access tokens
	refreshes  int
	n          int
	ttlSeconds int
}

func newFakeAS(t *testing.T) *fakeAS {
	a := &fakeAS{t: t, clients: map[string]bool{}, codes: map[string]string{}, refresh: map[string]bool{}, access: map[string]bool{}, ttlSeconds: 3600}
	mux := http.NewServeMux()
	a.srv = httptest.NewServer(mux)
	t.Cleanup(a.srv.Close)
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 a.srv.URL,
			"authorization_endpoint": a.srv.URL + "/authorize",
			"token_endpoint":         a.srv.URL + "/token",
			"registration_endpoint":  a.srv.URL + "/register",
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.n++
		id := fmt.Sprintf("client-%d", a.n)
		a.clients[id] = true
		a.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"client_id": id})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		a.mu.Lock()
		ok := a.clients[q.Get("client_id")]
		a.n++
		code := fmt.Sprintf("code-%d", a.n)
		a.codes[code] = q.Get("code_challenge")
		a.mu.Unlock()
		if !ok || q.Get("code_challenge_method") != "S256" || q.Get("resource") == "" {
			http.Error(w, "bad authorize request", 400)
			return
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.mu.Lock()
		defer a.mu.Unlock()
		fail := func(code string) {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			ch, ok := a.codes[r.Form.Get("code")]
			delete(a.codes, r.Form.Get("code"))
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != ch {
				fail("invalid_grant")
				return
			}
		case "refresh_token":
			if !a.refresh[r.Form.Get("refresh_token")] {
				fail("invalid_grant")
				return
			}
			delete(a.refresh, r.Form.Get("refresh_token")) // rotation: old one is dead
			a.refreshes++
		default:
			fail("unsupported_grant_type")
			return
		}
		a.n++
		at, rt := fmt.Sprintf("at-%d", a.n), fmt.Sprintf("rt-%d", a.n)
		a.access[at], a.refresh[rt] = true, true
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": at, "refresh_token": rt, "token_type": "Bearer", "expires_in": a.ttlSeconds})
	})
	return a
}

func (a *fakeAS) validAccess(tok string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.access[tok]
}

func (a *fakeAS) revokeAllAccess() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.access = map[string]bool{}
}

// mcpResource serves RFC 9728 metadata and an MCP endpoint that only checks
// the bearer token against the fake AS.
func mcpResource(t *testing.T, as *fakeAS) *httptest.Server {
	var srv *httptest.Server
	inner := newWatchwordMCP("http://unused")
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL, "authorization_servers": []string{as.srv.URL}})
			return
		}
		if !as.validAccess(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOAuthLoginRefreshAndRotation(t *testing.T) {
	as := newFakeAS(t)
	res := mcpResource(t, as)
	store := filepath.Join(t.TempDir(), "tokens", "ww.json")

	gw, base := startGateway(t, fmt.Sprintf(`
secrets:
  ww:
    oauth:
      server: watchword
      scopes: [watchword:read, offline_access]
      token_store: %q
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
`, store, res.URL+"/mcp"))
	// Redirect to this test gateway's own callback.
	gw.cfg.Secrets["ww"].OAuth.RedirectURI = base + "/oauth/callback"

	// Before login: the error tells the user what to run, no OAuth challenge leaks.
	c, err := clientNoInit(base + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initialize(c); err == nil || !strings.Contains(err.Error(), "watchword-gateway login ww") {
		t.Fatalf("expected login hint, got %v", err)
	}

	// Browser login through the gateway's own endpoints.
	resp, err := http.Get(base + "/oauth/login/ww")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login flow ended with HTTP %d", resp.StatusCode)
	}
	st, err := os.Stat(store)
	if err != nil {
		t.Fatalf("token store not written: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("token store mode %v, want 0600", st.Mode().Perm())
	}

	cl := connect(t, base+"/mcp/watchword")
	callText(t, cl, "download_file", map[string]any{"word": "a"})

	// Upstream revokes access tokens: gateway refreshes on 401 and retries.
	as.revokeAllAccess()
	callText(t, cl, "download_file", map[string]any{"word": "b"})

	// Proactive refresh: an access token about to expire is refreshed before use.
	p := gw.secrets.OAuth("ww")
	p.mu.Lock()
	p.tok.ExpiresAt = time.Now().Add(10 * time.Second) // inside refresh_skew (60s)
	p.mu.Unlock()
	callText(t, cl, "download_file", map[string]any{"word": "c"})

	as.mu.Lock()
	refreshes := as.refreshes
	as.mu.Unlock()
	if refreshes != 2 {
		t.Errorf("refreshes = %d, want 2", refreshes)
	}

	// The rotated refresh token is on disk, the old ones are dead.
	b, _ := os.ReadFile(store)
	var ts tokenSet
	_ = json.Unmarshal(b, &ts)
	as.mu.Lock()
	valid := as.refresh[ts.RefreshToken]
	as.mu.Unlock()
	if !valid || ts.ClientID == "" {
		t.Errorf("token store holds a dead refresh token or no client id: %+v", ts)
	}
}

func TestOAuthSecondProcessReusesRotatedToken(t *testing.T) {
	// Two gateway processes (e.g. two `stdio` gateways spawned by two
	// Claude Code sessions) share one token store. After process A rotates
	// the refresh token, process B must pick up A's tokens instead of using
	// its stale refresh token (which the server would reject).
	as := newFakeAS(t)
	res := mcpResource(t, as)
	store := filepath.Join(t.TempDir(), "ww.json")
	cfgYAML := fmt.Sprintf(`
secrets:
  ww: {oauth: {server: watchword, token_store: %q}}
servers:
  watchword: {url: %q, headers: {Authorization: "Bearer ${secret:ww}"}}
`, store, res.URL+"/mcp")
	cfg1, _ := ParseConfig([]byte(cfgYAML), Overrides{})
	cfg2, _ := ParseConfig([]byte(cfgYAML), Overrides{})
	a := NewSecrets(cfg1, testLogger())
	b := NewSecrets(cfg2, testLogger())

	// Seed a login: register a client and store tokens as a login would.
	as.mu.Lock()
	as.clients["seed"] = true
	as.access["at-seed"], as.refresh["rt-seed"] = true, true
	as.mu.Unlock()
	if err := a.OAuth("ww").storeLogin(&tokenSet{AccessToken: "at-seed", RefreshToken: "rt-seed", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if v, _ := b.Get(ctx, "ww"); v != "at-seed" {
		t.Fatalf("B initial token %q", v)
	}
	a.Invalidate("ww")
	va, err := a.Get(ctx, "ww")
	if err != nil {
		t.Fatal(err)
	}
	b.Invalidate("ww") // B gets a 401 for at-seed, too
	vb, err := b.Get(ctx, "ww")
	if err != nil {
		t.Fatalf("B failed to reuse A's rotated tokens: %v", err)
	}
	if va != vb {
		t.Errorf("A=%q B=%q: B refreshed again instead of reusing A's token", va, vb)
	}
}

func clientNoInit(url string) (*mcpClient, error) { return &mcpClient{url: url}, nil }

// mcpClient is a raw JSON-RPC client used where we need the error text.
type mcpClient struct{ url string }

func initialize(c *mcpClient) (map[string]any, error) {
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, _ := http.NewRequest(http.MethodPost, c.url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.Header.Get("WWW-Authenticate") != "" {
		return nil, fmt.Errorf("gateway leaked WWW-Authenticate: %s", resp.Header.Get("WWW-Authenticate"))
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, err
	}
	if e, ok := m["error"].(map[string]any); ok {
		return nil, fmt.Errorf("%v", e["message"])
	}
	return m, nil
}
