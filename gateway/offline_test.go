package gateway

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	initializedBody = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	listChanged     = "notifications/tools/list_changed"
)

// switchable is an upstream at a fixed address that can really be away
// (connection refused), hang, or answer with a status.
type switchable struct {
	t     *testing.T
	addr  string
	inner http.Handler
	srv   *httptest.Server

	status      atomic.Int32 // answer everything with this status when set
	hold        atomic.Value // chan struct{}: initialize waits for it
	inits       atomic.Int32
	initialized atomic.Int32
	calls       atomic.Int32
}

func newSwitchable(t *testing.T, inner http.Handler) *switchable {
	s := &switchable{t: t, inner: inner}
	s.hold.Store(closedChan())
	s.up()
	t.Cleanup(s.down)
	return s
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func (s *switchable) url() string { return "http://" + s.addr + "/mcp" }

func (s *switchable) up() {
	s.t.Helper()
	addr := s.addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.t.Fatal(err)
	}
	s.addr = ln.Addr().String()
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := s.status.Load(); code != 0 {
			http.Error(w, "not now", int(code))
			return
		}
		if r.Method == http.MethodPost {
			var body json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&body)
			m, _ := classify(body)
			switch m.Method {
			case "initialize":
				s.inits.Add(1)
				select {
				case <-s.hold.Load().(chan struct{}):
				case <-r.Context().Done():
					return
				}
			case "notifications/initialized":
				s.initialized.Add(1)
			case "tools/call":
				s.calls.Add(1)
			}
			r.Body = readCloser(body)
		}
		s.inner.ServeHTTP(w, r)
	}))
	_ = s.srv.Listener.Close()
	s.srv.Listener = ln
	s.srv.Start()
}

func (s *switchable) down() {
	if s.srv != nil {
		s.srv.CloseClientConnections()
		s.srv.Close()
		s.srv = nil
	}
}

type nopReadCloser struct{ *strings.Reader }

func (nopReadCloser) Close() error { return nil }

func readCloser(b []byte) nopReadCloser { return nopReadCloser{strings.NewReader(string(b))} }

