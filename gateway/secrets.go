package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// SecretConfig defines where one secret comes from. Exactly one source.
type SecretConfig struct {
	Value   string      `yaml:"value"`   // literal; avoid for real secrets
	Env     string      `yaml:"env"`     // environment variable of the gateway process
	File    string      `yaml:"file"`    // e.g. /run/secrets/watchword_token; re-read on use
	Command CommandSpec `yaml:"command"` // stdout of a command, e.g. `op read ...`
	// OAuth obtains and refreshes an OAuth 2 access token (see oauth.go).
	OAuth *OAuthConfig `yaml:"oauth"`
	// Cache is how long a command result is reused. 0 = until the upstream
	// rejects it (HTTP 401), then the command runs again.
	Cache Duration `yaml:"cache"`
}

// CommandSpec is a command given either as a list (exec directly) or as a
// string (run with /bin/sh -c).
type CommandSpec []string

func (c *CommandSpec) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		if s != "" {
			*c = CommandSpec{"/bin/sh", "-c", s}
		}
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*c = l
		return nil
	}
	return errors.New("command must be a string or a list")
}

func (s SecretConfig) validate() error {
	n := 0
	for _, set := range []bool{s.Value != "", s.Env != "", s.File != "", len(s.Command) > 0, s.OAuth != nil} {
		if set {
			n++
		}
	}
	if n != 1 {
		return errors.New("set exactly one of value, env, file, command, oauth")
	}
	return nil
}

func (s SecretConfig) source() string {
	switch {
	case s.Value != "":
		return "value"
	case s.Env != "":
		return "env " + s.Env
	case s.File != "":
		return "file " + s.File
	case s.OAuth != nil:
		return "oauth (" + s.OAuth.Grant + ")"
	default:
		return "command " + s.Command.String()
	}
}

func (c CommandSpec) String() string {
	if len(c) == 3 && c[0] == "/bin/sh" && c[1] == "-c" {
		return c[2]
	}
	return strings.Join(c, " ")
}

// Secrets resolves and caches secrets and expands templates.
type Secrets struct {
	cfg            map[string]SecretConfig
	oauth          map[string]*oauthProvider
	commandTimeout time.Duration

	mu    sync.Mutex
	cache map[string]cachedSecret
}

type cachedSecret struct {
	value string
	at    time.Time
}

// NewSecrets builds the resolver for a finalized config.
func NewSecrets(c *Config, log *slog.Logger) *Secrets {
	s := &Secrets{
		cfg:            c.Secrets,
		oauth:          map[string]*oauthProvider{},
		commandTimeout: 10 * time.Second,
		cache:          map[string]cachedSecret{},
	}
	for name, sc := range c.Secrets {
		if sc.OAuth != nil {
			discoveryURL := ""
			if sc.OAuth.Server != "" {
				discoveryURL = c.Servers[sc.OAuth.Server].URL
			}
			s.oauth[name] = newOAuthProvider(name, sc.OAuth, discoveryURL, s, log)
		}
	}
	return s
}

// Get returns the current value of a secret.
func (s *Secrets) Get(ctx context.Context, name string) (string, error) {
	sc, ok := s.cfg[name]
	if !ok {
		return "", fmt.Errorf("undefined secret %q", name)
	}
	switch {
	case sc.Value != "":
		return sc.Value, nil
	case sc.Env != "":
		v, ok := os.LookupEnv(sc.Env)
		if !ok || v == "" {
			return "", fmt.Errorf("secret %q: environment variable %s is empty", name, sc.Env)
		}
		return v, nil
	case sc.OAuth != nil:
		return s.oauth[name].Token(ctx)
	case sc.File != "":
		b, err := os.ReadFile(sc.File)
		if err != nil {
			return "", fmt.Errorf("secret %q: %w", name, err)
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return "", fmt.Errorf("secret %q: file %s is empty", name, sc.File)
		}
		return v, nil
	}

	s.mu.Lock()
	if c, ok := s.cache[name]; ok && (sc.Cache == 0 || time.Since(c.at) < sc.Cache.D()) {
		s.mu.Unlock()
		return c.value, nil
	}
	s.mu.Unlock()

	v, err := s.runCommand(ctx, name, sc.Command)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.cache[name] = cachedSecret{value: v, at: time.Now()}
	s.mu.Unlock()
	return v, nil
}

func (s *Secrets) runCommand(ctx context.Context, name string, cmdSpec CommandSpec) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdSpec[0], cmdSpec[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return "", fmt.Errorf("secret %q: command failed: %v: %s", name, err, msg)
	}
	v := strings.TrimRight(stdout.String(), "\r\n")
	if v == "" {
		return "", fmt.Errorf("secret %q: command printed nothing", name)
	}
	return v, nil
}

// Invalidate drops cached values so the next Get re-runs the command or,
// for OAuth secrets, refreshes the access token.
func (s *Secrets) Invalidate(names ...string) {
	s.mu.Lock()
	for _, n := range names {
		delete(s.cache, n)
	}
	s.mu.Unlock()
	for _, n := range names {
		if p := s.oauth[n]; p != nil {
			p.markStale()
		}
	}
}

// OAuth returns the provider of an OAuth secret, or nil.
func (s *Secrets) OAuth(name string) *oauthProvider { return s.oauth[name] }

var templateRe = regexp.MustCompile(`\$\{(secret|env):([A-Za-z0-9_.\-]+)\}`)

// Expand replaces ${secret:NAME} and ${env:NAME} in tmpl.
func (s *Secrets) Expand(ctx context.Context, tmpl string) (string, error) {
	if !strings.Contains(tmpl, "${") {
		return tmpl, nil
	}
	var firstErr error
	out := templateRe.ReplaceAllStringFunc(tmpl, func(m string) string {
		sub := templateRe.FindStringSubmatch(m)
		switch sub[1] {
		case "env":
			return os.Getenv(sub[2])
		default:
			v, err := s.Get(ctx, sub[2])
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return v
		}
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// secretNames lists the secret names referenced by a template.
func secretNames(tmpl string) []string {
	var names []string
	for _, m := range templateRe.FindAllStringSubmatch(tmpl, -1) {
		if m[1] == "secret" {
			names = append(names, m[2])
		}
	}
	return names
}

// writePrivateFile replaces a file atomically. The file gets mode 0600 and
// a missing directory 0700.
func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
