// Package gateway implements watchword-gateway: a local MCP gateway that
// Claude Code (or any MCP client) talks to on localhost, while the gateway
// talks to the real MCP servers and adds credentials on the way out.
//
// Upstreams can be remote Streamable HTTP servers (credentials injected as
// headers) or local stdio servers (credentials injected as environment
// variables). Clients reach the gateway over Streamable HTTP (serve) or
// stdio (stdio). For Watchword upstreams the gateway also replaces presigned
// S3 URLs in tool results with short-lived local links and streams the file
// bytes itself, so the model never sees storage credentials.
package gateway

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Version is the gateway version reported in logs and the User-Agent.
const Version = "0.1.0"

// Duration is a time.Duration that unmarshals from YAML strings like "30m".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the gateway configuration file.
type Config struct {
	// Listen is the address the HTTP frontend binds to. Keep it on loopback
	// unless the port is published only to trusted peers (see README).
	Listen string `yaml:"listen"`
	// PublicBaseURL is the base URL put into links handed to the model
	// (file links). It must be reachable from where the model's shell runs.
	PublicBaseURL string `yaml:"public_base_url"`
	// AllowedHosts lists Host header values accepted (DNS rebinding guard).
	// Loopback names and the hosts of PublicBaseURL and Listen are always
	// allowed. "*" disables the check.
	AllowedHosts []string `yaml:"allowed_hosts"`
	// AllowedOrigins lists browser Origin values accepted. Requests without
	// an Origin header (CLI clients) are always accepted.
	AllowedOrigins []string `yaml:"allowed_origins"`
	// LocalToken, when set, must be sent by clients as
	// "Authorization: Bearer <token>" on /mcp routes of servers whose
	// client_auth is local_token (the default when local_token is set).
	// Templates allowed.
	LocalToken string `yaml:"local_token"`
	// LoginBaseURL is the base of login links shown to the user
	// (/oauth/login/<secret>). It must open in the user's browser.
	// Default: public_base_url.
	LoginBaseURL    string   `yaml:"login_base_url"`
	SessionIdleTTL  Duration `yaml:"session_idle_ttl"`
	MaxRequestBytes int64    `yaml:"max_request_bytes"`
	// DefaultServer is served at /mcp and used by `stdio` without --server.
	// Defaults to the only server when exactly one is configured.
	DefaultServer string `yaml:"default_server"`

	Log         LogConfig                `yaml:"log"`
	Stdio       StdioFrontendConfig      `yaml:"stdio"`
	ClientOAuth ClientOAuthConfig        `yaml:"client_oauth"`
	Secrets     map[string]SecretConfig  `yaml:"secrets"`
	Servers     map[string]*ServerConfig `yaml:"servers"`

	allowedHosts map[string]bool
}

type LogConfig struct {
	Level  string `yaml:"level"`  // debug | info | warn | error
	Format string `yaml:"format"` // text | json
}

// StdioFrontendConfig configures `watchword-gateway stdio`. In that mode
// MCP runs over stdin/stdout, but file links still need an HTTP listener.
type StdioFrontendConfig struct {
	FilesListen   string `yaml:"files_listen"`    // default 127.0.0.1:0 (random port)
	PublicBaseURL string `yaml:"public_base_url"` // default http://<actual files_listen address>

	// OfflineStart lets a session start from the upstream's remembered
	// answers when the upstream cannot be used (offline.go). Default: true.
	OfflineStart *bool `yaml:"offline_start"`
	// CacheDir holds the remembered answers.
	// Default: <user cache dir>/watchword-gateway.
	CacheDir string `yaml:"cache_dir"`
	// ConnectTimeout is how long a client that can be answered offline
	// waits for the upstream. Keep it below the client's startup timeout.
	ConnectTimeout Duration `yaml:"connect_timeout"`
}

