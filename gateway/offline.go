package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"sync"
	"time"
)

// This file lets `watchword-gateway stdio` start while its HTTP upstream
// cannot be used: the server is down, the network is not there yet, or the
// upstream OAuth login has expired. An MCP client marks a stdio server that
// fails initialize as failed and does not start it again by itself, so one
// bad moment at startup would cost the tools for the whole session.
//
// The gateway remembers the upstream's last answers to initialize and to
// the list methods. When the upstream cannot be reached at startup, it
// answers from them, and connects when the client first calls something.
// Only descriptions come from the cache, never the result of a call.
//
// Without remembered answers nothing changes: initialize fails with the
// reason, which is what a person setting the gateway up needs to see.

// cachedListMethods are the requests answered from the cache while offline.
var cachedListMethods = map[string]bool{
	"tools/list":               true,
	"prompts/list":             true,
	"resources/list":           true,
	"resources/templates/list": true,
}

const (
	replyCacheVersion = 1
	connectAttemptMax = 30 * time.Second

	toolsListChangedNotification = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
)

// replyCache is the file with one server's remembered answers. A nil
// *replyCache is a disabled cache.
type replyCache struct {
	path string
	log  *slog.Logger

	mu   sync.Mutex
	data cachedReplies
}

type cachedReplies struct {
	Version    int                        `json:"v"`
	Initialize json.RawMessage            `json:"initialize"` // the result, as the upstream sent it
	Lists      map[string]json.RawMessage `json:"lists"`      // method -> result
}

// openReplyCache loads the remembered answers of a server. It returns nil
// when offline start is off or has no place to keep them.
func openReplyCache(cfg StdioFrontendConfig, rt *serverRuntime) *replyCache {
	if rt.cfg.Type != "http" || !*cfg.OfflineStart {
		return nil
	}
	dir := cfg.CacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			rt.log.Debug("offline start is off: no user cache dir (set stdio.cache_dir)", "error", err)
			return nil
		}
		dir = filepath.Join(base, "watchword-gateway")
	}
	// The URL is part of the name, so another server under the same name
	// never answers with these tools.
	sum := sha256.Sum256([]byte(rt.cfg.URL))
	c := &replyCache{
		path: filepath.Join(dir, rt.name+"-"+hex.EncodeToString(sum[:8])+".json"),
		log:  rt.log,
	}
	b, err := os.ReadFile(c.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("cannot read the reply cache", "error", err)
		}
		return c
	}
	var d cachedReplies
	if json.Unmarshal(b, &d) != nil || d.Version != replyCacheVersion {
		c.log.Debug("ignoring an unreadable reply cache", "path", c.path)
		return c
	}
	c.data = d
	return c
}

// usable reports whether a client can be answered from the cache.
func (c *replyCache) usable() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.data.Initialize) > 0 && len(c.data.Lists["tools/list"]) > 0
}

func (c *replyCache) list(method string) json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Lists[method]
}

// protocol is the version the upstream negotiated last.
func (c *replyCache) protocol() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocolOf(c.data.Initialize)
}

func protocolOf(initializeResult json.RawMessage) string {
	var r struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(initializeResult, &r)
	return r.ProtocolVersion
}

// initializeResult is the remembered result, with tools.listChanged added:
// the gateway announces the real list once it has connected.
func (c *replyCache) initializeResult() json.RawMessage {
	c.mu.Lock()
	raw := c.data.Initialize
	c.mu.Unlock()
	var result, caps, tools map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil {
		return raw
	}
	_ = json.Unmarshal(result["capabilities"], &caps)
	_ = json.Unmarshal(caps["tools"], &tools)
	if caps == nil {
		caps = map[string]json.RawMessage{}
	}
	if tools == nil {
		tools = map[string]json.RawMessage{}
	}
	tools["listChanged"] = json.RawMessage("true")
	caps["tools"], _ = json.Marshal(tools)
	result["capabilities"], _ = json.Marshal(caps)
	out, err := json.Marshal(result)
	if err != nil {
		return raw
	}
	return out
}

