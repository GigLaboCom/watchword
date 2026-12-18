package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Gateway wires config, secrets, upstream servers, file links and logins.
type Gateway struct {
	cfg     *Config
	log     *slog.Logger
	secrets *Secrets
	servers map[string]*serverRuntime
	files   *FileStore
	logins  *Logins

	mu       sync.Mutex
	sessions map[string]*Session
}

// New builds a gateway from a finalized config.
func New(cfg *Config, log *slog.Logger) *Gateway {
	secrets := NewSecrets(cfg, log)
	g := &Gateway{
		cfg:      cfg,
		log:      log,
		secrets:  secrets,
		servers:  map[string]*serverRuntime{},
		files:    NewFileStore(log),
		logins:   NewLogins(secrets),
		sessions: map[string]*Session{},
	}
	for name, sc := range cfg.Servers {
		g.servers[name] = newServerRuntime(name, sc, secrets, log)
	}
	return g
}

// Secrets exposes the resolver (used by the login command).
func (g *Gateway) Secrets() *Secrets { return g.secrets }

// NewLogger builds the gateway logger. It always writes to w (stderr):
// in stdio mode stdout carries the protocol.
func NewLogger(cfg LogConfig, w io.Writer) *slog.Logger {
	var level slog.Level
	switch cfg.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// Handler is the HTTP frontend.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", g.handleHealth)
	mux.Handle("/f/", g.files)
	g.logins.Register(mux)
	mux.HandleFunc("/mcp", g.handleMCP)
	mux.HandleFunc("/mcp/{server}", g.handleMCP)
	return g.guard(mux)
}