// ServerConfig describes one upstream MCP server.
type ServerConfig struct {
	Type string `yaml:"type"` // http | stdio (inferred from url/command when empty)

	// http
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
	// urlShown: the client has the URL in its own settings (--url), so
	// errors may name it.
	urlShown bool

	// stdio
	Command        string            `yaml:"command"`
	Args           []string          `yaml:"args"`
	Env            map[string]string `yaml:"env"`
	EnvPassthrough []string          `yaml:"env_passthrough"`
	Dir            string            `yaml:"dir"`

	// MaxSessions bounds concurrent client sessions (each stdio session is
	// a separate child process).
	MaxSessions int `yaml:"max_sessions"`

	// ClientAuth is how MCP clients authenticate to this endpoint:
	//   none        - no authentication (loopback is the boundary)
	//   local_token - Authorization: Bearer <local_token>
	//   oauth       - OAuth 2 tokens issued by the gateway itself; the
	//                 upstream login runs inside the client's OAuth flow
	// Default: local_token when local_token is set, else none.
	ClientAuth string `yaml:"client_auth"`
	// LoginPrompt is how the client learns that an upstream OAuth login is
	// needed: auto | elicitation | challenge | error (see docs/client-login.md).
	LoginPrompt string `yaml:"login_prompt"`

	Files            FilesConfig       `yaml:"files"`
	ToolDescriptions map[string]string `yaml:"tool_descriptions"`
}

// FilesConfig controls rewriting of Watchword file links.
type FilesConfig struct {
	// Rewrite replaces upload_url/download_url in tool results with local
	// /f/<id> links and drops proxy_url/proxy_upload_url.
	Rewrite bool `yaml:"rewrite"`
	// Mode chooses where the gateway sends the bytes:
	//   direct         - presigned S3 URL only
	//   upstream_proxy - the server's HMAC proxy URL (/dl, /ul) when present
	//   auto (default) - presigned URL; downloads fall back to the proxy URL
	//                    when storage is unreachable
	Mode string `yaml:"mode"`
	// LinkTTL caps how long a local link lives (also capped by the
	// presigned URL's own expiry).
	LinkTTL Duration `yaml:"link_ttl"`
	// MaxSpoolBytes caps uploads sent without Content-Length (chunked),
	// which are spooled to a temp file because S3 needs a length.
	MaxSpoolBytes int64 `yaml:"max_spool_bytes"`
}

// DefaultEnvPassthrough is the set of variables a stdio child inherits from
// the gateway when env_passthrough is not set. Secrets in the gateway's own
// environment are deliberately not passed on.
var DefaultEnvPassthrough = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ",
	"LANG", "LC_ALL", "LC_CTYPE",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
}

// Overrides are values from flags or environment that win over the file.
type Overrides struct {
	Listen        string
	PublicBaseURL string
}

var serverNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// LoadConfig reads, defaults and validates a config file.
func LoadConfig(path string, ov Overrides) (*Config, error) {
	if path == "" {
		return nil, errors.New("no config file given (use --config or WATCHWORD_GW_CONFIG, or --url for one server)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	return ParseConfig(data, ov)
}

// ParseConfig parses config YAML. Unknown keys are rejected to catch typos.
func ParseConfig(data []byte, ov Overrides) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if err := cfg.apply(ov); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// apply sets the overrides, fills in the defaults and validates.
func (c *Config) apply(ov Overrides) error {
	if ov.Listen != "" {
		c.Listen = ov.Listen
	}
	if ov.PublicBaseURL != "" {
		c.PublicBaseURL = ov.PublicBaseURL
	}
	return c.finalize()
}

func (c *Config) finalize() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3001"
	}
	if c.SessionIdleTTL == 0 {
		c.SessionIdleTTL = Duration(30 * time.Minute)
	}
	if c.MaxRequestBytes == 0 {
		c.MaxRequestBytes = 64 << 20
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
	if c.Stdio.FilesListen == "" {
		c.Stdio.FilesListen = "127.0.0.1:0"
	}
	if c.Stdio.OfflineStart == nil {
		on := true
		c.Stdio.OfflineStart = &on
	}
	c.Stdio.CacheDir = expandHome(c.Stdio.CacheDir)
	switch {
	case c.Stdio.ConnectTimeout == 0:
		c.Stdio.ConnectTimeout = Duration(10 * time.Second)
	case c.Stdio.ConnectTimeout < 0:
		return errors.New("stdio.connect_timeout must be positive")
	}

	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen %q: %w", c.Listen, err)
	}
	if c.PublicBaseURL == "" {
		h := host
		if h == "" || h == "0.0.0.0" || h == "::" {
			h = "127.0.0.1"
		}
		c.PublicBaseURL = "http://" + net.JoinHostPort(h, port)
	}
	c.PublicBaseURL = strings.TrimRight(c.PublicBaseURL, "/")
	c.Stdio.PublicBaseURL = strings.TrimRight(c.Stdio.PublicBaseURL, "/")
	if c.LoginBaseURL == "" {
		c.LoginBaseURL = c.PublicBaseURL
	}
	c.LoginBaseURL = strings.TrimRight(c.LoginBaseURL, "/")

	c.allowedHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	for _, u := range []string{c.PublicBaseURL, c.Stdio.PublicBaseURL, c.LoginBaseURL} {
		if u == "" {
			continue
		}
		pu, err := url.Parse(u)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https") {
			return fmt.Errorf("public_base_url/login_base_url %q must be an absolute http(s) URL", u)
		}
		c.allowedHosts[strings.ToLower(pu.Hostname())] = true
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		c.allowedHosts[strings.ToLower(host)] = true
	}
	for _, h := range c.AllowedHosts {
		c.allowedHosts[strings.ToLower(strings.Trim(h, "[]"))] = true
	}

	if len(c.Servers) == 0 {
		return errors.New("no servers configured")
	}
	for name, s := range c.Servers {
		if !serverNameRe.MatchString(name) {
			return fmt.Errorf("server name %q: use letters, digits, '-' or '_'", name)
		}
		if s == nil {
			return fmt.Errorf("server %q: empty definition", name)
		}
		if err := s.finalize(name); err != nil {
			return err
		}
	}
	usesClientOAuth := false
	for name, s := range c.Servers {
		if err := s.finalizeClientAuth(name, c.LocalToken != ""); err != nil {
			return err
		}
		usesClientOAuth = usesClientOAuth || s.ClientAuth == "oauth"
	}
	if err := c.ClientOAuth.finalize(usesClientOAuth); err != nil {
		return err
	}
	if c.DefaultServer == "" && len(c.Servers) == 1 {
		for name := range c.Servers {
			c.DefaultServer = name
		}
	}
	if c.DefaultServer != "" && c.Servers[c.DefaultServer] == nil {
		return fmt.Errorf("default_server %q is not defined", c.DefaultServer)
	}

	for name, s := range c.Secrets {
		if err := s.validate(); err != nil {
			return fmt.Errorf("secret %q: %w", name, err)
		}
		if s.OAuth != nil {
			if err := s.OAuth.finalize(name, c); err != nil {
				return fmt.Errorf("secret %q: %w", name, err)
			}
		}
	}
	for _, ref := range c.templateRefs() {
		if _, ok := c.Secrets[ref.name]; !ok {
			return fmt.Errorf("%s references undefined secret %q", ref.where, ref.name)
		}
	}
	return nil
}