func (c *replyCache) noteInitialize(result json.RawMessage) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !bytes.Equal(c.data.Initialize, result) {
		c.data.Initialize = bytes.Clone(result)
		c.saveLocked()
	}
}

// noteList remembers the answer to a list request. Lists that come in
// several pages are not kept: half a list would hide tools.
func (c *replyCache) noteList(req rpcMsg, result json.RawMessage) {
	if c == nil || !cachedListMethods[req.Method] {
		return
	}
	var page struct {
		Cursor     string `json:"cursor"`
		NextCursor string `json:"nextCursor"`
	}
	_ = json.Unmarshal(req.Params, &page)
	_ = json.Unmarshal(result, &page)
	if page.Cursor != "" || page.NextCursor != "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if bytes.Equal(c.data.Lists[req.Method], result) {
		return
	}
	if c.data.Lists == nil {
		c.data.Lists = map[string]json.RawMessage{}
	}
	c.data.Lists[req.Method] = bytes.Clone(result)
	c.saveLocked()
}

func (c *replyCache) saveLocked() {
	if len(c.data.Initialize) == 0 || len(c.data.Lists) == 0 {
		return // not enough to start from yet
	}
	c.data.Version = replyCacheVersion
	b, err := json.Marshal(c.data)
	if err == nil {
		err = writePrivateFile(c.path, b)
	}
	if err != nil {
		c.log.Warn("cannot save the reply cache; the next start needs the upstream", "error", err)
	}
}

// --- upstream side ----------------------------------------------------------

// offlineStart is the part of httpUpstream that is set when the client may
// be answered from the cache.
type offlineStart struct {
	cache *replyCache
	// wait is how long the client waits for a connection.
	wait time.Duration
	// loginPrompt builds the answer to a call that needs an upstream login.
	loginPrompt func(id json.RawMessage, need *LoginRequiredError) json.RawMessage
}

// connectAttempt is one try to open the upstream session. Several calls can
// wait for the same one, and it goes on when they give up: cancelling it
// could lose a refresh token that the server has already rotated.
type connectAttempt struct {
	done chan struct{}
	err  error
}

var errConnectTimeout = errors.New("no answer yet")

// httpStatusError is an HTTP answer that is not a success.
type httpStatusError struct {
	msg  string
	code int
}

func (e *httpStatusError) Error() string { return e.msg }

// isTransient reports whether the reason a connection failed may go away by
// itself or with a login. A wrong URL or a wrong token does not, and is
// better shown at startup.
func isTransient(err error) bool {
	if errors.Is(err, errConnectTimeout) || errors.Is(err, ErrLoginRequired) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	transientCode := func(code int) bool { return code >= 500 || code == http.StatusTooManyRequests }
	var se *httpStatusError
	if errors.As(err, &se) {
		return transientCode(se.code)
	}
	var oe *oauthError
	if errors.As(err, &oe) {
		return transientCode(oe.status)
	}
	var ue *url.Error // DNS, connection refused, TLS, timeouts
	return errors.As(err, &ue)
}

func (u *httpUpstream) isOffline() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.offline
}

// startOrServeCache answers the client's initialize: from the upstream if it
// can be reached in time, else from the cache.
func (u *httpUpstream) startOrServeCache(m rpcMsg) {
	defer u.initSignal.Do(func() { close(u.initDone) })
	err := u.connect()

	// The attempt may succeed at the moment the wait is over. Whether the
	// client gets its answer or the remembered one is decided here, under
	// the lock that the attempt takes to go online.
	u.mu.Lock()
	online, answer := !u.offline, u.initAnswer
	switch {
	case online:
	case isTransient(err):
		u.servedCache = true
	default:
		u.offline = false // failed for good: later messages get the plain error
	}
	served := u.servedCache
	u.mu.Unlock()

	switch {
	case online:
		u.emit(answer)
	case served:
		u.log.Warn("upstream is not available; starting with the remembered tools", "reason", err)
		u.emit(resultResponse(m.ID, u.off.cache.initializeResult()))
	default:
		u.fail(m, kindRequest, u.describe(err))
	}
}

