// Command watchword-gateway is a local MCP gateway: MCP clients connect to
// it on localhost (HTTP) or spawn it (stdio); it connects to the real MCP
// servers and adds credentials on the way out. See gateway/README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/watchword/watchword/gateway"
)

const usage = `watchword-gateway — local MCP gateway with credential injection

Usage:
  watchword-gateway serve  [--config FILE] [--listen ADDR] [--public-base-url URL]
  watchword-gateway stdio  [--config FILE] [--server NAME]
  watchword-gateway login  [--config FILE] [--device] SECRET
  watchword-gateway check  [--config FILE]
  watchword-gateway version

One HTTP server without a config file (all commands):
  watchword-gateway stdio (--url URL | --url-env NAME) [--server NAME] [--rewrite-files]
      [--token-file FILE | --token-env NAME | --token-command CMD | --oauth [--scopes "A B"]]

serve   HTTP frontend: MCP at /mcp/<server> (and /mcp for the default server),
        file links at /f/<id>, OAuth login at /oauth/login/<secret>.
stdio   One MCP session over stdin/stdout, for clients that spawn servers.
login   Log in once for an OAuth secret; the gateway refreshes tokens itself.
check   Resolve secrets and connect to every server once.

Environment: WATCHWORD_GW_CONFIG, WATCHWORD_GW_LISTEN, WATCHWORD_GW_PUBLIC_BASE_URL.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "version", "--version":
		fmt.Println(gateway.Version)
		return
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	case "serve", "stdio", "login", "check":
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}

	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configPath := fs.String("config", os.Getenv("WATCHWORD_GW_CONFIG"), "config file")
	listen := fs.String("listen", os.Getenv("WATCHWORD_GW_LISTEN"), "listen address (serve)")
	publicBase := fs.String("public-base-url", os.Getenv("WATCHWORD_GW_PUBLIC_BASE_URL"), "base URL for links handed to the model (serve)")
	server := fs.String("server", "", "server to expose (stdio); with --url, its name")
	device := fs.Bool("device", false, "use the device flow instead of a browser redirect (login)")
	var quick gateway.QuickOptions
	fs.StringVar(&quick.URL, "url", "", "MCP URL of one server, instead of a config file")
	fs.StringVar(&quick.URLEnv, "url-env", "", "like --url: environment variable holding the URL")
	fs.StringVar(&quick.TokenFile, "token-file", "", "with --url: file holding the bearer token")
	fs.StringVar(&quick.TokenEnv, "token-env", "", "with --url: environment variable holding the bearer token")
	fs.StringVar(&quick.TokenCommand, "token-command", "", "with --url: shell command printing the bearer token")
	fs.BoolVar(&quick.OAuth, "oauth", false, "with --url: log in with OAuth")
	fs.StringVar(&quick.Scopes, "scopes", "", "with --oauth: scopes to request")
	fs.BoolVar(&quick.RewriteFiles, "rewrite-files", false, "with --url: serve Watchword file links locally")
	_ = fs.Parse(os.Args[2:])

	cfg, err := loadConfig(fs, *configPath, *server, quick, gateway.Overrides{Listen: *listen, PublicBaseURL: *publicBase})
	if err != nil {
		fmt.Fprintln(os.Stderr, "watchword-gateway:", err)
		os.Exit(1)
	}
	log := gateway.NewLogger(cfg.Log, os.Stderr)
	gw := gateway.New(cfg, log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = gw.Serve(ctx)
	case "stdio":
		err = gw.RunStdio(ctx, *server, os.Stdin, os.Stdout)
	case "check":
		err = gw.Check(ctx, os.Stdout)
	case "login":
		secret := fs.Arg(0)
		if fs.NArg() == 0 && (quick.URL != "" || quick.URLEnv != "") {
			secret = cfg.DefaultServer // the only secret, named after the server
		}
		if secret == "" || fs.NArg() > 1 {
			fmt.Fprintln(os.Stderr, "usage: watchword-gateway login [--config FILE] [--device] SECRET\n       watchword-gateway login --url URL --oauth [--device]")
			os.Exit(2)
		}
		if *device {
			err = gateway.LoginDevice(ctx, gw.Secrets(), secret, os.Stdout)
		} else {
			err = gateway.LoginBrowser(ctx, gw.Secrets(), secret, os.Stdout)
		}
	}
	if err != nil {
		log.Error("watchword-gateway failed", "command", cmd, "error", err)
		os.Exit(1)
	}
}

// loadConfig reads the config file, or builds a config from --url and the
// flags that go with it. --url wins over WATCHWORD_GW_CONFIG, which the
// container image always sets, but not over an explicit --config.
func loadConfig(fs *flag.FlagSet, path, server string, quick gateway.QuickOptions, ov gateway.Overrides) (*gateway.Config, error) {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if !given["url"] && !given["url-env"] {
		for _, name := range []string{"token-file", "token-env", "token-command", "oauth", "scopes", "rewrite-files"} {
			if given[name] {
				return nil, fmt.Errorf("--%s needs --url", name)
			}
		}
		return gateway.LoadConfig(path, ov)
	}
	if given["config"] {
		return nil, errors.New("use either --config or --url")
	}
	quick.Name = server
	return gateway.QuickConfig(quick, ov)
}
