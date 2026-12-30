package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// The test binary doubles as a stdio MCP server for the stdio upstream tests.
func TestMain(m *testing.M) {
	if os.Getenv("GW_TEST_STDIO_SERVER") == "1" {
		s := server.NewMCPServer("stdio-helper", "1.0.0")
		s.AddTool(mcp.NewTool("env", mcp.WithString("name", mcp.Required())),
			func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(os.Getenv(req.GetString("name", ""))), nil
			})
		s.AddTool(mcp.NewTool("pid"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(strconv.Itoa(os.Getpid())), nil
		})
		_ = server.ServeStdio(s)
		return
	}
	// The stdio frontend remembers upstream answers in the user's cache dir.
	home, err := os.MkdirTemp("", "watchword-gateway-test")
	if err != nil {
		panic(err)
	}
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		_ = os.Setenv(k, home)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- fake S3 -------------------------------------------------------------

type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	ctype   map[string]string
	lastLen int64
	puts    int
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	f := &fakeS3{objects: map[string][]byte{}, ctype: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") != "sig" {
			http.Error(w, "<Error>SignatureDoesNotMatch</Error>", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			if r.ContentLength < 0 {
				http.Error(w, "<Error>MissingContentLength</Error>", http.StatusLengthRequired)
				return
			}
			b, _ := io.ReadAll(r.Body)
			f.objects[r.URL.Path] = b
			f.ctype[r.URL.Path] = r.Header.Get("Content-Type")
			f.lastLen = r.ContentLength
			f.puts++
		case http.MethodGet:
			b, ok := f.objects[r.URL.Path]
			if !ok {
				http.Error(w, "<Error>NoSuchKey</Error>", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", f.ctype[r.URL.Path])
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// --- fake Watchword upstream ----------------------------------------------

type fakeUpstream struct {
	srv       *httptest.Server
	handler   atomic.Value // http.Handler
	s3URL     string
	acceptTok atomic.Value // string
	mu        sync.Mutex
	seenAuth  []string
	unauth    int
	issued    map[string]bool // session ids issued since the last restart
	inits     int
}

func newWatchwordMCP(s3URL string) http.Handler {
	s := server.NewMCPServer("fake-watchword", "9.9.9")
	s.AddTool(mcp.NewTool("upload_file", mcp.WithDescription("Upload via S3 presigned URL (amazonaws.com)"),
		mcp.WithString("word", mcp.Required()), mcp.WithString("filename", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			b, _ := json.Marshal(map[string]any{
				"word": req.GetString("word", ""), "id": "e1",
				"upload_url":       s3URL + "/bucket/e1/" + req.GetString("filename", "") + "?X-Amz-Signature=sig",
				"proxy_upload_url": "https://watchword.example.com/ul?entry=e1&sig=x",
				"filename":         req.GetString("filename", ""), "content_type": "text/plain",
				"max_size_bytes": 1024, "hint": "curl -X PUT -T f 'https://bucket.s3.amazonaws.com/...'",
			})
			return mcp.NewToolResultText(string(b)), nil
		})
	s.AddTool(mcp.NewTool("download_file", mcp.WithString("word", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			b, _ := json.Marshal(map[string]any{
				"word": req.GetString("word", ""), "filename": "note.txt", "content_type": "text/plain",
				"download_url": s3URL + "/bucket/e1/note.txt?X-Amz-Signature=sig",
				"proxy_url":    "https://watchword.example.com/dl?entry=e1&sig=x",
				"hint":         "curl -o note.txt 'https://bucket.s3.amazonaws.com/...'",
			})
			return mcp.NewToolResultText(string(b)), nil
		})
	s.AddTool(mcp.NewTool("notify"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		srv := server.ServerFromContext(ctx)
		_ = srv.SendNotificationToClient(ctx, "notifications/message", map[string]any{"level": "info", "data": "working"})
		// mcp-go v0.45's streamable HTTP server can drop a notification sent
		// right before the result (its writer goroutine loses the race with
		// the response), so give it time to write the event first.
		time.Sleep(50 * time.Millisecond)
		return mcp.NewToolResultText("done"), nil
	})
	return server.NewStreamableHTTPServer(s)
}

func newFakeUpstream(t *testing.T, s3URL string) *fakeUpstream {
	u := &fakeUpstream{s3URL: s3URL, issued: map[string]bool{}}
	u.handler.Store(newWatchwordMCP(s3URL))
	u.acceptTok.Store("good-token")
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		u.mu.Lock()
		u.seenAuth = append(u.seenAuth, auth)
		u.mu.Unlock()
		if auth != "Bearer "+u.acceptTok.Load().(string) {
			u.mu.Lock()
			u.unauth++
			u.mu.Unlock()
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://watchword.example.com/.well-known/oauth-protected-resource"`)
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		// Behave like a stateful server: unknown session ids get 404.
		// (mcp-go's default manager only checks the id format.)
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			u.mu.Lock()
			known := u.issued[sid]
			u.mu.Unlock()
			if !known {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}
		}
		u.handler.Load().(http.Handler).ServeHTTP(w, r)
		if sid := w.Header().Get("Mcp-Session-Id"); sid != "" && r.Header.Get("Mcp-Session-Id") == "" {
			u.mu.Lock()
			u.issued[sid] = true
			u.inits++
			u.mu.Unlock()
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// restart simulates an upstream redeploy: all sessions are forgotten.
func (u *fakeUpstream) restart() {
	u.mu.Lock()
	u.issued = map[string]bool{}
	u.mu.Unlock()
	u.handler.Store(newWatchwordMCP(u.s3URL))
}

// --- gateway helpers -------------------------------------------------------

func startGateway(t *testing.T, cfgYAML string) (*Gateway, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	base := "http://" + ln.Addr().String()
	cfg, err := ParseConfig([]byte(cfgYAML), Overrides{Listen: ln.Addr().String(), PublicBaseURL: base})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	gw := New(cfg, testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = gw.ServeListener(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return gw, base
}

func connect(t *testing.T, url string, opts ...client.ClientOption) *client.Client {
	t.Helper()
	c, err := client.NewStreamableHttpClient(url)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	if _, err := c.Initialize(ctx, req); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func callText(t *testing.T, c *client.Client, tool string, args map[string]any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("call %s: tool error: %+v", tool, res.Content)
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("call %s: content %T", tool, res.Content[0])
	}
	return tc.Text
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// --- tests -----------------------------------------------------------------

func TestHTTPUpstreamCredentialsAndFileLinks(t *testing.T) {
	s3, s3srv := newFakeS3(t)
	up := newFakeUpstream(t, s3srv.URL)

	// The token comes from a command; the first value is stale so the
	// gateway must refresh it after the upstream's 401.
	tokFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokFile, "stale-token")

	gw, base := startGateway(t, fmt.Sprintf(`
secrets:
  ww:
    command: ["cat", %q]
servers:
  watchword:
    url: %q
    headers:
      Authorization: "Bearer ${secret:ww}"
    files:
      rewrite: true
    tool_descriptions:
      upload_file: "LOCAL upload description"
`, tokFile, up.srv.URL+"/mcp"))

	if v, err := gw.secrets.Get(context.Background(), "ww"); err != nil || v != "stale-token" {
		t.Fatalf("prime secret: %q %v", v, err)
	}
	writeFile(t, tokFile, "good-token")

	c := connect(t, base+"/mcp/watchword")

	up.mu.Lock()
	unauth := up.unauth
	up.mu.Unlock()
	if unauth != 1 {
		t.Errorf("upstream saw %d unauthorized requests, want exactly 1 (stale token, then refresh)", unauth)
	}

	ctx := context.Background()
	tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name == "upload_file" && tl.Description != "LOCAL upload description" {
			t.Errorf("upload_file description not overridden: %q", tl.Description)
		}
	}

	// upload_file: the model must only see a local link.
	var upRes map[string]any
	if err := json.Unmarshal([]byte(callText(t, c, "upload_file", map[string]any{"word": "w", "filename": "note.txt"})), &upRes); err != nil {
		t.Fatal(err)
	}
	link, _ := upRes["upload_url"].(string)
	if !strings.HasPrefix(link, base+"/f/") {
		t.Fatalf("upload_url not rewritten: %v", upRes)
	}
	if _, ok := upRes["proxy_upload_url"]; ok {
		t.Errorf("proxy_upload_url should be dropped")
	}
	if h, _ := upRes["hint"].(string); strings.Contains(h, "amazonaws") || !strings.Contains(h, link) {
		t.Errorf("hint not rewritten: %q", h)
	}

	// Chunked upload (no Content-Length): the gateway spools it and sends
	// S3 a request with a length and the signed Content-Type.
	req, _ := http.NewRequest(http.MethodPut, link, io.MultiReader(strings.NewReader("hello "), strings.NewReader("world")))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload: %d %s", resp.StatusCode, body)
	}
	s3.mu.Lock()
	got, ct, n := string(s3.objects["/bucket/e1/note.txt"]), s3.ctype["/bucket/e1/note.txt"], s3.lastLen
	s3.mu.Unlock()
	if got != "hello world" || ct != "text/plain" || n != 11 {
		t.Errorf("S3 got body=%q content-type=%q length=%d", got, ct, n)
	}

	// Too large for max_size_bytes (1024).
	resp, err = http.Post(link, "text/plain", bytes.NewReader(make([]byte, 2000)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized upload: got %d, want 413", resp.StatusCode)
	}

	// download_file
	var dlRes map[string]any
	if err := json.Unmarshal([]byte(callText(t, c, "download_file", map[string]any{"word": "w"})), &dlRes); err != nil {
		t.Fatal(err)
	}
	dl, _ := dlRes["download_url"].(string)
	if !strings.HasPrefix(dl, base+"/f/") || dlRes["proxy_url"] != nil {
		t.Fatalf("download result not rewritten: %v", dlRes)
	}
	resp, err = http.Get(dl)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello world" {
		t.Errorf("download: %d %q", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Content-Disposition"), "note.txt") {
		t.Errorf("Content-Disposition = %q", resp.Header.Get("Content-Disposition"))
	}

	// An upload link does not accept GET, unknown links are 404.
	if resp, _ := http.Get(link); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET on upload link: %d", resp.StatusCode)
	}
	if resp, _ := http.Get(base + "/f/nope"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown link: %d", resp.StatusCode)
	}

	// The upstream only ever saw the gateway's credentials.
	up.mu.Lock()
	defer up.mu.Unlock()
	for _, a := range up.seenAuth {
		if a != "Bearer good-token" && a != "Bearer stale-token" {
			t.Errorf("upstream saw unexpected Authorization %q", a)
		}
	}
}

func TestServerNotificationSwitchesToSSE(t *testing.T) {
	_, s3srv := newFakeS3(t)
	up := newFakeUpstream(t, s3srv.URL)
	_, base := startGateway(t, fmt.Sprintf(`
secrets: {ww: {value: good-token}}
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
`, up.srv.URL+"/mcp"))

	c := connect(t, base+"/mcp")
	var mu sync.Mutex
	var notes []string
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		mu.Lock()
		notes = append(notes, n.Method)
		mu.Unlock()
	})
	if got := callText(t, c, "notify", nil); got != "done" {
		t.Fatalf("notify returned %q", got)
	}
	// The mcp-go client runs notification handlers on its SSE reader
	// goroutine, which may finish after CallTool returns.
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), notes...)
		mu.Unlock()
		if len(got) > 0 {
			if got[0] != "notifications/message" {
				t.Errorf("unexpected notification %v", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("notification not relayed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUpstreamRestartIsTransparent(t *testing.T) {
	_, s3srv := newFakeS3(t)
	up := newFakeUpstream(t, s3srv.URL)
	_, base := startGateway(t, fmt.Sprintf(`
secrets: {ww: {value: good-token}}
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
    files: {rewrite: true}
`, up.srv.URL+"/mcp"))

	c := connect(t, base+"/mcp/watchword")
	callText(t, c, "download_file", map[string]any{"word": "a"})
	up.restart() // upstream forgets the session -> 404 -> gateway re-initializes
	callText(t, c, "download_file", map[string]any{"word": "b"})
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.inits != 2 {
		t.Errorf("upstream saw %d initialize requests, want 2 (original + replay after restart)", up.inits)
	}
}

func TestStdioUpstreamGetsSecretsAsEnv(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GATEWAY_OWN_SECRET", "must-not-leak")
	_, base := startGateway(t, fmt.Sprintf(`
secrets:
  api_key: {value: "s3cr3t"}
servers:
  helper:
    command: %q
    env:
      GW_TEST_STDIO_SERVER: "1"
      HELPER_API_KEY: "${secret:api_key}"
`, exe))

	c1 := connect(t, base+"/mcp/helper")
	if got := callText(t, c1, "env", map[string]any{"name": "HELPER_API_KEY"}); got != "s3cr3t" {
		t.Errorf("child env HELPER_API_KEY = %q", got)
	}
	if got := callText(t, c1, "env", map[string]any{"name": "GATEWAY_OWN_SECRET"}); got != "" {
		t.Errorf("gateway env leaked to child: %q", got)
	}
	// Each client session gets its own child process.
	c2 := connect(t, base+"/mcp/helper")
	if callText(t, c1, "pid", nil) == callText(t, c2, "pid", nil) {
		t.Errorf("two sessions share one stdio process")
	}
}

func TestStdioFrontend(t *testing.T) {
	_, s3srv := newFakeS3(t)
	up := newFakeUpstream(t, s3srv.URL)
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
secrets: {ww: {value: good-token}}
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
    files: {rewrite: true}
`, up.srv.URL+"/mcp")), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	gw := New(cfg, testLogger())

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- gw.RunStdio(ctx, "", inR, outW) }()

	lines := make(chan map[string]any, 8)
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
	send := func(s string) {
		if _, err := io.WriteString(inW, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() map[string]any {
		select {
		case m := <-lines:
			return m
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for stdout")
			return nil
		}
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if m := recv(); m["result"] == nil {
		t.Fatalf("initialize: %v", m)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"download_file","arguments":{"word":"x"}}}`)
	m := recv()
	b, _ := json.Marshal(m)
	text := m["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `/f/`) || strings.Contains(text, "X-Amz-Signature") || strings.Contains(string(b), "amazonaws") {
		t.Errorf("stdio result not rewritten: %s", text)
	}
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("RunStdio: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunStdio did not return after stdin EOF")
	}
}

func TestGuards(t *testing.T) {
	_, s3srv := newFakeS3(t)
	up := newFakeUpstream(t, s3srv.URL)
	_, base := startGateway(t, fmt.Sprintf(`
local_token: "${secret:local}"
secrets:
  ww: {value: good-token}
  local: {value: local-pass}
servers:
  watchword:
    url: %q
    headers: {Authorization: "Bearer ${secret:ww}"}
`, up.srv.URL+"/mcp"))

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	do := func(mod func(*http.Request)) int {
		req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(initBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer local-pass")
		mod(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	cases := []struct {
		name string
		mod  func(*http.Request)
		want int
	}{
		{"ok", func(*http.Request) {}, 200},
		{"rebinding host", func(r *http.Request) { r.Host = "evil.example:1234" }, 403},
		{"browser origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, 403},
		{"simple cross-site post", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415},
		{"missing local token", func(r *http.Request) { r.Header.Del("Authorization") }, 401},
		{"unknown session", func(r *http.Request) { r.Header.Set("Mcp-Session-Id", "nope") }, 404},
	}
	for _, tc := range cases {
		if got := do(tc.mod); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestReadSSE(t *testing.T) {
	in := ": ping\r\n\r\nid: 7\r\nevent: message\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\ndata: tail"
	var got []sseEvent
	if err := readSSE(strings.NewReader(in), func(e sseEvent) error { got = append(got, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got[0].Data) != "{\"a\":\n1}" || got[0].ID != "7" || string(got[1].Data) != "tail" {
		t.Errorf("events: %+v", got)
	}
}

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"no servers":       `servers: {}`,
		"undefined secret": `servers: {a: {url: "https://x/mcp", headers: {Authorization: "Bearer ${secret:nope}"}}}`,
		"typo key":         `servers: {a: {url: "https://x/mcp", heders: {}}}`,
		"both url and cmd": `servers: {a: {url: "https://x/mcp", command: "x"}}`,
		"two sources":      "secrets: {s: {value: a, env: B}}\nservers: {a: {url: \"https://x/mcp\"}}",
		"oauth bad server": "secrets: {s: {oauth: {server: nope}}}\nservers: {a: {url: \"https://x/mcp\"}}",
	}
	for name, y := range bad {
		if _, err := ParseConfig([]byte(y), Overrides{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	cfg, err := ParseConfig([]byte(`
listen: "0.0.0.0:3001"
servers: {a: {url: "https://x/mcp"}}`), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicBaseURL != "http://127.0.0.1:3001" || cfg.DefaultServer != "a" {
		t.Errorf("defaults: public=%q default=%q", cfg.PublicBaseURL, cfg.DefaultServer)
	}
	if !cfg.HostAllowed("localhost:3001") || cfg.HostAllowed("evil.example") {
		t.Errorf("host guard defaults wrong")
	}
}

func TestExampleConfigsParse(t *testing.T) {
	files, _ := filepath.Glob("examples/*.yaml")
	files = append(files, "config.example.yaml")
	if len(files) < 2 {
		t.Fatalf("no example configs found")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := ParseConfig(b, Overrides{})
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		for name, s := range cfg.Servers {
			if s.Files.Rewrite && s.ToolDescriptions["download_file"] == "" {
				t.Errorf("%s: server %s rewrites files but has no default download_file description", f, name)
			}
		}
	}
}
