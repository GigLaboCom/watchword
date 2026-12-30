package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const initializedNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// httpUpstream speaks MCP Streamable HTTP to a remote server and injects the
// configured headers (credentials) into every request.
//
// It also hides two upstream details from the client:
//   - HTTP 401: cached credentials are dropped and the request is retried once.
//     The upstream's WWW-Authenticate challenge never reaches the client, so
//     the client does not start its own OAuth flow against the upstream.
//   - HTTP 404 for a known session (server restarted or expired the session):
//     the gateway replays initialize + notifications/initialized and retries,
//     so a long-idle Claude Code session keeps working.
type httpUpstream struct {
	rt     *serverRuntime
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	msgs   chan json.RawMessage
	wg     sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	sessionID  string
	protocol   string
	initMsg    json.RawMessage
	initID     string
	initSent   bool
	initDone   chan struct{}
	initSignal sync.Once
	getOnce    sync.Once
	wantGet    bool // client can take server-initiated messages
	initOK     bool // notifications/initialized was accepted
	reinitMu   sync.Mutex
	closeOnce  sync.Once

	// Offline start (offline.go). off is nil when it is not used; the
	// other fields are guarded by mu.
	off         *offlineStart
	offline     bool // no upstream session yet; requests go to answerOffline
	servedCache bool // the client's initialize was answered from the cache
	initAnswer  json.RawMessage
	attempt     *connectAttempt
}

func newHTTPUpstream(rt *serverRuntime) *httpUpstream {
	ctx, cancel := context.WithCancel(context.Background())
	return &httpUpstream{
		rt:       rt,
		log:      rt.log,
		ctx:      ctx,
		cancel:   cancel,
		msgs:     make(chan json.RawMessage, 64),
		initDone: make(chan struct{}),
	}
}

func (u *httpUpstream) Messages() <-chan json.RawMessage { return u.msgs }

func (u *httpUpstream) emit(msg json.RawMessage) bool {
	select {
	case u.msgs <- msg:
		return true
	case <-u.ctx.Done():
		return false
	}
}

func (u *httpUpstream) addWorker() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return false
	}
	u.wg.Add(1)
	return true
}

func (u *httpUpstream) session() (string, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sessionID, u.protocol
}

func (u *httpUpstream) Send(ctx context.Context, msg json.RawMessage) error {
	m, kind := classify(msg)
	isInit := false
	if kind == kindRequest && m.Method == "initialize" {
		u.mu.Lock()
		if !u.initSent {
			u.initSent, isInit = true, true
			u.initMsg, u.initID = msg, idKey(m.ID)
			u.offline = u.off != nil && u.off.cache.usable()
		}
		u.mu.Unlock()
	}
	if !isInit {
		// Everything after initialize needs the session id from its response.
		u.mu.Lock()
		waitInit := u.initSent
		u.mu.Unlock()
		if waitInit {
			select {
			case <-u.initDone:
			case <-ctx.Done():
				return ctx.Err()
			case <-u.ctx.Done():
				return errClosed
			}
		}
	}
	if !u.addWorker() {
		return errClosed
	}
	if kind != kindRequest {
		u.mu.Lock()
		skip := u.offline || (u.initOK && m.Method == "notifications/initialized")
		u.mu.Unlock()
		if skip {
			// Nobody to tell yet, or the gateway has told it already.
			u.wg.Done()
			return nil
		}
		// Notifications and responses are delivered before Send returns, so
		// the client's order is kept: the HTTP frontend answers 202 (and the
		// stdio frontend reads the next line) only after the upstream has
		// accepted them. Otherwise e.g. a tools/call could overtake
		// notifications/initialized and hit a not-yet-initialized session.
		defer u.wg.Done()
		u.post(msg, m, kind, isInit)
		return nil
	}
	go func() {
		defer u.wg.Done()
		if u.isOffline() {
			if isInit {
				u.startOrServeCache(m)
				return
			}
			if u.answerOffline(m) {
				return
			}
		}
		u.post(msg, m, kind, isInit)
	}()
	return nil
}

