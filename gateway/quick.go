package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// QuickOptions describe one HTTP server on the command line, for a gateway
// without a config file. There is no option for the token itself: arguments
// are visible to other processes and stay in the MCP client's config.
type QuickOptions struct {
	Name string // server and secret name; default "watchword"

	// Exactly one of these. URLEnv names an environment variable, so that
	// the address is not in the command line and in the client's settings.
	URL    string
	URLEnv string

	// At most one of these; none means the server needs no credentials.
	TokenFile    string
	TokenEnv     string
	TokenCommand string
	OAuth        bool

	Scopes       string // for OAuth, separated by spaces or commas
	RewriteFiles bool
}

// QuickConfig builds the config that the options stand for.
func QuickConfig(q QuickOptions, ov Overrides) (*Config, error) {
	urlArg := "--url " + shellQuote(q.URL)
	if q.URLEnv != "" {
		if q.URL != "" {
			return nil, errors.New("use either --url or --url-env")
		}
		if q.URL = strings.TrimSpace(os.Getenv(q.URLEnv)); q.URL == "" {
			return nil, fmt.Errorf("--url-env: environment variable %s is empty", q.URLEnv)
		}
		urlArg = "--url-env " + shellQuote(q.URLEnv)
	}
	if q.URL == "" {
		return nil, errors.New("--url is missing")
	}
	if q.Name == "" {
		q.Name = "watchword"
	}
	secret := SecretConfig{File: expandHome(q.TokenFile), Env: q.TokenEnv}
	if q.TokenCommand != "" {
		secret.Command = CommandSpec{"/bin/sh", "-c", q.TokenCommand}
	}
	if q.OAuth {
		store, err := quickTokenStore(q.Name, q.URL)
		if err != nil {
			return nil, err
		}
		args := urlArg + " --oauth"
		if q.Name != "watchword" {
			args += " --server " + shellQuote(q.Name)
		}
		scopes := strings.FieldsFunc(q.Scopes, func(r rune) bool { return r == ' ' || r == ',' })
		if len(scopes) > 0 {
			args += " --scopes " + shellQuote(strings.Join(scopes, " "))
		}
		secret.OAuth = &OAuthConfig{Server: q.Name, Scopes: scopes, TokenStore: store, loginArgs: args}
	} else if q.Scopes != "" {
		return nil, errors.New("--scopes needs --oauth")
	}

	cfg := &Config{Servers: map[string]*ServerConfig{q.Name: {
		URL:      q.URL,
		Files:    FilesConfig{Rewrite: q.RewriteFiles},
		urlShown: q.URLEnv == "",
	}}}
	if q.TokenFile != "" || q.TokenEnv != "" || q.TokenCommand != "" || q.OAuth {
		if secret.validate() != nil {
			return nil, errors.New("use only one of --token-file, --token-env, --token-command, --oauth")
		}
		cfg.Secrets = map[string]SecretConfig{q.Name: secret}
		cfg.Servers[q.Name].Headers = map[string]string{"Authorization": "Bearer ${secret:" + q.Name + "}"}
	}
	if err := cfg.apply(ov); err != nil {
		return nil, err
	}
	return cfg, nil
}

// quickTokenStore has the URL in the file name. Under the name alone, the
// tokens of one server would be sent to another one given with --url.
func quickTokenStore(name, url string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no user config dir for the OAuth tokens: %w", err)
	}
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(dir, "watchword-gateway", "tokens", name+"-"+hex.EncodeToString(sum[:8])+".json"), nil
}
