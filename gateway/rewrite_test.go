package gateway

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/watchword/watchword/internal/service"
)

// TestRewriteUsesServiceResultShape feeds the real service result types
// through the rewriter, so renaming a JSON field in internal/service breaks
// this test instead of silently leaking presigned URLs to the model.
func TestRewriteUsesServiceResultShape(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Session{
		rt:         &serverRuntime{cfg: &ServerConfig{Files: FilesConfig{Rewrite: true, Mode: "auto", LinkTTL: Duration(15 * time.Minute)}}},
		files:      NewFileStore(log),
		publicBase: "http://127.0.0.1:3001",
	}
	const presign = "X-Amz-Date=20991231T000000Z&X-Amz-Expires=900&X-Amz-Signature=abc"
	cases := []struct {
		name    string
		result  any
		urlKey  string
		gone    string
		method  string
		hintCmd string
	}{
		{
			name: "upload",
			result: service.UploadResult{
				Word: "falcon", ID: "id-1", Filename: "my report.pdf", ContentType: "application/pdf", MaxSize: 1 << 20,
				UploadURL:      "https://bucket.s3.amazonaws.com/k?" + presign,
				ProxyUploadURL: "https://watchword.example.com/ul?entry=id-1&exp=1&sig=x",
				Hint:           "Upload with curl to S3 ... fallback via Cloudflare",
			},
			urlKey: "upload_url", gone: "proxy_upload_url", method: http.MethodPut, hintCmd: "curl -sS -X PUT -T 'my report.pdf' ",
		},
		{
			name: "download",
			result: service.DownloadResult{
				Word: "falcon", Filename: "my report.pdf", ContentType: "application/pdf",
				DownloadURL: "https://bucket.s3.amazonaws.com/k?" + presign,
				ProxyURL:    "https://watchword.example.com/dl?entry=id-1&exp=1&sig=x",
				Hint:        "Download from S3 ... fallback via Cloudflare",
			},
			urlKey: "download_url", gone: "proxy_url", method: http.MethodGet, hintCmd: "curl -sS -o 'my report.pdf' ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, _ := json.Marshal(tc.result)
			res, _ := json.Marshal(mcp.NewToolResultText(string(text)))
			out := s.rewriteFileLinks(res)
			if out == nil {
				t.Fatalf("result was not rewritten: %s", res)
			}
			var r mcp.CallToolResult
			if err := json.Unmarshal(out, &r); err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(r.Content[0].(mcp.TextContent).Text), &obj); err != nil {
				t.Fatal(err)
			}
			link, _ := obj[tc.urlKey].(string)
			if !strings.HasPrefix(link, "http://127.0.0.1:3001/f/") {
				t.Errorf("%s = %q, want a local gateway link", tc.urlKey, link)
			}
			if _, ok := obj[tc.gone]; ok {
				t.Errorf("%s should be removed", tc.gone)
			}
			hint, _ := obj["hint"].(string)
			if !strings.Contains(hint, tc.hintCmd+"'"+link+"'") || strings.Contains(hint, "amazonaws") || strings.Contains(hint, "Cloudflare") {
				t.Errorf("hint = %q", hint)
			}
			if strings.Contains(string(out), "amazonaws") || strings.Contains(string(out), "sig=") {
				t.Errorf("rewritten result still carries upstream URLs: %s", out)
			}
			ticket := s.files.get(strings.TrimPrefix(link, "http://127.0.0.1:3001/f/"))
			if ticket == nil || ticket.Method != tc.method || ticket.Filename != "my report.pdf" || ticket.ContentType != "application/pdf" {
				t.Errorf("ticket = %+v", ticket)
			}
			if obj["word"] != "falcon" {
				t.Errorf("other fields must survive: %v", obj)
			}
		})
	}

	// Non-file results pass through untouched.
	plain, _ := json.Marshal(mcp.NewToolResultText(`{"word":"falcon","payload":"x"}`))
	if s.rewriteFileLinks(plain) != nil {
		t.Errorf("non-file result was rewritten")
	}
}