func (u *httpUpstream) post(msg json.RawMessage, m rpcMsg, kind msgKind, isInit bool) {
	signalInit := func() {
		if isInit {
			u.initSignal.Do(func() { close(u.initDone) })
		}
	}
	defer signalInit()

	retriedAuth, retriedSession := false, false
	for {
		sid, _ := u.session()
		resp, err := u.do(u.ctx, http.MethodPost, msg, sid, nil)
		if err != nil {
			if u.ctx.Err() == nil {
				u.fail(m, kind, u.describe(err))
			}
			return
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized && !retriedAuth:
			drain(resp)
			retriedAuth = true
			u.log.Info("upstream rejected credentials, refreshing and retrying")
			u.rt.invalidateCreds()
			continue
		case resp.StatusCode == http.StatusNotFound && sid != "" && !isInit && !retriedSession:
			drain(resp)
			retriedSession = true
			if err := u.reinit(sid); err != nil {
				u.fail(m, kind, fmt.Sprintf("upstream %q session expired and re-initialize failed: %v", u.rt.name, err))
				return
			}
			continue
		}
		if isInit && resp.StatusCode/100 == 2 {
			if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
				u.mu.Lock()
				u.sessionID = id
				u.mu.Unlock()
			}
		}
		signalInit()
		ok := u.handleResponse(resp, m, kind)
		if ok && kind == kindNotification && m.Method == "notifications/initialized" {
			u.mu.Lock()
			u.initOK = true
			u.mu.Unlock()
			u.maybeStartGet()
		}
		return
	}
}

// handleResponse emits the messages carried by a POST response.
func (u *httpUpstream) handleResponse(resp *http.Response, m rpcMsg, kind msgKind) bool {
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		u.fail(m, kind, u.statusError(resp).Error())
		return false
	}
	if resp.StatusCode == http.StatusAccepted || kind != kindRequest {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return true
	}

	want := idKey(m.ID)
	answered := false
	ingest := func(raw []byte) {
		raw = compactJSON(raw)
		rm, k := classify(raw)
		isAnswer := k == kindResponse && idKey(rm.ID) == want
		answered = answered || isAnswer
		u.noteInitResult(rm, k)
		if isAnswer && len(rm.Result) > 0 && u.off != nil {
			// Before the client has it: it may stop this process next.
			if m.Method == "initialize" {
				u.off.cache.noteInitialize(rm.Result)
			}
			u.off.cache.noteList(m, rm.Result)
		}
		u.emit(raw)
	}

	switch mediaType(resp.Header.Get("Content-Type")) {
	case "text/event-stream":
		err := readSSE(resp.Body, func(ev sseEvent) error {
			if len(bytes.TrimSpace(ev.Data)) > 0 {
				ingest(ev.Data)
			}
			return nil
		})
		if err != nil && u.ctx.Err() == nil {
			u.log.Warn("upstream event stream broke", "error", err)
		}
	case "application/json":
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			u.fail(m, kind, fmt.Sprintf("reading upstream %q response: %v", u.rt.name, err))
			return false
		}
		msgs, _, err := splitBatch(body)
		if err != nil {
			u.fail(m, kind, fmt.Sprintf("upstream %q sent invalid JSON", u.rt.name))
			return false
		}
		for _, raw := range msgs {
			ingest(raw)
		}
	default:
		u.fail(m, kind, fmt.Sprintf("upstream %q sent unexpected Content-Type %q", u.rt.name, resp.Header.Get("Content-Type")))
		return false
	}
	if !answered && u.ctx.Err() == nil {
		u.fail(m, kind, fmt.Sprintf("upstream %q ended the response without answering", u.rt.name))
		return false
	}
	return true
}

// noteInitResult remembers the negotiated protocol version, which must be
// sent as MCP-Protocol-Version on later requests.
func (u *httpUpstream) noteInitResult(m rpcMsg, k msgKind) {
	if k != kindResponse || len(m.Result) == 0 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if idKey(m.ID) != u.initID || u.protocol != "" {
		return
	}
	u.protocol = protocolOf(m.Result)
}