// answerOffline answers a request while there is no upstream session. It
// returns false when the session has been opened and the request can go on.
func (u *httpUpstream) answerOffline(m rpcMsg) bool {
	if m.Method == "ping" {
		u.emit(resultResponse(m.ID, json.RawMessage("{}")))
		return true
	}
	if cachedListMethods[m.Method] {
		// The client asks for these right after it has started; waiting
		// for the upstream again would hold it up for nothing.
		if result := u.off.cache.list(m.Method); result != nil {
			u.emit(resultResponse(m.ID, result))
		} else {
			u.fail(m, kindRequest, fmt.Sprintf("upstream %q is not connected yet", u.rt.name))
		}
		return true
	}
	err := u.connect()
	if err == nil {
		return false
	}
	var login *LoginRequiredError
	if errors.As(err, &login) {
		u.log.Info("upstream login required; prompting the client", "secret", login.Secret)
		u.emit(u.off.loginPrompt(m.ID, login))
		return true
	}
	u.fail(m, kindRequest, u.describe(err)+". Nothing was sent to the server; try again later")
	return true
}

// connect opens the upstream session, or waits for the attempt that is
// already running.
func (u *httpUpstream) connect() error {
	u.mu.Lock()
	if !u.offline {
		u.mu.Unlock()
		return nil
	}
	if u.closed {
		u.mu.Unlock()
		return errClosed
	}
	a := u.attempt
	if a == nil {
		a = &connectAttempt{done: make(chan struct{})}
		u.attempt = a
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			a.err = u.runConnect()
			u.mu.Lock()
			u.attempt = nil
			u.mu.Unlock()
			close(a.done)
		}()
	}
	u.mu.Unlock()

	timer := time.NewTimer(u.off.wait)
	defer timer.Stop()
	select {
	case <-a.done:
		return a.err
	case <-timer.C:
		return fmt.Errorf("%w after %s", errConnectTimeout, u.off.wait)
	case <-u.ctx.Done():
		return errClosed
	}
}

func (u *httpUpstream) runConnect() error {
	ctx, cancel := context.WithTimeout(u.ctx, connectAttemptMax)
	defer cancel()

	u.mu.Lock()
	if u.servedCache {
		// The client was told the remembered version; ask for that one.
		u.initMsg = withProtocolVersion(u.initMsg, u.off.cache.protocol())
	}
	initMsg := u.initMsg
	u.mu.Unlock()

	sid, answer, err := u.openSession(ctx, initMsg)
	if err != nil {
		return err
	}
	am, _ := classify(answer)
	u.off.cache.noteInitialize(am.Result)
	goOnline := func() {
		u.sessionID, u.protocol, u.initAnswer, u.offline = sid, protocolOf(am.Result), answer, false
	}

	u.mu.Lock()
	served := u.servedCache
	if !served {
		goOnline()
	}
	u.mu.Unlock()
	if served {
		// The client has said notifications/initialized to the cache.
		if err := u.sendInitialized(ctx, sid, protocolOf(am.Result)); err != nil {
			return err
		}
		u.mu.Lock()
		goOnline()
		u.initOK = true
		u.mu.Unlock()
		u.log.Info("connected to the upstream")
		u.emit(json.RawMessage(toolsListChangedNotification))
		u.maybeStartGet()
	}
	return nil
}

