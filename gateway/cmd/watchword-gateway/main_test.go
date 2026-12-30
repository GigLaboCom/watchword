package main

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/watchword/watchword/gateway"
)

func TestLoadConfigSource(t *testing.T) {
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, []byte(`servers: {from_file: {url: "https://file.example/mcp"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
		want string // the server, "" for an error
	}{
		{"file", "", []string{"--config", file}, "from_file"},
		{"file from the environment", file, nil, "from_file"},
		{"url", "", []string{"--url", "https://x.example/mcp"}, "watchword"},
		{"url with a name", "", []string{"--url", "https://x.example/mcp", "--server", "x"}, "x"},
		{"url wins over the environment", file, []string{"--url", "https://x.example/mcp"}, "watchword"},
		{"both", "", []string{"--config", file, "--url", "https://x.example/mcp"}, ""},
		{"a token without a url", file, []string{"--token-env", "X"}, ""},
		{"nothing", "", nil, ""},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		var q gateway.QuickOptions
		config := fs.String("config", tc.env, "")
		server := fs.String("server", "", "")
		fs.StringVar(&q.URL, "url", "", "")
		fs.StringVar(&q.TokenEnv, "token-env", "", "")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(fs, *config, *server, q, gateway.Overrides{})
		got := ""
		if err == nil {
			got = cfg.DefaultServer
		}
		if got != tc.want {
			t.Errorf("%s: server %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
}
