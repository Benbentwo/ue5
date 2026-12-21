package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// The dashboard is often opened over the house network or a slow link to a
// peer box, so its bundle and its JSON are gzipped, and its content-hashed
// assets are cached by the browser for good.

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

// compressible says whether a response of this content type is worth gzipping.
func compressible(contentType string) bool {
	ct, _, _ := mime.ParseMediaType(contentType)
	switch ct {
	case "application/json", "text/plain", "text/html", "text/css",
		"text/javascript", "application/javascript", "image/svg+xml":
		return true
	}
	return false
}

// gzipWriter gzips the body when the handler's content type is compressible
// and passes everything else (SSE streams, artifacts) through untouched.
type gzipWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	decided bool
}

func (g *gzipWriter) decide() {
	if g.decided {
		return
	}
	g.decided = true
	h := g.Header()
	if h.Get("Content-Encoding") != "" || !compressible(h.Get("Content-Type")) {
		return
	}
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	g.gz, _ = gzip.NewWriterLevel(g.ResponseWriter, gzip.BestSpeed)
}

func (g *gzipWriter) WriteHeader(code int) {
	if code != http.StatusNoContent && code != http.StatusNotModified {
		g.decide()
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.decided {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(b))
		}
		g.decide()
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

func (g *gzipWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipWriter) close() {
	if g.gz != nil {
		_ = g.gz.Close()
	}
}

// withGzip gzips compressible responses for clients that accept it.
func withGzip(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) || r.Method == http.MethodHead {
			next(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.close()
		next(gw, r)
	}
}

// contentType pins the types the app needs: a Windows registry can map .js to
// text/plain, and browsers refuse to run a module script served as that.
func contentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json"
	}
	return mime.TypeByExtension(path.Ext(name))
}

// staticHandler serves the embedded single-page app. Vite names everything
// under assets/ by content hash, so those are cached forever; index.html is
// revalidated on every load so a daemon upgrade shows up at once. Files are
// gzipped once and kept in memory.
func staticHandler(staticFS fs.FS) http.HandlerFunc {
	type entry struct {
		raw, gz []byte
		ctype   string
		etag    string
	}
	var mu sync.Mutex
	cache := map[string]*entry{}
	load := func(name string) (*entry, error) {
		mu.Lock()
		defer mu.Unlock()
		if e, ok := cache[name]; ok {
			return e, nil
		}
		raw, err := fs.ReadFile(staticFS, name)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		e := &entry{raw: raw, ctype: contentType(name), etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
		if e.ctype == "" {
			e.ctype = http.DetectContentType(raw)
		}
		if compressible(e.ctype) && len(raw) > 512 {
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			_, _ = zw.Write(raw)
			_ = zw.Close()
			e.gz = buf.Bytes()
		}
		cache[name] = e
		return e, nil
	}
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			name = "index.html"
		}
		e, err := load(name)
		if err != nil {
			// Unknown paths fall back to the app, which routes on the hash.
			name = "index.html"
			if e, err = load(name); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		h := w.Header()
		h.Set("Content-Type", e.ctype)
		if strings.HasPrefix(name, "assets/") {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		body, tag := e.raw, e.etag
		if e.gz != nil {
			h.Add("Vary", "Accept-Encoding")
			if acceptsGzip(r) {
				h.Set("Content-Encoding", "gzip")
				body, tag = e.gz, strings.TrimSuffix(tag, `"`)+`-gz"`
			}
		}
		h.Set("ETag", tag)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	}
}
