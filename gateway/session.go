package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

var errSessionClosed = errors.New("session closed")

// Session is one client session bound to one upstream connection. It routes
// each response to the client stream that sent the request, applies response
// filters (file link rewriting, tool description overrides) and hands
// server-initiated messages to whichever client stream is listening.
//
// Everything from the upstream is processed by one goroutine (pump), and a
// client stream receives responses and server messages through one channel,
// so a client sees them in the order the server sent them (e.g. a progress
// notification before the tool result).
type Session struct {
	id         string
	rt         *serverRuntime
	up         Upstream
	log        *slog.Logger
	files      *FileStore
	publicBase string // base for file links; "" disables rewriting

	mu        sync.Mutex
	closed    bool
	pending   map[string]*pendingReq
	getLs     []*listener
	postLs    []*listener
	backlog   []json.RawMessage
	lastUsed  time.Time
	active    int
	done      chan struct{}
	closeOnce sync.Once

	// caps are the client's capabilities from its initialize request.
	caps clientCaps
	// elicitations maps an OAuth secret to the id of the URL elicitation
	// the client was sent for it (login_gate.go).
	elicitations map[string]string
}

type pendingReq struct {
	id     json.RawMessage
	method string
	sink   *listener
}

// delivery is one message for a client stream. response is true for the
// answer to a request this stream sent.
type delivery struct {
	raw      json.RawMessage
	response bool
}

type listener struct {
	ch     chan delivery
	closed bool // guarded by Session.mu
}

const (
	maxBacklog     = 256
	listenerBuffer = 1024
)

func newSession(ctx context.Context, rt *serverRuntime, files *FileStore, publicBase string) (*Session, error) {
	if !rt.acquire() {
		return nil, errTooManySessions
	}
	up, err := rt.newUpstream(ctx)
	if err != nil {
		rt.release()
		return nil, err
	}
	id := randomID(16)
	s := &Session{
		id:         id,
		rt:         rt,
		up:         up,
		log:        rt.log.With("session", id[:8]),
		files:      files,
		publicBase: publicBase,
		pending:    map[string]*pendingReq{},
		lastUsed:   time.Now(),
		done:       make(chan struct{}),
	}
	go s.pump()
	return s, nil
}

// Send forwards a client message. If it is a request, its response will be
// delivered to sink; isRequest tells the caller to expect it.
func (s *Session) Send(ctx context.Context, raw json.RawMessage, sink *listener) (isRequest bool, err error) {
	m, kind := classify(raw)
	if kind == kindInvalid {
		return false, fmt.Errorf("not a JSON-RPC message")
	}
	key := idKey(m.ID)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, errSessionClosed
	}
	if kind == kindRequest {
		if _, dup := s.pending[key]; dup {
			s.mu.Unlock()
			return false, fmt.Errorf("duplicate request id %s", key)
		}
		s.pending[key] = &pendingReq{id: m.ID, method: m.Method, sink: sink}
	}
	s.lastUsed = time.Now()
	s.mu.Unlock()

	if err := s.up.Send(ctx, compactJSON(raw)); err != nil {
		if kind == kindRequest {
			s.mu.Lock()
			delete(s.pending, key)
			s.mu.Unlock()
		}
		return false, err
	}
	return kind == kindRequest, nil
}

func (s *Session) pump() {
	for raw := range s.up.Messages() {
		m, kind := classify(raw)
		if kind == kindResponse && m.hasID() {
			key := idKey(m.ID)
			s.mu.Lock()
			p := s.pending[key]
			delete(s.pending, key)
			s.mu.Unlock()
			if p != nil {
				s.respond(p, s.filterResponse(p, m, raw))
				continue
			}
		}
		s.deliver(raw)
	}

	s.mu.Lock()
	s.closed = true
	pend := s.pending
	s.pending = map[string]*pendingReq{}
	s.mu.Unlock()
	for _, p := range pend {
		s.respond(p, errorResponse(p.id, codeGatewayError, fmt.Sprintf("connection to upstream %q closed", s.rt.name)))
	}
	s.closeOnce.Do(func() { _ = s.up.Close() })
	s.rt.release()
	close(s.done)
}