// openSession sends an initialize request outside the client's flow and
// returns the new session id and the upstream's answer.
func (u *httpUpstream) openSession(ctx context.Context, initMsg json.RawMessage) (string, json.RawMessage, error) {
	resp, err := u.do(ctx, http.MethodPost, initMsg, "", nil)
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		drain(resp)
		u.rt.invalidateCreds()
		if resp, err = u.do(ctx, http.MethodPost, initMsg, "", nil); err != nil {
			return "", nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", nil, u.statusError(resp)
	}
	im, _ := classify(initMsg)
	answer, err := readAnswer(resp, im.ID)
	if err != nil {
		return "", nil, fmt.Errorf("initialize: %w", err)
	}
	if am, _ := classify(answer); len(am.Error) > 0 {
		return "", nil, fmt.Errorf("initialize was refused: %s", am.Error)
	}
	return resp.Header.Get("Mcp-Session-Id"), answer, nil
}

func (u *httpUpstream) sendInitialized(ctx context.Context, sid, protocol string) error {
	var extra map[string]string
	if protocol != "" {
		extra = map[string]string{"MCP-Protocol-Version": protocol}
	}
	resp, err := u.do(ctx, http.MethodPost, json.RawMessage(initializedNotification), sid, extra)
	if err != nil {
		return err
	}
	drain(resp)
	return nil
}

// statusError reads the beginning of an unsuccessful answer.
func (u *httpUpstream) statusError(resp *http.Response) *httpStatusError {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &httpStatusError{
		msg:  fmt.Sprintf("upstream %q returned HTTP %d: %s", u.rt.name, resp.StatusCode, bytes.TrimSpace(snippet)),
		code: resp.StatusCode,
	}
}

// describe is the text a client gets for a connection that failed.
func (u *httpUpstream) describe(err error) string {
	var se *httpStatusError
	if errors.As(err, &se) {
		return err.Error()
	}
	return fmt.Sprintf("cannot call upstream %q: %v", u.rt.name, err)
}

var errAnswerFound = errors.New("found")

// readAnswer reads a POST response up to the answer with the given id.
func readAnswer(resp *http.Response, id json.RawMessage) (json.RawMessage, error) {
	want := idKey(id)
	var answer json.RawMessage
	take := func(raw []byte) bool {
		if m, k := classify(raw); k == kindResponse && idKey(m.ID) == want {
			answer = compactJSON(raw)
			return true
		}
		return false
	}
	switch mt := mediaType(resp.Header.Get("Content-Type")); mt {
	case "text/event-stream":
		err := readSSE(resp.Body, func(ev sseEvent) error {
			if take(ev.Data) {
				return errAnswerFound
			}
			return nil
		})
		if err != nil && !errors.Is(err, errAnswerFound) {
			return nil, err
		}
	case "application/json":
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		msgs, _, err := splitBatch(body)
		if err != nil {
			return nil, err
		}
		for _, raw := range msgs {
			if take(raw) {
				break
			}
		}
	default:
		return nil, fmt.Errorf("unexpected Content-Type %q", mt)
	}
	if answer == nil {
		return nil, errors.New("the response ended without an answer")
	}
	return answer, nil
}

// withProtocolVersion changes params.protocolVersion of an initialize request.
func withProtocolVersion(initMsg json.RawMessage, version string) json.RawMessage {
	m, _ := classify(initMsg)
	if version == "" || len(m.Params) == 0 {
		return initMsg
	}
	v, _ := json.Marshal(version)
	params, err := replaceField(m.Params, "protocolVersion", v)
	if err != nil {
		return initMsg
	}
	out, err := replaceField(initMsg, "params", params)
	if err != nil {
		return initMsg
	}
	return out
}

// --- session side -----------------------------------------------------------

// allowOffline lets the session start from the cache. Call it before the
// client's initialize is sent.
func (s *Session) allowOffline(cache *replyCache, wait time.Duration, loginPrompt func(json.RawMessage, *LoginRequiredError) json.RawMessage) {
	if u, ok := s.up.(*httpUpstream); ok && cache != nil {
		u.off = &offlineStart{cache: cache, wait: wait, loginPrompt: loginPrompt}
	}
}

func (s *Session) isOffline() bool {
	u, ok := s.up.(*httpUpstream)
	return ok && u.isOffline()
}
