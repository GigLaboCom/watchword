package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// replaceField returns obj with one top-level field replaced. Other fields
// are kept byte-for-byte.
func replaceField(obj json.RawMessage, field string, value json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(obj, &m); err != nil {
		return nil, err
	}
	m[field] = value
	return json.Marshal(m)
}

// overrideToolDescriptions rewrites tool descriptions in a tools/list result.
// Returns nil when nothing changed.
func overrideToolDescriptions(result json.RawMessage, overrides map[string]string) json.RawMessage {
	var r map[string]json.RawMessage
	if json.Unmarshal(result, &r) != nil {
		return nil
	}
	var tools []map[string]json.RawMessage
	if json.Unmarshal(r["tools"], &tools) != nil {
		return nil
	}
	changed := false
	for _, t := range tools {
		var name string
		if json.Unmarshal(t["name"], &name) != nil {
			continue
		}
		if d, ok := overrides[name]; ok {
			t["description"], _ = json.Marshal(d)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	r["tools"], _ = json.Marshal(tools)
	out, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	return out
}

// rewriteFileLinks replaces Watchword upload/download URLs inside a
// tools/call result with local gateway links. Watchword returns its result
// as JSON text in content[].text (see internal/mcp/handlers.go marshalResult).
// Returns nil when the result carries no file links.
func (s *Session) rewriteFileLinks(result json.RawMessage) json.RawMessage {
	var r map[string]json.RawMessage
	if json.Unmarshal(result, &r) != nil {
		return nil
	}
	var content []map[string]json.RawMessage
	if json.Unmarshal(r["content"], &content) != nil {
		return nil
	}
	changed := false
	for _, item := range content {
		var typ, text string
		if json.Unmarshal(item["type"], &typ) != nil || typ != "text" {
			continue
		}
		if json.Unmarshal(item["text"], &text) != nil {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(text), &obj) != nil {
			continue
		}
		if !s.rewriteFileObject(obj) {
			continue
		}
		newText, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		item["text"], _ = json.Marshal(string(newText))
		changed = true
	}
	if !changed {
		return nil
	}
	r["content"], _ = json.Marshal(content)
	out, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	return out
}

func (s *Session) rewriteFileObject(obj map[string]json.RawMessage) bool {
	str := func(k string) string {
		var v string
		_ = json.Unmarshal(obj[k], &v)
		return v
	}
	filename := str("filename")
	if filename == "" {
		filename = "file"
	}
	t := fileTicket{
		Filename:    filename,
		ContentType: str("content_type"),
	}
	_ = json.Unmarshal(obj["max_size_bytes"], &t.MaxSize)

	var urlKey, proxyKey string
	switch {
	case str("upload_url") != "":
		t.Method, urlKey, proxyKey = http.MethodPut, "upload_url", "proxy_upload_url"
	case str("download_url") != "":
		t.Method, urlKey, proxyKey = http.MethodGet, "download_url", "proxy_url"
	default:
		return false
	}
	t.Direct, t.Proxy = str(urlKey), str(proxyKey)

	id, expires := s.files.Add(t, s.rt.cfg.Files)
	link := s.publicBase + "/f/" + id
	obj[urlKey], _ = json.Marshal(link)
	delete(obj, proxyKey)

	exp := expires.UTC().Format(time.RFC3339)
	var hint string
	if t.Method == http.MethodPut {
		hint = fmt.Sprintf("Upload the file with: curl -sS -X PUT -T %s %s . This is a local gateway link (valid until %s); the gateway sets the Content-Type and forwards the bytes to storage.",
			shellQuote(filename), shellQuote(link), exp)
	} else {
		hint = fmt.Sprintf("Download with: curl -sS -o %s %s . This is a local gateway link (valid until %s).",
			shellQuote(filename), shellQuote(link), exp)
	}
	obj["hint"], _ = json.Marshal(hint)
	return true
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// WatchwordToolDescriptions are description overrides for Watchword's file
// tools when links are rewritten, so the model is not told to reach S3.
var WatchwordToolDescriptions = map[string]string{
	"upload_file":   "Create a file entry and get an upload link. The file data is NOT sent through this tool: upload it with the returned upload_url, e.g. curl -sS -X PUT -T myfile.pdf '<upload_url>'. The link points to a local gateway, which forwards the bytes to storage. Same collision resolution as store_entry. IMPORTANT: always tell the user the RETURNED word.",
	"download_file": "Get a download link for a file entry. The file data is NOT sent through this tool: download it with the returned download_url, e.g. curl -sS -o '<filename>' '<download_url>'. The link points to a local gateway, which fetches the bytes from storage.",
}
