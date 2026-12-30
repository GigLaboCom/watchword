package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestHideAddress(t *testing.T) {
	const u = "https://ww.example.com:8443/mcp"
	for in, want := range map[string]string{
		`Post "https://ww.example.com:8443/mcp": EOF`:                                  `Post "<upstream url>": EOF`,
		`dial tcp: lookup ww.example.com: no such host`:                                `dial tcp: lookup <upstream host>: no such host`,
		`dial tcp 192.0.2.1:8443: connect: connection refused`:                         `dial tcp: connect: connection refused`,
		`read tcp 10.0.0.2:5000->192.0.2.1:8443: read: connection reset by peer`:       `read tcp: read: connection reset by peer`,
		`<title>WW.example.com | 502: Bad gateway</title>`:                             `<title><upstream host> | 502: Bad gateway</title>`,
		`see https://ww.example.com:8443/status`:                                       `see <upstream host>/status`,
		`x509: certificate is valid for a.example.net, not ww.example.com`:             `x509: certificate is valid for a.example.net, not <upstream host>`,
		`upstream "ww" ended the response without answering; not www.example.com.test`: `upstream "ww" ended the response without answering; not www.example.com.test`,
	} {
		if got := hideAddress(in, u); got != want {
			t.Errorf("hideAddress(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	// The server is often called the same as its Docker service.
	if in := `cannot call upstream "watchword": EOF`; hideAddress(in, "http://watchword:8080/mcp") != in {
		t.Errorf("a short host name must not eat the server's name: %q", hideAddress(in, "http://watchword:8080/mcp"))
	}
}

// The client is told what went wrong, not where the server is.
func TestStdioErrorsHideTheAddress(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "<title>%s | 403: Forbidden</title>", r.Host)
	}))
	defer page.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	for name, tc := range map[string]struct{ url, want string }{
		"error page":  {page.URL, "403"},
		"unreachable": {gone.URL, "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			u, _ := url.Parse(tc.url)
			ask := func(load func() (*Config, error)) string {
				t.Helper()
				cfg, err := load()
				if err != nil {
					t.Fatal(err)
				}
				cfg.Stdio.CacheDir = t.TempDir()
				g := New(cfg, testLogger())
				in, feed := io.Pipe()
				out, answers := io.Pipe()
				done := make(chan error, 1)
				go func() { done <- g.RunStdio(context.Background(), "", in, answers); answers.Close() }()
				go func() { _, _ = io.WriteString(feed, initBody(false)+"\n") }()
				buf := make([]byte, 4096)
				n, _ := out.Read(buf)
				feed.Close()
				go func() { _, _ = io.Copy(io.Discard, out) }()
				<-done
				return string(buf[:n])
			}
			hidden := ask(func() (*Config, error) {
				return ParseConfig([]byte(fmt.Sprintf("servers: {ww: {url: %q}}", tc.url+"/mcp")), Overrides{})
			})
			if !strings.Contains(hidden, tc.want) || strings.Contains(hidden, u.Port()) || strings.Contains(hidden, u.Hostname()) {
				t.Errorf("want the reason %q without the address %s, got: %s", tc.want, u.Host, hidden)
			}
			t.Setenv("TEST_WW_URL", tc.url+"/mcp")
			hidden = ask(func() (*Config, error) {
				return QuickConfig(QuickOptions{Name: "ww", URLEnv: "TEST_WW_URL"}, Overrides{})
			})
			if !strings.Contains(hidden, tc.want) || strings.Contains(hidden, u.Port()) || strings.Contains(hidden, u.Hostname()) {
				t.Errorf("--url-env: want the reason %q without the address %s, got: %s", tc.want, u.Host, hidden)
			}
			// With --url the client has the address in its own settings.
			shown := ask(func() (*Config, error) {
				return QuickConfig(QuickOptions{Name: "ww", URL: tc.url + "/mcp"}, Overrides{})
			})
			if !strings.Contains(shown, u.Host) {
				t.Errorf("with --url the address helps to find the mistake, got: %s", shown)
			}
		})
	}
}

// A presigned URL is a credential, and storage errors like to quote it.
func TestFileErrorsHideTheAddress(t *testing.T) {
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "<Code>SignatureDoesNotMatch</Code><Host>%s</Host>", r.Host)
	}))
	defer refuses.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for want, storage := range map[string]string{"SignatureDoesNotMatch": refuses.URL, "refused": gone.URL} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			fs := NewFileStore(testLogger())
			id, _ := fs.Add(fileTicket{Method: method, Direct: storage + "/b/k?X-Amz-Signature=sig"}, FilesConfig{LinkTTL: Duration(time.Minute)})
			w := httptest.NewRecorder()
			fs.ServeHTTP(w, httptest.NewRequest(method, "/f/"+id, strings.NewReader("x")))
			body := w.Body.String()
			if w.Code != http.StatusBadGateway || !strings.Contains(body, want) || strings.Contains(body, "127.0.0.1") || strings.Contains(body, "X-Amz") {
				t.Errorf("%s: want %q without the storage URL, got %d %s", method, want, w.Code, body)
			}
		}
	}
}

func TestWithoutURL(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &url.Error{Op: "Put", URL: "https://b.s3.example.com/k?X-Amz-Signature=abc", Err: errors.New("EOF")})
	if got := withoutURL(err); got != "EOF" {
		t.Errorf("got %q", got)
	}
}