// reinit opens a new upstream session after the old one was lost.
func (u *httpUpstream) reinit(oldSID string) error {
	u.reinitMu.Lock()
	defer u.reinitMu.Unlock()
	if sid, _ := u.session(); sid != oldSID {
		return nil // another request already re-initialized
	}
	u.mu.Lock()
	initMsg := u.initMsg
	u.mu.Unlock()
	if initMsg == nil {
		return fmt.Errorf("no initialize request to replay")
	}
	u.log.Info("upstream session lost, re-initializing", "old_session", oldSID)

	ctx, cancel := context.WithTimeout(u.ctx, 30*time.Second)
	defer cancel()
	newSID, _, err := u.openSession(ctx, initMsg)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.sessionID = newSID
	u.mu.Unlock()
	_, protocol := u.session()
	return u.sendInitialized(ctx, newSID, protocol)
}

// OpenStream allows the GET stream once the session is initialized.
func (u *httpUpstream) OpenStream() {
	u.mu.Lock()
	u.wantGet = true
	u.mu.Unlock()
	u.maybeStartGet()
}

// maybeStartGet opens the GET stream for server-initiated messages when the
// client can take them and the session is initialized. Opening it earlier
// would let the server route notifications that belong to a running call
// to a stream the client is not reading.
func (u *httpUpstream) maybeStartGet() {
	u.mu.Lock()
	ready := u.wantGet && u.initOK
	u.mu.Unlock()
	if !ready {
		return
	}
	u.getOnce.Do(func() {
		if !u.addWorker() {
			return
		}
		go func() {
			defer u.wg.Done()
			u.getLoop()
		}()
	})
}

func (u *httpUpstream) getLoop() {
	backoff := time.Second
	lastEventID := ""
	for u.ctx.Err() == nil {
		sid, _ := u.session()
		var extra map[string]string
		if lastEventID != "" {
			extra = map[string]string{"Last-Event-ID": lastEventID}
		}
		resp, err := u.do(u.ctx, http.MethodGet, nil, sid, extra)
		if err == nil {
			switch {
			case resp.StatusCode == http.StatusMethodNotAllowed:
				drain(resp)
				u.log.Debug("upstream has no GET stream")
				return
			case resp.StatusCode == http.StatusUnauthorized:
				drain(resp)
				u.rt.invalidateCreds()
			case resp.StatusCode == http.StatusOK && mediaType(resp.Header.Get("Content-Type")) == "text/event-stream":
				backoff = time.Second
				_ = readSSE(resp.Body, func(ev sseEvent) error {
					if ev.ID != "" {
						lastEventID = ev.ID
					}
					if len(bytes.TrimSpace(ev.Data)) > 0 {
						u.emit(compactJSON(ev.Data))
					}
					return nil
				})
				resp.Body.Close()
			default:
				drain(resp)
			}
		}
		select {
		case <-u.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// do builds and sends one request with credentials attached.
func (u *httpUpstream) do(ctx context.Context, method string, body []byte, sid string, extra map[string]string) (*http.Response, error) {
	target, err := u.rt.secrets.Expand(ctx, u.rt.cfg.URL)
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodGet {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if _, proto := u.session(); proto != "" {
		req.Header.Set("MCP-Protocol-Version", proto)
	}
	req.Header.Set("User-Agent", "watchword-gateway/"+Version)
	for k, v := range u.rt.cfg.Headers {
		val, err := u.rt.secrets.Expand(ctx, v)
		if err != nil {
			return nil, err
		}
		req.Header.Set(k, val)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return u.rt.client.Do(req)
}

func (u *httpUpstream) fail(m rpcMsg, kind msgKind, text string) {
	u.log.Warn("upstream request failed", "method", m.Method, "error", text)
	if kind == kindRequest {
		if !u.rt.cfg.urlShown {
			text = hideAddress(text, u.rt.cfg.URL)
		}
		u.emit(errorResponse(m.ID, codeGatewayError, text))
	}
}

func (u *httpUpstream) Close() error {
	u.closeOnce.Do(func() {
		u.mu.Lock()
		u.closed = true
		sid := u.sessionID
		u.mu.Unlock()
		if sid != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if resp, err := u.do(ctx, http.MethodDelete, nil, sid, nil); err == nil {
				drain(resp)
			}
			cancel()
		}
		u.cancel()
		go func() {
			u.wg.Wait()
			close(u.msgs)
		}()
	})
	return nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}