// stdioGateway is a new process, as far as the gateway can tell.
func stdioGateway(t *testing.T, cfgYAML string) (send func(string), recv func() map[string]any, closeIn func()) {
	t.Helper()
	cfg, err := ParseConfig([]byte(cfgYAML), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	return runStdio(t, New(cfg, testLogger()))
}

// remember runs one good session, after which the cache can be used.
func remember(t *testing.T, cfgYAML string) []any {
	t.Helper()
	send, recv, closeIn := stdioGateway(t, cfgYAML)
	defer closeIn()
	send(initBody(true))
	if m := recv(); m["result"] == nil {
		t.Fatalf("first initialize: %v", m)
	}
	send(initializedBody)
	send(toolsListBody)
	return toolsOf(t, recv())
}

func toolsOf(t *testing.T, m map[string]any) []any {
	t.Helper()
	r, _ := m["result"].(map[string]any)
	tools, _ := r["tools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("no tools in %v", m)
	}
	return tools
}

func errorText(t *testing.T, m map[string]any) string {
	t.Helper()
	e, _ := m["error"].(map[string]any)
	if e == nil {
		t.Fatalf("want an error, got %v", m)
	}
	return e["message"].(string)
}

func call(id int) string {
	return strings.Replace(toolsCallBody, `"id":3`, fmt.Sprintf(`"id":%d`, id), 1)
}

func offlineYAML(url string, cacheDir string, more string) string {
	return fmt.Sprintf(`
stdio: {cache_dir: %q%s}
servers:
  watchword: {url: %q, files: {rewrite: true}}
`, cacheDir, more, url)
}

func TestStdioStartsWhileUpstreamIsDown(t *testing.T) {
	up := newSwitchable(t, newWatchwordMCP("http://unused"))
	cfg := offlineYAML(up.url(), t.TempDir(), "")

	// Nothing is remembered yet: the client must see why it cannot start.
	up.down()
	send, recv, closeIn := stdioGateway(t, cfg)
	send(initBody(true))
	if text := errorText(t, recv()); !strings.Contains(text, "connection refused") {
		t.Fatalf("first start: %s", text)
	}
	closeIn()

	up.up()
	online := remember(t, cfg)
	up.down()
	inits := up.inits.Load()

	send, recv, closeIn = stdioGateway(t, cfg)
	defer closeIn()
	send(initBody(true))
	m := recv()
	r, _ := m["result"].(map[string]any)
	if r == nil || m["id"].(float64) != 1 {
		t.Fatalf("offline initialize: %v", m)
	}
	if name := r["serverInfo"].(map[string]any)["name"]; name != "fake-watchword" {
		t.Errorf("serverInfo.name = %v", name)
	}
	if r["capabilities"].(map[string]any)["tools"].(map[string]any)["listChanged"] != true {
		t.Errorf("offline initialize must announce tools.listChanged: %v", r)
	}
	send(initializedBody)
	send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if m := recv(); m["result"] == nil {
		t.Errorf("offline ping: %v", m)
	}
	send(toolsListBody)
	offline := toolsOf(t, recv())
	if got, want := mustJSON(offline), mustJSON(online); got != want {
		t.Errorf("remembered tools differ (descriptions rewritten?)\n got %s\nwant %s", got, want)
	}
	send(call(3))
	if text := errorText(t, recv()); !strings.Contains(text, "connection refused") || !strings.Contains(text, "Nothing was sent") {
		t.Errorf("offline call: %s", text)
	}

	// The upstream comes back: the same process goes on, and the client is
	// told to ask for the tools again.
	up.up()
	send(call(4))
	if m := recv(); m["method"] != listChanged {
		t.Fatalf("want list_changed first, got %v", m)
	}
	m = recv()
	if m["id"].(float64) != 4 || !strings.Contains(mustJSON(m["result"]), "/f/") {
		t.Fatalf("call after reconnect: %v", m)
	}
	send(toolsListBody)
	toolsOf(t, recv())
	if got := up.inits.Load() - inits; got != 1 {
		t.Errorf("reconnect sent %d initialize requests, want 1", got)
	}
	if up.initialized.Load() != 2 {
		t.Errorf("upstream got %d initialized notifications, want 2 (one per session)", up.initialized.Load())
	}
	if up.calls.Load() != 1 {
		t.Errorf("upstream got %d calls, want 1: a failed call must not be repeated", up.calls.Load())
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestStdioOfflineStartByReason(t *testing.T) {
	up := newSwitchable(t, newWatchwordMCP("http://unused"))
	cfg := offlineYAML(up.url(), t.TempDir(), "")
	remember(t, cfg)
	for status, offline := range map[int]bool{
		503: true, 502: true, 429: true, // passes by itself
		401: false, 403: false, 404: false, // somebody has to fix the config
	} {
		up.status.Store(int32(status))
		send, recv, closeIn := stdioGateway(t, cfg)
		send(initBody(false))
		m := recv()
		if offline && m["result"] == nil {
			t.Errorf("HTTP %d: want an offline start, got %v", status, m)
		}
		if !offline && !strings.Contains(errorText(t, m), fmt.Sprintf("HTTP %d", status)) {
			t.Errorf("HTTP %d: want the reason, got %v", status, m)
		}
		closeIn()
	}
}

// A secret that cannot be read is a mistake in the setup, also when the
// tools are remembered.
func TestStdioDoesNotStartOfflineWithoutItsSecret(t *testing.T) {
	up := newSwitchable(t, newWatchwordMCP("http://unused"))
	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	writeFile(t, file, "x")
	cfg := fmt.Sprintf(`
stdio: {cache_dir: %q}
secrets: {ww: {file: %q}}
servers:
  watchword: {url: %q, headers: {Authorization: "Bearer ${secret:ww}"}}
`, dir, file, up.url())
	remember(t, cfg)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	send, recv, closeIn := stdioGateway(t, cfg)
	defer closeIn()
	send(initBody(false))
	if text := errorText(t, recv()); !strings.Contains(text, file) {
		t.Errorf("want the missing file named, got: %s", text)
	}
}

// A server that hangs must not hold up the client's start, and the attempt
// goes on: its success is announced without any call.
func TestStdioOfflineStartWhenUpstreamHangs(t *testing.T) {
	up := newSwitchable(t, newWatchwordMCP("http://unused"))
	cfg := offlineYAML(up.url(), t.TempDir(), ", connect_timeout: 150ms")
	remember(t, cfg)

	hold := make(chan struct{})
	up.hold.Store(hold)
	before := up.inits.Load()
	send, recv, closeIn := stdioGateway(t, cfg)
	defer closeIn()
	start := time.Now()
	send(initBody(true))
	if m := recv(); m["result"] == nil {
		t.Fatalf("initialize: %v", m)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("start took %s", d)
	}
	send(initializedBody)
	send(call(10))
	send(call(11))
	send(call(12))
	for range 3 {
		if text := errorText(t, recv()); !strings.Contains(text, "no answer yet after 150ms") {
			t.Errorf("call while hanging: %s", text)
		}
	}
	if got := up.inits.Load() - before; got != 1 {
		t.Errorf("%d connection attempts at once, want 1", got)
	}
	close(hold)
	if m := recv(); m["method"] != listChanged {
		t.Fatalf("want list_changed, got %v", m)
	}
	send(call(13))
	if m := recv(); m["id"].(float64) != 13 || m["result"] == nil {
		t.Fatalf("call after the attempt succeeded: %v", m)
	}
	if up.calls.Load() != 1 {
		t.Errorf("upstream got %d calls, want 1", up.calls.Load())
	}
}

func TestStdioOfflineStartPromptsForLoginOnCall(t *testing.T) {
	as := newFakeAS(t)
	res := mcpResource(t, as)
	port := freePort(t)
	dir := t.TempDir()
	store := filepath.Join(dir, "ww.json")
	yaml := fmt.Sprintf(`
stdio: {cache_dir: %q}
secrets:
  ww: {oauth: {server: watchword, token_store: %q, redirect_uri: "http://127.0.0.1:%d/oauth/callback"}}
servers:
  watchword: {url: %q, headers: {Authorization: "Bearer ${secret:ww}"}}
`, dir, store, port, res.URL+"/mcp")

	as.mu.Lock()
	as.access["at-seed"], as.refresh["rt-seed"] = true, true
	as.mu.Unlock()
	seed, _ := json.Marshal(tokenSet{AccessToken: "at-seed", RefreshToken: "rt-seed", ExpiresAt: time.Now().Add(time.Hour)})
	writeFile(t, store, string(seed))
	remember(t, yaml)

	// The login is gone before the next start.
	if err := os.Remove(store); err != nil {
		t.Fatal(err)
	}
	send, recv, closeIn := stdioGateway(t, yaml)
	defer closeIn()
	send(initBody(true))
	if m := recv(); m["result"] == nil {
		t.Fatalf("initialize without a login: %v", m)
	}
	send(initializedBody)
	send(toolsListBody)
	toolsOf(t, recv()) // no prompt yet: nobody has called anything

	send(call(3))
	m := recv()
	e, _ := m["error"].(map[string]any)
	if code, _ := e["code"].(float64); int(code) != codeURLElicitationRequired {
		t.Fatalf("want -32042, got %v", m)
	}
	link := e["data"].(map[string]any)["elicitations"].([]any)[0].(map[string]any)["url"].(string)
	if resp := browse(t, link); resp.StatusCode != 200 {
		t.Fatalf("login page: HTTP %d", resp.StatusCode)
	}
	if m := recv(); m["method"] != "notifications/elicitation/complete" {
		t.Fatalf("want elicitation/complete, got %v", m)
	}
	send(call(4))
	if m := recv(); m["method"] != listChanged {
		t.Fatalf("want list_changed, got %v", m)
	}
	if m := recv(); m["id"].(float64) != 4 || m["result"] == nil {
		t.Fatalf("call after login: %v", m)
	}
}

func TestStdioOfflineStartLimits(t *testing.T) {
	up := newSwitchable(t, newWatchwordMCP("http://unused"))
	other := newSwitchable(t, newWatchwordMCP("http://unused"))
	dir := t.TempDir()
	remember(t, offlineYAML(up.url(), dir, ""))
	up.down()
	other.down()
	for name, cfg := range map[string]string{
		"offline_start: false":             offlineYAML(up.url(), dir, ", offline_start: false"),
		"another server of the same name":  offlineYAML(other.url(), dir, ""),
		"a cache dir that cannot be a dir": offlineYAML(up.url(), "/dev/null/x", ""),
	} {
		send, recv, closeIn := stdioGateway(t, cfg)
		send(initBody(false))
		if text := errorText(t, recv()); !strings.Contains(text, "connection refused") {
			t.Errorf("%s: %s", name, text)
		}
		closeIn()
	}
}

func TestReplyCacheFile(t *testing.T) {
	rt := newServerRuntime("ww", &ServerConfig{Type: "http", URL: "https://x/mcp", MaxSessions: 1}, NewSecrets(&Config{}, testLogger()), testLogger())
	on := true
	cfg := StdioFrontendConfig{OfflineStart: &on, CacheDir: filepath.Join(t.TempDir(), "sub")}
	open := func() *replyCache { return openReplyCache(cfg, rt) }

	c := open()
	list := rpcMsg{Method: "tools/list"}
	c.noteList(list, json.RawMessage(`{"tools":[{"name":"a"}]}`))
	if c.usable() || open().usable() {
		t.Error("usable without an initialize result")
	}
	c.noteInitialize(json.RawMessage(`{"protocolVersion":"2025-06-18"}`))
	if got := open(); !got.usable() || got.protocol() != "2025-06-18" {
		t.Error("not usable after both answers")
	}
	for path, want := range map[string]os.FileMode{c.path: 0o600, filepath.Dir(c.path): 0o700} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v (%v)", path, st.Mode().Perm(), want, err)
		}
	}

	// One page of several is not a list.
	c.noteList(list, json.RawMessage(`{"tools":[{"name":"b"}],"nextCursor":"2"}`))
	c.noteList(rpcMsg{Method: "tools/list", Params: json.RawMessage(`{"cursor":"2"}`)}, json.RawMessage(`{"tools":[{"name":"c"}]}`))
	c.noteList(rpcMsg{Method: "tools/call"}, json.RawMessage(`{"content":"private"}`))
	if got := string(open().list("tools/list")); got != `{"tools":[{"name":"a"}]}` {
		t.Errorf("list = %s", got)
	}
	if b, _ := os.ReadFile(c.path); strings.Contains(string(b), "private") {
		t.Error("the result of a call was written to the cache")
	}

	for _, broken := range []string{"", "{", `{"v":99,"initialize":{},"lists":{"tools/list":{}}}`} {
		writeFile(t, c.path, broken)
		if open().usable() {
			t.Errorf("usable with %q", broken)
		}
	}
}
