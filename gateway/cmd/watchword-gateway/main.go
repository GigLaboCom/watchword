// Command watchword-gateway is a local MCP gateway: MCP clients connect to
// it on localhost (HTTP) or spawn it (stdio); it connects to the real MCP
// servers and adds credentials on the way out. See gateway/README.md.
package main

import (
	"context"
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
	server := fs.String("server", "", "server to expose (stdio)")
	device := fs.Bool("device", false, "use the device flow instead of a browser redirect (login)")
	_ = fs.Parse(os.Args[2:])

	cfg, err := gateway.LoadConfig(*configPath, gateway.Overrides{Listen: *listen, PublicBaseURL: *publicBase})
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
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: watchword-gateway login [--config FILE] [--device] SECRET")
			os.Exit(2)
		}
		if *device {
			err = gateway.LoginDevice(ctx, gw.Secrets(), fs.Arg(0), os.Stdout)
		} else {
			err = gateway.LoginBrowser(ctx, gw.Secrets(), fs.Arg(0), os.Stdout)
		}
	}
	if err != nil {
		log.Error("watchword-gateway failed", "command", cmd, "error", err)
		os.Exit(1)
	}
}
