package httpserver

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestServeCompressedOnlyCompressesLargeSuccessfulJSON(t *testing.T) {
	large := `{"entries":"` + strings.Repeat("a", 4*minCompressBytes) + `"}`
	cases := []struct {
		name, accept, rangeHeader, contentType, body string
		status                                       int
		want                                         bool
	}{
		{name: "large json", accept: "br, gzip", contentType: "application/json", body: large, status: http.StatusOK, want: true},
		{name: "client refuses gzip", accept: "gzip;q=0", contentType: "application/json", body: large, status: http.StatusOK},
		{name: "range request", accept: "gzip", rangeHeader: "bytes=0-10", contentType: "application/json", body: large, status: http.StatusOK},
		{name: "error response", accept: "gzip", contentType: "application/json", body: large, status: http.StatusNotFound},
		{name: "binary content", accept: "gzip", contentType: "image/png", body: large, status: http.StatusOK},
		{name: "small known length", accept: "gzip", contentType: "application/json", body: `{"ok":true}`, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/fs/dir?path=/home", nil)
			request.Header.Set("Accept-Encoding", tc.accept)
			if tc.rangeHeader != "" {
				request.Header.Set("Range", tc.rangeHeader)
			}
			recorder := httptest.NewRecorder()
			serveCompressed(recorder, request, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", tc.contentType)
				if len(tc.body) < minCompressBytes {
					w.Header().Set("Content-Length", "11")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			response := recorder.Result()
			gzipped := response.Header.Get("Content-Encoding") == "gzip"
			if gzipped != tc.want {
				t.Fatalf("gzip=%v, want %v", gzipped, tc.want)
			}
			body := io.Reader(response.Body)
			if gzipped {
				if response.Header.Get("Content-Length") != "" {
					t.Fatal("compressed response kept the upstream Content-Length")
				}
				reader, err := gzip.NewReader(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				body = reader
			}
			decoded, err := io.ReadAll(body)
			if err != nil || string(decoded) != tc.body {
				t.Fatalf("body mismatch (err=%v)", err)
			}
		})
	}
}

func TestStaticAssetsCacheFingerprintedFilesAndServeGzip(t *testing.T) {
	script := strings.Repeat("console.log('webfile');\n", 200)
	assets := newStaticAssets(fstest.MapFS{
		"assets/index-abc123.js": {Data: []byte(script)},
		"favicon.svg":            {Data: []byte("<svg/>")},
	})

	request := httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	recorder := httptest.NewRecorder()
	assets.serve(recorder, request, "assets/index-abc123.js")
	if got := recorder.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control=%q", got)
	}
	if recorder.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(recorder.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("headers=%v", recorder.Header())
	}
	reader, err := gzip.NewReader(recorder.Body)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, _ := io.ReadAll(reader); string(decoded) != script {
		t.Fatal("compressed asset body mismatch")
	}

	request = httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	recorder = httptest.NewRecorder()
	assets.serve(recorder, request, "favicon.svg")
	if recorder.Header().Get("Cache-Control") != "" || recorder.Header().Get("Content-Encoding") != "" || recorder.Body.String() != "<svg/>" {
		t.Fatalf("unfingerprinted small file headers=%v body=%q", recorder.Header(), recorder.Body.String())
	}
}
