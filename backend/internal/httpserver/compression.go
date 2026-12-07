package httpserver

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// Compression is limited to static assets and listing-style JSON. Responses
// that carry session or CSRF secrets, and user file content, stay uncompressed
// so attacker-influenced text is never compressed alongside a secret (BREACH).
const minCompressBytes = 1024

var compressedProxyPaths = map[string]bool{
	"/api/fs/dir":             true,
	"/api/fs/operations":      true,
	"/api/fs/thumbnails/jobs": true,
}

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		quality, found := strings.CutPrefix(strings.ReplaceAll(params, " ", ""), "q=")
		if !found {
			return true
		}
		value, err := strconv.ParseFloat(quality, 64)
		return err == nil && value > 0
	}
	return false
}

func compressibleType(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch {
	case strings.HasPrefix(mediaType, "text/"):
		return true
	case mediaType == "application/json", mediaType == "application/javascript", mediaType == "image/svg+xml",
		mediaType == "font/ttf", mediaType == "font/otf", mediaType == "application/wasm":
		return true
	}
	return false
}

func addVary(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		for _, item := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

// gzipResponseWriter decides at WriteHeader time, so upstream status, type and
// encoding are known before any body byte is compressed.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	decided bool
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.decided {
		return
	}
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.decided = true
	header := w.Header()
	length, lengthErr := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
	small := lengthErr == nil && length < minCompressBytes
	if status == http.StatusOK && header.Get("Content-Encoding") == "" && compressibleType(header.Get("Content-Type")) && !small {
		header.Set("Content-Encoding", "gzip")
		header.Del("Content-Length")
		header.Del("Accept-Ranges")
		if etag := header.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
			header.Set("ETag", "W/"+etag)
		}
		w.gz = gzipWriters.Get().(*gzip.Writer)
		w.gz.Reset(w.ResponseWriter)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.gz != nil {
		return w.gz.Write(data)
	}
	return w.ResponseWriter.Write(data)
}

func (w *gzipResponseWriter) Flush() {
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) finish() {
	if w.gz == nil {
		return
	}
	_ = w.gz.Close()
	w.gz.Reset(io.Discard)
	gzipWriters.Put(w.gz)
	w.gz = nil
}

func serveCompressed(w http.ResponseWriter, r *http.Request, next func(http.ResponseWriter)) {
	if r.Method != http.MethodGet || r.Header.Get("Range") != "" {
		next(w)
		return
	}
	addVary(w.Header(), "Accept-Encoding")
	if !acceptsGzip(r) {
		next(w)
		return
	}
	writer := &gzipResponseWriter{ResponseWriter: w}
	defer writer.finish()
	next(writer)
}

// staticAssets serves the embedded build. Vite fingerprints everything under
// assets/, so those files are cached as immutable and compressed only once.
type staticAssets struct {
	dist       fs.FS
	fileServer http.Handler
	mu         sync.Mutex
	compressed map[string][]byte
}

func newStaticAssets(dist fs.FS) *staticAssets {
	return &staticAssets{dist: dist, fileServer: http.FileServer(http.FS(dist)), compressed: make(map[string][]byte)}
}

func (s *staticAssets) serve(w http.ResponseWriter, r *http.Request, name string) {
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.Header.Get("Range") != "" || !compressibleType(contentType) {
		s.fileServer.ServeHTTP(w, r)
		return
	}
	addVary(w.Header(), "Accept-Encoding")
	if !acceptsGzip(r) {
		s.fileServer.ServeHTTP(w, r)
		return
	}
	data, ok := s.gzipped(name)
	if !ok {
		s.fileServer.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (s *staticAssets) gzipped(name string) ([]byte, bool) {
	s.mu.Lock()
	data, cached := s.compressed[name]
	s.mu.Unlock()
	if cached {
		return data, data != nil
	}
	// Embedded assets are immutable, so a concurrent first request may
	// duplicate this one-time work without needing to hold the lock.
	plain, err := fs.ReadFile(s.dist, name)
	if err == nil && len(plain) >= minCompressBytes {
		var buffer bytes.Buffer
		writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestCompression)
		_, writeErr := writer.Write(plain)
		if closeErr := writer.Close(); writeErr == nil && closeErr == nil && buffer.Len() < len(plain) {
			data = buffer.Bytes()
		}
	}
	s.mu.Lock()
	s.compressed[name] = data
	s.mu.Unlock()
	return data, data != nil
}
