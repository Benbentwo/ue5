package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestStaticHandlerCachesAssetsAndGzips(t *testing.T) {
	js := strings.Repeat("console.log('dashboard');\n", 200)
	h := staticHandler(fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><div id=root></div>")},
		"assets/index-abc1.js": {Data: []byte(js)},
	})

	r := httptest.NewRequest("GET", "/assets/index-abc1.js", nil)
	r.Header.Set("Accept-Encoding", "gzip, br")
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("asset: %d %q", w.Code, w.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("hashed asset not cached: %q", w.Header().Get("Cache-Control"))
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("content type %q", w.Header().Get("Content-Type"))
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); string(got) != js {
		t.Fatal("gzipped body does not round-trip")
	}

	// A second load with the ETag is a 304.
	r2 := httptest.NewRequest("GET", "/assets/index-abc1.js", nil)
	r2.Header.Set("Accept-Encoding", "gzip")
	r2.Header.Set("If-None-Match", w.Header().Get("ETag"))
	w2 := httptest.NewRecorder()
	h(w2, r2)
	if w2.Code != http.StatusNotModified {
		t.Fatalf("revalidate: %d", w2.Code)
	}

	// Unknown paths get the app, which is never cached stale.
	w3 := httptest.NewRecorder()
	h(w3, httptest.NewRequest("GET", "/ci/abc", nil))
	if w3.Code != 200 || !strings.Contains(w3.Body.String(), "root") || w3.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("fallback: %d %q %q", w3.Code, w3.Header().Get("Cache-Control"), w3.Body.String())
	}
}

func TestWithGzipCompressesJSONButNotStreams(t *testing.T) {
	big := `{"jobs":"` + strings.Repeat("x", 4000) + `"}`
	h := withGzip(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: hi\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
	})
	r := httptest.NewRequest("GET", "/json", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h(w, r)
	if w.Header().Get("Content-Encoding") != "gzip" || w.Body.Len() >= len(big) {
		t.Fatalf("json not gzipped: %q %d", w.Header().Get("Content-Encoding"), w.Body.Len())
	}
	r = httptest.NewRequest("GET", "/sse", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w = httptest.NewRecorder()
	h(w, r)
	if w.Header().Get("Content-Encoding") != "" || w.Body.String() != "data: hi\n\n" {
		t.Fatalf("stream was touched: %q", w.Body.String())
	}
	// Clients that do not ask for gzip get plain JSON.
	w = httptest.NewRecorder()
	h(w, httptest.NewRequest("GET", "/json", nil))
	if w.Body.String() != big {
		t.Fatal("plain client got a compressed body")
	}
}