// guard rejects requests whose Host or Origin is not expected. MCP over
// HTTP on localhost must defend against DNS rebinding and against web pages
// posting to it, because the gateway adds credentials to whatever it
// forwards.
func (g *Gateway) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.cfg.HostAllowed(r.Host) {
			g.log.Warn("rejected request: Host not allowed", "host", r.Host, "path", r.URL.Path)
			http.Error(w, "host not allowed (add it to allowed_hosts)", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !g.cfg.OriginAllowed(o) && !strings.HasPrefix(r.URL.Path, "/oauth/") {
			g.log.Warn("rejected request: Origin not allowed", "origin", o, "path", r.URL.Path)
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Gateway) handleHealth(w http.ResponseWriter, _ *http.Request) {
	names := make([]string, 0, len(g.servers))
	for n := range g.servers {
		names = append(names, n)
	}
	sort.Strings(names)
	g.mu.Lock()
	n := len(g.sessions)
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": Version, "servers": names, "sessions": n})
}

func (g *Gateway) checkLocalToken(r *http.Request) bool {
	if g.cfg.LocalToken == "" {
		return true
	}
	want, err := g.secrets.Expand(r.Context(), g.cfg.LocalToken)
	if err != nil || want == "" {
		g.log.Error("local_token cannot be resolved; rejecting", "error", err)
		return false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(errorResponse(id, code, msg))
}

func (g *Gateway) handleMCP(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("server")
	if name == "" {
		name = g.cfg.DefaultServer
	}
	rt := g.servers[name]
	if rt == nil {
		http.Error(w, fmt.Sprintf("unknown MCP server %q; use /mcp/<name>", name), http.StatusNotFound)
		return
	}
	if !g.checkLocalToken(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="watchword-gateway"`)
		http.Error(w, "missing or wrong local token", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodPost:
		g.handlePost(w, r, rt)
	case http.MethodGet:
		g.handleGet(w, r, rt)
	case http.MethodDelete:
		g.handleDelete(w, r, rt)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (g *Gateway) lookup(r *http.Request, rt *serverRuntime) *Session {
	sid := r.Header.Get("Mcp-Session-Id")
	if sid == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[sid]
	if s == nil || s.rt != rt {
		return nil
	}
	select {
	case <-s.Done():
		delete(g.sessions, sid)
		return nil
	default:
	}
	return s
}

func (g *Gateway) handlePost(w http.ResponseWriter, r *http.Request, rt *serverRuntime) {
	if mediaType(r.Header.Get("Content-Type")) != "application/json" {
		// Also stops browsers from sending "simple" cross-site POSTs.
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, g.cfg.MaxRequestBytes+1))
	if err != nil {
		http.Error(w, "reading body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(body)) > g.cfg.MaxRequestBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	msgs, isBatch, err := splitBatch(body)
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, codeParseError, "parse error")
		return
	}

	var sess *Session
	if r.Header.Get("Mcp-Session-Id") == "" {
		initID, ok := findInitialize(msgs)
		if !ok {
			writeRPCError(w, http.StatusBadRequest, nil, codeInvalidReq, "missing Mcp-Session-Id header (send initialize first)")
			return
		}
		sess, err = newSession(r.Context(), rt, g.files, g.cfg.PublicBaseURL)
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errTooManySessions) {
				status = http.StatusServiceUnavailable
			}
			rt.log.Error("cannot open upstream session", "error", err)
			writeRPCError(w, status, initID, codeGatewayError, fmt.Sprintf("gateway cannot reach upstream %q: %v", rt.name, err))
			return
		}
		g.mu.Lock()
		g.sessions[sess.id] = sess
		g.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", sess.id)
		rt.log.Info("session opened", "session", sess.id[:8])
	} else if sess = g.lookup(r, rt); sess == nil {
		writeRPCError(w, http.StatusNotFound, nil, -32001, "session not found; re-initialize")
		return
	}

	sess.beginActive()
	defer sess.endActive()

	// Register the response stream before sending, so nothing the server
	// sends for these requests can arrive before we listen.
	lst, unregister := sess.listen(false)
	defer unregister()

	var early []json.RawMessage
	expected := 0
	for _, m := range msgs {
		isReq, err := sess.Send(r.Context(), m, lst)
		if err != nil {
			if rm, kind := classify(m); kind == kindRequest {
				early = append(early, errorResponse(rm.ID, codeGatewayError, err.Error()))
			}
			continue
		}
		if isReq {
			expected++
		}
	}
	if expected == 0 && len(early) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	g.writeResponses(w, r, lst, early, expected, isBatch)
}

// writeResponses answers with JSON when only the responses arrive, and
// switches to an SSE stream as soon as the server sends anything else
// (progress, logging, sampling requests) while the call is running. Order
// is preserved because everything comes through one channel.
func (g *Gateway) writeResponses(w http.ResponseWriter, r *http.Request, lst *listener, early []json.RawMessage, expected int, isBatch bool) {
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	results := early
	got := 0
	streaming := false
	for got < expected {
		select {
		case d := <-lst.ch:
			if d.response {
				got++
				results = append(results, d.raw)
				if streaming {
					_ = writeSSE(w, d.raw)
					flush()
				}
				continue
			}
			if !streaming {
				streaming = true
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				for _, v := range results {
					_ = writeSSE(w, v)
				}
			}
			_ = writeSSE(w, d.raw)
			flush()
		case <-r.Context().Done():
			return
		}
	}
	if streaming {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !isBatch && len(results) == 1 {
		_, _ = w.Write(results[0])
		return
	}
	_, _ = w.Write([]byte("["))
	for i, v := range results {
		if i > 0 {
			_, _ = w.Write([]byte(","))
		}
		_, _ = w.Write(v)
	}
	_, _ = w.Write([]byte("]"))
}

func (g *Gateway) handleGet(w http.ResponseWriter, r *http.Request, rt *serverRuntime) {
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		http.Error(w, "Accept must include text/event-stream", http.StatusNotAcceptable)
		return
	}
	sess := g.lookup(r, rt)
	if sess == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	sess.beginActive()
	defer sess.endActive()
	lst, unregister := sess.listen(true)
	defer unregister()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case d := <-lst.ch:
			if writeSSE(w, d.raw) != nil {
				return
			}
			flush()
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flush()
		case <-r.Context().Done():
			return
		case <-sess.Done():
			return
		}
	}
}

func (g *Gateway) handleDelete(w http.ResponseWriter, r *http.Request, rt *serverRuntime) {
	sess := g.lookup(r, rt)
	if sess == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	g.mu.Lock()
	delete(g.sessions, sess.id)
	g.mu.Unlock()
	sess.Close()
	rt.log.Info("session closed by client", "session", sess.id[:8])
	w.WriteHeader(http.StatusOK)
}

func findInitialize(msgs []json.RawMessage) (json.RawMessage, bool) {
	for _, m := range msgs {
		if rm, kind := classify(m); kind == kindRequest && rm.Method == "initialize" {
			return rm.ID, true
		}
	}
	return nil, false
}

// reapSessions closes sessions idle longer than session_idle_ttl and drops
// sessions whose upstream went away.
func (g *Gateway) reapSessions(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			g.mu.Lock()
			for id, s := range g.sessions {
				select {
				case <-s.Done():
					delete(g.sessions, id)
					continue
				default:
				}
				if s.idleSince(now) > g.cfg.SessionIdleTTL.D() {
					delete(g.sessions, id)
					go s.Close()
					s.log.Info("session expired (idle)")
				}
			}
			g.mu.Unlock()
		}
	}
}

func (g *Gateway) closeAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, s := range g.sessions {
		s.Close()
		delete(g.sessions, id)
	}
}

// Serve runs the HTTP frontend until ctx is done.
func (g *Gateway) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", g.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", g.cfg.Listen, err)
	}
	return g.ServeListener(ctx, ln)
}

// ServeListener is Serve on an existing listener.
func (g *Gateway) ServeListener(ctx context.Context, ln net.Listener) error {
	if !g.cfg.listenIsLoopback() {
		g.log.Warn("listening on a non-loopback address: anyone who can reach this port uses the injected credentials. Publish it only to 127.0.0.1 or a private Docker network, or set local_token.",
			"listen", g.cfg.Listen)
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go g.reapSessions(ctx)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	names := make([]string, 0, len(g.servers))
	for n := range g.servers {
		names = append(names, "/mcp/"+n)
	}
	sort.Strings(names)
	g.log.Info("watchword-gateway listening", "version", Version, "addr", ln.Addr().String(),
		"public_base_url", g.cfg.PublicBaseURL, "endpoints", strings.Join(names, " "), "default", g.cfg.DefaultServer)
	err := srv.Serve(ln)
	g.closeAll()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// RunStdio serves one MCP session over stdin/stdout. File links (if the
// server rewrites them) are served on a separate local HTTP listener.
func (g *Gateway) RunStdio(ctx context.Context, server string, in io.Reader, out io.Writer) error {
	if server == "" {
		server = g.cfg.DefaultServer
	}
	rt := g.servers[server]
	if rt == nil {
		return fmt.Errorf("unknown server %q (use --server)", server)
	}

	publicBase := ""
	if rt.cfg.Files.Rewrite {
		ln, err := net.Listen("tcp", g.cfg.Stdio.FilesListen)
		if err != nil {
			return fmt.Errorf("files listener %s: %w", g.cfg.Stdio.FilesListen, err)
		}
		publicBase = g.cfg.Stdio.PublicBaseURL
		if publicBase == "" {
			publicBase = "http://" + ln.Addr().String()
		}
		mux := http.NewServeMux()
		mux.Handle("/f/", g.files)
		srv := &http.Server{Handler: g.guard(mux), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()
		g.log.Info("file links served", "addr", ln.Addr().String(), "public_base_url", publicBase)
	}

	sess, err := newSession(ctx, rt, g.files, publicBase)
	if err != nil {
		return err
	}
	defer sess.Close()

	write := func(msg json.RawMessage) {
		_, _ = out.Write(append(compactJSON(msg), '\n'))
	}

	// One stream for everything: responses and server messages are written
	// by a single goroutine in the order the upstream sent them.
	lst, unregister := sess.listen(true)
	defer unregister()
	var outstanding sync.WaitGroup
	go func() {
		for {
			select {
			case d := <-lst.ch:
				write(d.raw)
				if d.response {
					outstanding.Done()
				}
			case <-sess.Done():
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		br := newLineReader(in)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				lines <- line
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	// Early errors go through the same writer goroutine to keep stdout
	// writes on one goroutine.
	reply := func(raw json.RawMessage) {
		outstanding.Add(1)
		lst.ch <- delivery{raw: raw, response: true}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sess.Done():
			return fmt.Errorf("upstream %q closed the session", server)
		case err := <-readErr:
			done := make(chan struct{})
			go func() { outstanding.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case line := <-lines:
			msgs, _, err := splitBatch(line)
			if err != nil {
				if len(strings.TrimSpace(string(line))) > 0 {
					reply(errorResponse(nil, codeParseError, "parse error"))
				}
				continue
			}
			for _, m := range msgs {
				rm, kind := classify(m)
				if kind == kindRequest {
					outstanding.Add(1)
				}
				isReq, err := sess.Send(ctx, m, lst)
				if err != nil && kind == kindRequest {
					outstanding.Done()
					reply(errorResponse(rm.ID, codeGatewayError, err.Error()))
				}
				_ = isReq
			}
		}
	}
}

// Check validates secrets and connects to every server once.
func (g *Gateway) Check(ctx context.Context, out io.Writer) error {
	failed := false
	names := make([]string, 0, len(g.cfg.Secrets))
	for n := range g.cfg.Secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sc := g.cfg.Secrets[n]
		if p := g.secrets.OAuth(n); p != nil {
			fmt.Fprintf(out, "secret %-20s oauth: %s\n", n, p.Status())
		}
		if _, err := g.secrets.Get(ctx, n); err != nil {
			fmt.Fprintf(out, "secret %-20s FAIL  %v\n", n, err)
			failed = true
		} else {
			fmt.Fprintf(out, "secret %-20s ok    (%s)\n", n, sc.source())
		}
	}

	servers := make([]string, 0, len(g.servers))
	for n := range g.servers {
		servers = append(servers, n)
	}
	sort.Strings(servers)
	for _, n := range servers {
		rt := g.servers[n]
		tools, info, err := probe(ctx, rt)
		if err != nil {
			fmt.Fprintf(out, "server %-20s FAIL  %v\n", n, err)
			failed = true
			continue
		}
		fmt.Fprintf(out, "server %-20s ok    %s, %d tools: %s\n", n, info, len(tools), strings.Join(tools, ", "))
	}
	if failed {
		return errors.New("check failed")
	}
	return nil
}

func probe(ctx context.Context, rt *serverRuntime) ([]string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sess, err := newSession(ctx, rt, nil, "")
	if err != nil {
		return nil, "", err
	}
	defer sess.Close()
	lst, unregister := sess.listen(false)
	defer unregister()
	call := func(msg string) (rpcMsg, error) {
		if _, err := sess.Send(ctx, json.RawMessage(msg), lst); err != nil {
			return rpcMsg{}, err
		}
		for {
			select {
			case d := <-lst.ch:
				if !d.response {
					continue // server notifications are not interesting here
				}
				m, _ := classify(d.raw)
				if len(m.Error) > 0 {
					var e struct {
						Message string `json:"message"`
					}
					_ = json.Unmarshal(m.Error, &e)
					return m, errors.New(e.Message)
				}
				return m, nil
			case <-ctx.Done():
				return rpcMsg{}, ctx.Err()
			}
		}
	}
	initMsg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"watchword-gateway-check","version":%q}}}`, Version)
	m, err := call(initMsg)
	if err != nil {
		return nil, "", err
	}
	var ir struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	_ = json.Unmarshal(m.Result, &ir)
	if _, err := sess.Send(ctx, json.RawMessage(initializedNotification), lst); err != nil {
		return nil, "", err
	}
	m, err = call(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if err != nil {
		return nil, "", err
	}
	var tl struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(m.Result, &tl)
	tools := make([]string, 0, len(tl.Tools))
	for _, t := range tl.Tools {
		tools = append(tools, t.Name)
	}
	return tools, fmt.Sprintf("%s %s (protocol %s)", ir.ServerInfo.Name, ir.ServerInfo.Version, ir.ProtocolVersion), nil
}