func (s *ServerConfig) finalize(name string) error {
	if s.Type == "" {
		switch {
		case s.URL != "" && s.Command == "":
			s.Type = "http"
		case s.Command != "" && s.URL == "":
			s.Type = "stdio"
		}
	}
	switch s.Type {
	case "http":
		if s.URL == "" {
			return fmt.Errorf("server %q: type http needs url", name)
		}
		if !strings.Contains(s.URL, "${") {
			u, err := url.Parse(s.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("server %q: url %q must be an absolute http(s) URL", name, s.URL)
			}
		}
		if s.Command != "" {
			return fmt.Errorf("server %q: type http does not take command", name)
		}
	case "stdio":
		if s.Command == "" {
			return fmt.Errorf("server %q: type stdio needs command", name)
		}
		if s.URL != "" || len(s.Headers) > 0 {
			return fmt.Errorf("server %q: type stdio does not take url/headers", name)
		}
	default:
		return fmt.Errorf("server %q: type must be http or stdio (got %q)", name, s.Type)
	}
	if s.EnvPassthrough == nil {
		s.EnvPassthrough = DefaultEnvPassthrough
	}
	if s.MaxSessions == 0 {
		s.MaxSessions = 16
	}
	switch s.Files.Mode {
	case "":
		s.Files.Mode = "auto"
	case "auto", "direct", "upstream_proxy":
	default:
		return fmt.Errorf("server %q: files.mode must be auto, direct or upstream_proxy", name)
	}
	if s.Files.LinkTTL == 0 {
		s.Files.LinkTTL = Duration(15 * time.Minute)
	}
	if s.Files.MaxSpoolBytes == 0 {
		s.Files.MaxSpoolBytes = 1 << 30
	}
	if s.Files.Rewrite {
		// With rewritten links the upstream's descriptions (presigned S3,
		// Cloudflare fallback) would mislead the model; explicit
		// tool_descriptions still win.
		if s.ToolDescriptions == nil {
			s.ToolDescriptions = map[string]string{}
		}
		for k, v := range WatchwordToolDescriptions {
			if _, ok := s.ToolDescriptions[k]; !ok {
				s.ToolDescriptions[k] = v
			}
		}
	}
	return nil
}

func (s *ServerConfig) finalizeClientAuth(name string, haveLocalToken bool) error {
	switch s.ClientAuth {
	case "":
		s.ClientAuth = "none"
		if haveLocalToken {
			s.ClientAuth = "local_token"
		}
	case "none", "oauth":
	case "local_token":
		if !haveLocalToken {
			return fmt.Errorf("server %q: client_auth local_token needs local_token", name)
		}
	default:
		return fmt.Errorf("server %q: client_auth must be none, local_token or oauth", name)
	}
	switch s.LoginPrompt {
	case "":
		s.LoginPrompt = "auto"
	case "auto", "elicitation", "error":
	case "challenge":
		if s.ClientAuth != "oauth" {
			return fmt.Errorf("server %q: login_prompt challenge needs client_auth oauth", name)
		}
	default:
		return fmt.Errorf("server %q: login_prompt must be auto, elicitation, challenge or error", name)
	}
	return nil
}

// expandHome replaces a leading "~/" with the home directory.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

type templateRef struct{ where, name string }

// templateRefs lists every ${secret:NAME} used anywhere in the config.
func (c *Config) templateRefs() []templateRef {
	var refs []templateRef
	add := func(where, tmpl string) {
		for _, n := range secretNames(tmpl) {
			refs = append(refs, templateRef{where, n})
		}
	}
	add("local_token", c.LocalToken)
	secretNamesSorted := make([]string, 0, len(c.Secrets))
	for n := range c.Secrets {
		secretNamesSorted = append(secretNamesSorted, n)
	}
	sort.Strings(secretNamesSorted)
	for _, n := range secretNamesSorted {
		if o := c.Secrets[n].OAuth; o != nil {
			add("secrets."+n+".oauth.client_secret", o.ClientSecret)
		}
	}
	names := make([]string, 0, len(c.Servers))
	for n := range c.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := c.Servers[n]
		add("servers."+n+".url", s.URL)
		for k, v := range s.Headers {
			add("servers."+n+".headers."+k, v)
		}
		for k, v := range s.Env {
			add("servers."+n+".env."+k, v)
		}
		for i, a := range s.Args {
			add(fmt.Sprintf("servers.%s.args[%d]", n, i), a)
		}
	}
	return refs
}

// HostAllowed reports whether a Host header value passes the rebinding guard.
func (c *Config) HostAllowed(hostport string) bool {
	if c.allowedHosts["*"] {
		return true
	}
	h := hostport
	if hh, _, err := net.SplitHostPort(hostport); err == nil {
		h = hh
	}
	return c.allowedHosts[strings.ToLower(strings.Trim(h, "[]"))]
}

// OriginAllowed reports whether a browser Origin header value is accepted.
func (c *Config) OriginAllowed(origin string) bool {
	for _, o := range c.AllowedOrigins {
		if o == "*" || strings.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

// listenIsLoopback reports whether Listen binds only to loopback.
func (c *Config) listenIsLoopback() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