func (s *Session) respond(p *pendingReq, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.sink.closed {
		s.log.Debug("dropping response: client stream is gone", "method", p.method)
		return
	}
	select {
	case p.sink.ch <- delivery{raw: raw, response: true}:
	default:
		s.log.Warn("dropping response: client stream is not reading", "method", p.method)
	}
}

// deliver hands a server-initiated message to one listening client stream:
// a GET stream if open, else the most recent in-flight POST stream, else
// the backlog (flushed to the next stream that opens).
func (s *Session) deliver(raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var l *listener
	switch {
	case len(s.getLs) > 0:
		l = s.getLs[0]
	case len(s.postLs) > 0:
		l = s.postLs[len(s.postLs)-1]
	}
	if l != nil {
		select {
		case l.ch <- delivery{raw: raw}:
			return
		default:
		}
	}
	if len(s.backlog) >= maxBacklog {
		s.log.Warn("dropping server message: no client stream is reading")
		s.backlog = s.backlog[1:]
	}
	s.backlog = append(s.backlog, raw)
}

// listen registers a client stream. get=true for long-lived streams (HTTP
// GET, stdio), which are preferred for server-initiated messages; false for
// a POST response stream. Register before sending requests whose responses
// should go to it. The returned func unregisters it; unread server messages
// go back to the backlog, unread responses are dropped.
func (s *Session) listen(get bool) (*listener, func()) {
	l := newListener()
	return l, s.attach(l, get)
}

func newListener() *listener { return &listener{ch: make(chan delivery, listenerBuffer)} }

// attach registers an existing listener (see listen).
func (s *Session) attach(l *listener, get bool) func() {
	s.mu.Lock()
	if get {
		s.getLs = append(s.getLs, l)
	} else {
		s.postLs = append(s.postLs, l)
	}
	if get {
		defer s.up.OpenStream()
	}
	for len(s.backlog) > 0 {
		select {
		case l.ch <- delivery{raw: s.backlog[0]}:
			s.backlog = s.backlog[1:]
			continue
		default:
		}
		break
	}
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		l.closed = true
		s.getLs = removeListener(s.getLs, l)
		s.postLs = removeListener(s.postLs, l)
		var unread []json.RawMessage
		for {
			select {
			case d := <-l.ch:
				if !d.response {
					unread = append(unread, d.raw)
				}
				continue
			default:
			}
			break
		}
		if len(unread) > 0 {
			s.backlog = append(unread, s.backlog...)
		}
	}
}

func removeListener(ls []*listener, l *listener) []*listener {
	for i, x := range ls {
		if x == l {
			return append(ls[:i:i], ls[i+1:]...)
		}
	}
	return ls
}

func (s *Session) beginActive() {
	s.mu.Lock()
	s.active++
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

func (s *Session) endActive() {
	s.mu.Lock()
	s.active--
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

func (s *Session) idleSince(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active > 0 {
		return 0
	}
	return now.Sub(s.lastUsed)
}

// Done is closed when the upstream connection is gone.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close ends the session; pending requests get error responses.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.closeOnce.Do(func() { _ = s.up.Close() })
}

func (s *Session) filterResponse(p *pendingReq, m rpcMsg, raw json.RawMessage) json.RawMessage {
	if len(m.Result) == 0 {
		return raw
	}
	var newResult json.RawMessage
	switch p.method {
	case "tools/list":
		if len(s.rt.cfg.ToolDescriptions) > 0 {
			newResult = overrideToolDescriptions(m.Result, s.rt.cfg.ToolDescriptions)
		}
	case "tools/call":
		if s.rt.cfg.Files.Rewrite && s.files != nil && s.publicBase != "" {
			newResult = s.rewriteFileLinks(m.Result)
		}
	}
	if newResult == nil {
		return raw
	}
	out, err := replaceField(raw, "result", newResult)
	if err != nil {
		s.log.Warn("could not rewrite response", "error", err)
		return raw
	}
	return out
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
