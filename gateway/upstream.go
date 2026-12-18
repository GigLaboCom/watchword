package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Upstream is one client session's connection to an upstream MCP server.
// Messages are compact JSON-RPC messages in both directions.
type Upstream interface {
	// Send forwards a client message. It must not block on the response.
	Send(ctx context.Context, msg json.RawMessage) error
	// Messages yields everything the server sends (responses, requests,
	// notifications). It is closed when the connection is gone.
	Messages() <-chan json.RawMessage
	// OpenStream tells the upstream that the client can take
	// server-initiated messages at any time (it opened a GET stream, or it
	// is a stdio client). Until then the HTTP upstream opens no GET stream,
	// so the server sends everything on POST responses, which the client
	// does read.
	OpenStream()
	// Close ends the session (HTTP DELETE / stops the child process).
	Close() error
}

var (
	errClosed          = errors.New("upstream session closed")
	errTooManySessions = errors.New("too many sessions for this server")
)

// serverRuntime holds per-server state shared by all its sessions.
type serverRuntime struct {
	name    string
	cfg     *ServerConfig
	secrets *Secrets
	client  *http.Client
	log     *slog.Logger
	slots   chan struct{}
	// oauthSecrets are the authorization_code OAuth secrets this server
	// uses; they decide whether a login prompt is needed (login_gate.go).
	oauthSecrets []string
}

func newServerRuntime(name string, cfg *ServerConfig, secrets *Secrets, log *slog.Logger) *serverRuntime {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	return &serverRuntime{
		name:    name,
		cfg:     cfg,
		secrets: secrets,
		// No overall timeout: responses may be long SSE streams. Requests
		// are bound by their contexts instead.
		client:       &http.Client{Transport: tr},
		log:          log.With("server", name),
		slots:        make(chan struct{}, cfg.MaxSessions),
		oauthSecrets: oauthSecretNames(cfg, secrets),
	}
}

func (rt *serverRuntime) acquire() bool {
	select {
	case rt.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (rt *serverRuntime) release() { <-rt.slots }

func (rt *serverRuntime) newUpstream(ctx context.Context) (Upstream, error) {
	if rt.cfg.Type == "stdio" {
		return startStdioUpstream(ctx, rt)
	}
	return newHTTPUpstream(rt), nil
}

// invalidateCreds drops cached secrets used in this server's URL and headers,
// so the next request fetches fresh ones (after an upstream 401).
func (rt *serverRuntime) invalidateCreds() {
	names := secretNames(rt.cfg.URL)
	for _, v := range rt.cfg.Headers {
		names = append(names, secretNames(v)...)
	}
	rt.secrets.Invalidate(names...)
}
