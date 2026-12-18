package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// stdioUpstream runs a local stdio MCP server as a child process, one per
// client session (stdio servers serve exactly one client). Credentials reach
// the child as environment variables resolved from the gateway's secrets, so
// the MCP client config never contains them.
type stdioUpstream struct {
	rt        *serverRuntime
	log       *slog.Logger
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	wmu       sync.Mutex
	msgs      chan json.RawMessage
	exited    chan struct{}
	closeOnce sync.Once
}

func startStdioUpstream(ctx context.Context, rt *serverRuntime) (*stdioUpstream, error) {
	cfg := rt.cfg
	env, err := buildEnv(ctx, rt.secrets, cfg)
	if err != nil {
		return nil, err
	}
	args := make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		if args[i], err = rt.secrets.Expand(ctx, a); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(cfg.Command, args...)
	cmd.Env = env
	cmd.Dir = cfg.Dir
	setProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", cfg.Command, err)
	}
	u := &stdioUpstream{
		rt:     rt,
		log:    rt.log.With("pid", cmd.Process.Pid),
		cmd:    cmd,
		stdin:  stdin,
		msgs:   make(chan json.RawMessage, 64),
		exited: make(chan struct{}),
	}
	u.log.Info("stdio server started", "command", cfg.Command)

	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); u.readStdout(stdout) }()
	go func() { defer readers.Done(); u.readStderr(stderr) }()
	go func() {
		readers.Wait()
		err := cmd.Wait()
		u.log.Info("stdio server exited", "error", err)
		close(u.exited)
		close(u.msgs)
	}()
	return u, nil
}

func buildEnv(ctx context.Context, secrets *Secrets, cfg *ServerConfig) ([]string, error) {
	env := map[string]string{}
	for _, k := range cfg.EnvPassthrough {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for k, tmpl := range cfg.Env {
		v, err := secrets.Expand(ctx, tmpl)
		if err != nil {
			return nil, err
		}
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out, nil
}

func (u *stdioUpstream) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			if json.Valid(line) {
				u.msgs <- compactJSON(line)
			} else {
				u.log.Warn("ignoring non-JSON line on server stdout", "line", truncate(string(line), 200))
			}
		}
		if err != nil {
			return
		}
	}
}

func (u *stdioUpstream) readStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		u.log.Info("stdio server stderr", "line", truncate(sc.Text(), 500))
	}
}

func (u *stdioUpstream) Messages() <-chan json.RawMessage { return u.msgs }

// OpenStream is a no-op: a stdio server can always write to its stdout.
func (u *stdioUpstream) OpenStream() {}

func (u *stdioUpstream) Send(_ context.Context, msg json.RawMessage) error {
	select {
	case <-u.exited:
		return errClosed
	default:
	}
	line := append(compactJSON(msg), '\n')
	u.wmu.Lock()
	defer u.wmu.Unlock()
	if _, err := u.stdin.Write(line); err != nil {
		return fmt.Errorf("writing to stdio server: %w", err)
	}
	return nil
}

// Close closes stdin (well-behaved servers exit on EOF), then escalates to
// SIGTERM and SIGKILL for the whole process group.
func (u *stdioUpstream) Close() error {
	u.closeOnce.Do(func() {
		u.wmu.Lock()
		_ = u.stdin.Close()
		u.wmu.Unlock()
		go func() {
			select {
			case <-u.exited:
				return
			case <-time.After(2 * time.Second):
			}
			terminateProcess(u.cmd)
			select {
			case <-u.exited:
			case <-time.After(3 * time.Second):
				killProcess(u.cmd)
			}
		}()
	})
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
