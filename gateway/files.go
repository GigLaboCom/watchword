package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fileTicket is what a local /f/<id> link stands for.
type fileTicket struct {
	Method      string // GET (download) or PUT (upload)
	Direct      string // presigned storage URL
	Proxy       string // the upstream's HMAC proxy URL, if any
	Filename    string
	ContentType string
	MaxSize     int64

	url, fallback string
	maxSpool      int64
	expires       time.Time
}

// FileStore keeps short-lived local links and streams file bytes between
// the client and storage. Nothing is buffered in memory; uploads without a
// Content-Length are spooled to a temp file because S3 needs the length.
type FileStore struct {
	client *http.Client
	log    *slog.Logger

	mu      sync.Mutex
	tickets map[string]*fileTicket
}

func NewFileStore(log *slog.Logger) *FileStore {
	return &FileStore{
		client:  &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()},
		log:     log.With("component", "files"),
		tickets: map[string]*fileTicket{},
	}
}

// Add registers a ticket and returns its id and expiry.
func (fs *FileStore) Add(t fileTicket, cfg FilesConfig) (string, time.Time) {
	switch cfg.Mode {
	case "direct":
		t.url = t.Direct
	case "upstream_proxy":
		t.url = t.Proxy
		if t.url == "" {
			t.url = t.Direct
		}
	default: // auto
		t.url = t.Direct
		if t.Method == http.MethodGet {
			t.fallback = t.Proxy
		}
	}
	if t.url == "" {
		t.url = t.Proxy
	}
	t.maxSpool = cfg.MaxSpoolBytes
	t.expires = time.Now().Add(cfg.LinkTTL.D())
	if e, ok := presignExpiry(t.url); ok && e.Before(t.expires) {
		t.expires = e
	}

	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	id := base64.RawURLEncoding.EncodeToString(b)

	fs.mu.Lock()
	defer fs.mu.Unlock()
	now := time.Now()
	for k, v := range fs.tickets {
		if now.After(v.expires) {
			delete(fs.tickets, k)
		}
	}
	fs.tickets[id] = &t
	return id, t.expires
}

// presignExpiry reads X-Amz-Date + X-Amz-Expires from a SigV4 presigned URL.
func presignExpiry(raw string) (time.Time, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return time.Time{}, false
	}
	q := u.Query()
	d, err1 := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	secs, err2 := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	return d.Add(time.Duration(secs) * time.Second), true
}

func (fs *FileStore) get(id string) *fileTicket {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	t := fs.tickets[id]
	if t == nil || time.Now().After(t.expires) {
		return nil
	}
	return t
}

// ServeHTTP handles /f/<id>.
func (fs *FileStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/f/")
	t := fs.get(id)
	if t == nil {
		http.Error(w, "link expired or unknown: call upload_file/download_file again for a new link", http.StatusNotFound)
		return
	}
	switch {
	case t.Method == http.MethodGet && r.Method == http.MethodGet:
		fs.download(w, r, t)
	case t.Method == http.MethodPut && (r.Method == http.MethodPut || r.Method == http.MethodPost):
		fs.upload(w, r, t)
	default:
		if t.Method == http.MethodGet {
			w.Header().Set("Allow", "GET")
		} else {
			w.Header().Set("Allow", "PUT, POST")
		}
		http.Error(w, "method not allowed for this link", http.StatusMethodNotAllowed)
	}
}

func (fs *FileStore) download(w http.ResponseWriter, r *http.Request, t *fileTicket) {
	fetch := func(target string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		if rg := r.Header.Get("Range"); rg != "" {
			req.Header.Set("Range", rg)
		}
		return fs.client.Do(req)
	}
	resp, err := fetch(t.url)
	if err != nil && t.fallback != "" && r.Context().Err() == nil {
		fs.log.Warn("storage unreachable, using upstream proxy", "error", withoutURL(err))
		resp, err = fetch(t.fallback)
	}
	if err != nil {
		http.Error(w, "storage unreachable: "+hideAddress(withoutURL(err), t.Direct, t.Proxy), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		http.Error(w, fmt.Sprintf("storage returned HTTP %d: %s", resp.StatusCode, hideAddress(strings.TrimSpace(string(snippet)), t.Direct, t.Proxy)), http.StatusBadGateway)
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified", "Content-Disposition"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if w.Header().Get("Content-Disposition") == "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", t.Filename))
	}
	if w.Header().Get("Content-Type") == "" && t.ContentType != "" {
		w.Header().Set("Content-Type", t.ContentType)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		fs.log.Info("download interrupted", "file", t.Filename, "bytes", n, "error", err)
		return
	}
	fs.log.Info("download done", "file", t.Filename, "bytes", n)
}

func (fs *FileStore) upload(w http.ResponseWriter, r *http.Request, t *fileTicket) {
	limit := t.maxSpool
	if t.MaxSize > 0 && (limit == 0 || t.MaxSize < limit) {
		limit = t.MaxSize
	}
	if t.MaxSize > 0 && r.ContentLength > t.MaxSize {
		http.Error(w, fmt.Sprintf("file too large (max %d bytes)", t.MaxSize), http.StatusRequestEntityTooLarge)
		return
	}

	var body io.Reader = r.Body
	length := r.ContentLength
	if length < 0 {
		f, n, err := spool(r.Body, limit)
		if f != nil {
			defer func() { f.Close(); os.Remove(f.Name()) }()
		}
		if errors.Is(err, errTooLarge) {
			http.Error(w, fmt.Sprintf("file too large (max %d bytes)", limit), http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(w, "reading upload: "+err.Error(), http.StatusBadRequest)
			return
		}
		body, length = f, n
	}

	var reqBody io.Reader = http.NoBody
	if length > 0 {
		reqBody = io.LimitReader(body, length)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPut, t.url, reqBody)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.ContentLength = length
	ct := t.ContentType // must match the Content-Type signed into the presigned URL
	if ct == "" {
		ct = r.Header.Get("Content-Type")
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := fs.client.Do(req)
	if err != nil {
		http.Error(w, "storage unreachable: "+hideAddress(withoutURL(err), t.Direct, t.Proxy), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		http.Error(w, fmt.Sprintf("storage returned HTTP %d: %s", resp.StatusCode, hideAddress(strings.TrimSpace(string(snippet)), t.Direct, t.Proxy)), http.StatusBadGateway)
		return
	}
	fs.log.Info("upload done", "file", t.Filename, "bytes", length)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "filename": t.Filename, "bytes": length})
}

var errTooLarge = errors.New("too large")

func spool(r io.Reader, limit int64) (*os.File, int64, error) {
	f, err := os.CreateTemp("", "watchword-gw-upload-*")
	if err != nil {
		return nil, 0, err
	}
	src := r
	if limit > 0 {
		src = io.LimitReader(r, limit+1)
	}
	n, err := io.Copy(f, src)
	if err != nil {
		return f, n, err
	}
	if limit > 0 && n > limit {
		return f, n, errTooLarge
	}
	_, err = f.Seek(0, io.SeekStart)
	return f, n, err
}
