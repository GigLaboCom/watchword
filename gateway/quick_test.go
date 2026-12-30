package gateway

import (
	"context"
	"strings"
	"testing"
)

func TestQuickConfig(t *testing.T) {
	const u = "https://ww.example.com/mcp"
	t.Setenv("QUICK_TOKEN", "from-env")
	file := t.TempDir() + "/token"
	writeFile(t, file, "from-file\n")
	for want, q := range map[string]QuickOptions{
		"":                 {URL: u},
		"Bearer from-env":  {URL: u, TokenEnv: "QUICK_TOKEN"},
		"Bearer from-file": {URL: u, TokenFile: file},
		"Bearer from-cmd":  {URL: u, Name: "other", TokenCommand: "echo from-cmd"},
	} {
		cfg, err := QuickConfig(q, Overrides{})
		if err != nil {
			t.Errorf("%+v: %v", q, err)
			continue
		}
		s := cfg.Servers[cfg.DefaultServer]
		got, err := NewSecrets(cfg, testLogger()).Expand(context.Background(), s.Headers["Authorization"])
		if err != nil || got != want || s.URL != u {
			t.Errorf("%+v: Authorization %q (%v), want %q", q, got, err, want)
		}
	}
	for name, q := range map[string]QuickOptions{
		"no url":               {TokenEnv: "X"},
		"not a url":            {URL: "ww.example.com"},
		"two sources":          {URL: u, TokenEnv: "X", TokenFile: "y"},
		"oauth and a token":    {URL: u, OAuth: true, TokenEnv: "X"},
		"scopes without oauth": {URL: u, Scopes: "a"},
		"bad name":             {URL: u, Name: "a b"},
	} {
		if _, err := QuickConfig(q, Overrides{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestQuickConfigOAuth(t *testing.T) {
	quick := func(url string) *OAuthConfig {
		cfg, err := QuickConfig(QuickOptions{URL: url, OAuth: true, Scopes: "a, b"}, Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Secrets["watchword"].OAuth
	}
	one, two := quick("https://one.example/mcp"), quick("https://two.example/mcp")
	if one.TokenStore == two.TokenStore {
		t.Error("two servers share a token store: one would get the other's tokens")
	}
	if strings.Join(one.Scopes, "|") != "a|b" {
		t.Errorf("scopes %q", one.Scopes)
	}
	// The hint has to work as it stands: there is no config file to name.
	want := `watchword-gateway login --url 'https://one.example/mcp' --oauth --scopes 'a b'`
	if got := one.loginCommand("watchword"); got != want {
		t.Errorf("login command\n got %s\nwant %s", got, want)
	}

	t.Setenv("TEST_WW_URL", "https://one.example/mcp")
	cfg, err := QuickConfig(QuickOptions{URLEnv: "TEST_WW_URL", OAuth: true}, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	hidden := cfg.Secrets["watchword"].OAuth
	if got := hidden.loginCommand("watchword"); got != `watchword-gateway login --url-env 'TEST_WW_URL' --oauth` {
		t.Errorf("the login command must name the variable, not the address: %s", got)
	}
	if hidden.TokenStore != one.TokenStore {
		t.Error("the same server must use the same login however its URL is given")
	}
}
