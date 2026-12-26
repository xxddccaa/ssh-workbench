package httpapi

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func newStaticCompressionServer(t *testing.T) (*httptest.Server, map[string][]byte) {
	t.Helper()
	modTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	assets := map[string][]byte{
		"index.html":                 []byte("<!doctype html><html><body>" + strings.Repeat("hello world ", 40) + "</body></html>"),
		"assets/app-abc123.js":       []byte("export const payload = '" + strings.Repeat("monaco-chunk-", 80) + "';\n"),
		"assets/large-abc123.js":     []byte("export const large = '" + strings.Repeat("ssh-workbench-static-gzip-", 4000) + "';\n"),
		"assets/app-abc123.css":      []byte("body { color: #111; }\n" + strings.Repeat(".editor { display: block; }\n", 30)),
		"assets/icon-abc123.svg":     []byte("<svg xmlns='http://www.w3.org/2000/svg'><path d='" + strings.Repeat("M0 0L10 10", 20) + "'/></svg>"),
		"assets/meta-abc123.json":    []byte(`{"items":[` + strings.Repeat(`"entry",`, 20) + `"end"]}`),
		"manifest.webmanifest":       []byte(`{"name":"SSH Workbench","short_name":"sshw","display":"standalone"}`),
		"assets/empty.js":            []byte{},
		"assets/logo-abc123.png":     []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0},
		"assets/font-abc123.woff2":   []byte{'w', 'O', 'F', '2', 0, 1, 0, 0, 1, 2, 3, 4},
		"assets/bundle-abc123.js.gz": []byte{0x1f, 0x8b, 0x08, 0x00},
		"assets/bundle-abc123.js.br": []byte{0x0b, 0x02, 0x80, 0x74},
		"assets/favicon-abc123.ico":  []byte{0x00, 0x00, 0x01, 0x00},
		"assets/photo-abc123.webp":   []byte("RIFF\x10\x00\x00\x00WEBPVP8 "),
	}
	mapFS := make(fstest.MapFS, len(assets))
	for name, data := range assets {
		mapFS[name] = &fstest.MapFile{Data: data, ModTime: modTime}
	}
	server := httptest.NewUnstartedServer(nil)
	origin := "http://" + server.Listener.Addr().String()
	handler, err := New(Config{Origin: origin, RequireAuth: false, Version: "test"}, Services{}, mapFS)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = handler
	server.Start()
	t.Cleanup(server.Close)
	return server, assets
}

func doRawRequest(t *testing.T, method, target string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// Disable transparent gzip decompression on the default transport so we can inspect raw bytes and headers.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func gunzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("invalid gzip payload: %v", err)
	}
	defer reader.Close()
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed reading gzip stream: %v", err)
	}
	return plain
}

func TestStaticGzipCompressibleAssets(t *testing.T) {
	server, assets := newStaticCompressionServer(t)
	cases := []struct {
		route       string
		assetKey    string
		immutable   bool
		contentType string
	}{
		{route: "/", assetKey: "index.html", immutable: false},
		{route: "/index.html", assetKey: "index.html", immutable: false},
		{route: "/assets/app-abc123.js", assetKey: "assets/app-abc123.js", immutable: true},
		{route: "/assets/large-abc123.js", assetKey: "assets/large-abc123.js", immutable: true},
		{route: "/assets/app-abc123.css", assetKey: "assets/app-abc123.css", immutable: true},
		{route: "/assets/icon-abc123.svg", assetKey: "assets/icon-abc123.svg", immutable: true},
		{route: "/assets/meta-abc123.json", assetKey: "assets/meta-abc123.json", immutable: true},
		{route: "/manifest.webmanifest", assetKey: "manifest.webmanifest", immutable: false, contentType: "application/manifest+json; charset=utf-8"},
		{route: "/assets/empty.js", assetKey: "assets/empty.js", immutable: true},
	}
	for _, tc := range cases {
		t.Run(tc.route, func(t *testing.T) {
			resp, body := doRawRequest(t, http.MethodGet, server.URL+tc.route, map[string]string{
				"Accept-Encoding": "br, GZIP; q=0.8",
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: wanted 200, got %d", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding: wanted gzip, got %q", got)
			}
			if got := resp.Header.Get("Vary"); !strings.Contains(strings.ToLower(got), "accept-encoding") {
				t.Fatalf("Vary: wanted Accept-Encoding, got %q", got)
			}
			if got := resp.Header.Get("Content-Length"); got != "" && got != strconv.Itoa(len(body)) {
				t.Fatalf("conflicting Content-Length: got %q, actual gzip body length %d", got, len(body))
			}
			if tc.assetKey == "assets/large-abc123.js" && len(body) >= len(assets[tc.assetKey]) {
				t.Fatalf("expected large asset to shrink under gzip: raw=%d gzip=%d", len(assets[tc.assetKey]), len(body))
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("missing security header X-Content-Type-Options: got %q", got)
			}
			if tc.immutable {
				if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
					t.Fatalf("Cache-Control: wanted immutable, got %q", got)
				}
			}
			if tc.contentType != "" {
				if got := resp.Header.Get("Content-Type"); got != tc.contentType {
					t.Fatalf("Content-Type: wanted %q, got %q", tc.contentType, got)
				}
			}
			decoded := gunzipBytes(t, body)
			if !bytes.Equal(decoded, assets[tc.assetKey]) {
				t.Fatalf("decompressed mismatch for %s", tc.route)
			}
		})
	}
}

func TestStaticGzipNegotiationAndBypass(t *testing.T) {
	server, assets := newStaticCompressionServer(t)
	want := assets["assets/app-abc123.js"]

	for _, tc := range []struct {
		name   string
		accept string
	}{
		{name: "no header", accept: ""},
		{name: "identity only", accept: "identity"},
		{name: "q=0", accept: "gzip;q=0"},
		{name: "q=0.000 upper", accept: "deflate, GZIP; q=0.000"},
		{name: "invalid q", accept: "gzip;q=bad"},
		{name: "prefix substring", accept: "notgzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			if tc.accept != "" {
				headers["Accept-Encoding"] = tc.accept
			}
			resp, body := doRawRequest(t, http.MethodGet, server.URL+"/assets/app-abc123.js", headers)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: wanted 200, got %d", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding: wanted empty, got %q", got)
			}
			if got := resp.Header.Get("Vary"); !strings.Contains(strings.ToLower(got), "accept-encoding") {
				t.Fatalf("Vary: wanted Accept-Encoding, got %q", got)
			}
			if !bytes.Equal(body, want) {
				t.Fatalf("plain body mismatch")
			}
		})
	}

	t.Run("range request not compressed", func(t *testing.T) {
		resp, body := doRawRequest(t, http.MethodGet, server.URL+"/assets/app-abc123.js", map[string]string{
			"Accept-Encoding": "gzip",
			"Range":           "bytes=0-11",
		})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status: wanted 206, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("range response must not be gzip encoded, got %q", got)
		}
		if !bytes.Equal(body, want[:12]) {
			t.Fatalf("range body mismatch: got %q", body)
		}
	})

	t.Run("not modified not compressed", func(t *testing.T) {
		resp, body := doRawRequest(t, http.MethodGet, server.URL+"/assets/app-abc123.js", map[string]string{
			"Accept-Encoding":   "gzip",
			"If-Modified-Since": time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).UTC().Format(http.TimeFormat),
		})
		if resp.StatusCode != http.StatusNotModified {
			t.Fatalf("status: wanted 304, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("304 response must not set Content-Encoding, got %q", got)
		}
		if len(body) != 0 {
			t.Fatalf("304 body must be empty, got %d bytes", len(body))
		}
	})
}

func TestStaticGzipHeadAndBinaryAndNotFound(t *testing.T) {
	server, assets := newStaticCompressionServer(t)

	t.Run("HEAD compressible asset", func(t *testing.T) {
		resp, body := doRawRequest(t, http.MethodHead, server.URL+"/assets/app-abc123.js", map[string]string{
			"Accept-Encoding": "gzip",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status: wanted 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding: wanted gzip, got %q", got)
		}
		if got := resp.Header.Get("Vary"); !strings.Contains(strings.ToLower(got), "accept-encoding") {
			t.Fatalf("Vary: wanted Accept-Encoding, got %q", got)
		}
		if got := resp.Header.Get("Content-Length"); got != "" {
			t.Fatalf("expected no uncompressed Content-Length on gzip HEAD, got %q", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("Cache-Control mismatch: got %q", got)
		}
		if len(body) != 0 {
			t.Fatalf("HEAD body must be empty, got %d bytes", len(body))
		}
	})

	for _, asset := range []string{
		"assets/logo-abc123.png",
		"assets/font-abc123.woff2",
		"assets/bundle-abc123.js.gz",
		"assets/bundle-abc123.js.br",
		"assets/favicon-abc123.ico",
		"assets/photo-abc123.webp",
	} {
		t.Run("binary excluded "+asset, func(t *testing.T) {
			resp, body := doRawRequest(t, http.MethodGet, server.URL+"/"+asset, map[string]string{
				"Accept-Encoding": "gzip",
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: wanted 200, got %d", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("binary asset %s must not be gzip encoded, got %q", asset, got)
			}
			if !bytes.Equal(body, assets[asset]) {
				t.Fatalf("binary asset %s bytes changed", asset)
			}
		})
	}

	t.Run("missing static asset returns 404", func(t *testing.T) {
		resp, _ := doRawRequest(t, http.MethodGet, server.URL+"/assets/does-not-exist.js", map[string]string{
			"Accept-Encoding": "gzip",
		})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status: wanted 404, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("404 response must not be gzip encoded, got %q", got)
		}
	})
}

func TestStaticGzipCacheBounds(t *testing.T) {
	cache := newStaticGzipCache()
	entry := make([]byte, staticGzipMaxEntrySize)
	limit := staticGzipMaxCacheSize / staticGzipMaxEntrySize
	for index := 0; index < limit; index++ {
		name := "assets/entry-" + strconv.Itoa(index) + ".js"
		if !cache.put(name, entry) {
			t.Fatalf("cache rejected entry %d before reaching total budget", index)
		}
	}
	if cache.total != staticGzipMaxCacheSize {
		t.Fatalf("cache total = %d, want %d", cache.total, staticGzipMaxCacheSize)
	}
	if cache.put("assets/entry-0.js", entry) {
		t.Fatal("cache accepted duplicate entry")
	}
	if cache.put("assets/overflow.js", entry) {
		t.Fatal("cache exceeded total budget")
	}
	if cache.total != staticGzipMaxCacheSize {
		t.Fatalf("cache total changed after duplicate/overflow: %d", cache.total)
	}
	if cache.put("assets/too-large.js", make([]byte, staticGzipMaxEntrySize+1)) {
		t.Fatal("cache accepted entry larger than per-entry budget")
	}
	if cache.put("assets/empty.js", nil) {
		t.Fatal("cache accepted empty payload")
	}
	if first, ok := cache.get("assets/entry-0.js"); !ok || len(first) != staticGzipMaxEntrySize {
		t.Fatal("missing cached entry")
	}

	trimmedCache := newStaticGzipCache()
	underlying := make([]byte, 16, 4096)
	underlying[0] = 42
	if !trimmedCache.put("assets/trimmed.js", underlying) {
		t.Fatal("cache rejected entry whose capacity exceeds its length")
	}
	underlying[0] = 99
	retained, ok := trimmedCache.get("assets/trimmed.js")
	if !ok || len(retained) != 16 || cap(retained) != 16 || retained[0] != 42 {
		t.Fatalf("cache did not retain an exact-length copy: ok=%v len=%d cap=%d first=%d", ok, len(retained), cap(retained), retained[0])
	}
	if trimmedCache.total != len(retained) {
		t.Fatalf("cache total = %d, want exact retained length %d", trimmedCache.total, len(retained))
	}
}

func TestStaticGzipCacheServesEmbeddedAssetsWithoutRecompressing(t *testing.T) {
	modTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	smallData := []byte("export const value = '" + strings.Repeat("cached-static-", 500) + "';\n")
	largeData := bytes.Repeat([]byte("a"), staticGzipMaxSourceSize+1)
	assets := fstest.MapFS{
		"assets/app.js":  {Data: smallData, ModTime: modTime},
		"assets/huge.js": {Data: largeData, ModTime: modTime},
	}
	server := &Server{assets: assets, gzipCache: newStaticGzipCache()}
	get := func(route string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8622"+route, nil)
		request.Header.Set("Accept-Encoding", "gzip")
		recorder := httptest.NewRecorder()
		server.static(recorder, request)
		return recorder
	}
	first := get("/assets/app.js")
	if first.Code != http.StatusOK || first.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("first compressed request failed: status=%d encoding=%q", first.Code, first.Header().Get("Content-Encoding"))
	}
	cached, ok := server.gzipCache.get("assets/app.js")
	if !ok || !bytes.Equal(cached, first.Body.Bytes()) {
		t.Fatal("embedded static asset was not cached")
	}
	if cap(cached) != len(cached) {
		t.Fatalf("cached gzip entry retains excess capacity: len=%d cap=%d", len(cached), cap(cached))
	}
	second := get("/assets/app.js")
	if second.Code != http.StatusOK || !bytes.Equal(second.Body.Bytes(), cached) {
		t.Fatal("second request did not serve cached compressed bytes")
	}
	if !bytes.Equal(gunzipBytes(t, second.Body.Bytes()), smallData) {
		t.Fatal("cached gzip payload does not decode to original asset")
	}
	huge := get("/assets/huge.js")
	if huge.Code != http.StatusOK || huge.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("oversized asset fallback failed: status=%d encoding=%q", huge.Code, huge.Header().Get("Content-Encoding"))
	}
	if _, ok := server.gzipCache.get("assets/huge.js"); ok {
		t.Fatal("asset larger than source limit was cached")
	}
	if !bytes.Equal(gunzipBytes(t, huge.Body.Bytes()), largeData) {
		t.Fatal("oversized asset fallback payload mismatch")
	}
}

func TestStaticGzipColdHeadAndNotModifiedDoNotFillCache(t *testing.T) {
	modTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	assets := fstest.MapFS{
		"assets/app.js": {Data: []byte("export const cold = '" + strings.Repeat("body-", 200) + "';\n"), ModTime: modTime},
	}
	server := &Server{assets: assets, gzipCache: newStaticGzipCache()}

	headRequest := httptest.NewRequest(http.MethodHead, "http://127.0.0.1:8622/assets/app.js", nil)
	headRequest.Header.Set("Accept-Encoding", "gzip")
	headRecorder := httptest.NewRecorder()
	server.static(headRecorder, headRequest)
	if headRecorder.Code != http.StatusOK || headRecorder.Header().Get("Content-Encoding") != "gzip" || headRecorder.Body.Len() != 0 {
		t.Fatalf("cold HEAD response mismatch: status=%d encoding=%q body=%d", headRecorder.Code, headRecorder.Header().Get("Content-Encoding"), headRecorder.Body.Len())
	}
	if _, ok := server.gzipCache.get("assets/app.js"); ok {
		t.Fatal("cold HEAD populated the static gzip cache")
	}

	notModifiedRequest := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8622/assets/app.js", nil)
	notModifiedRequest.Header.Set("Accept-Encoding", "gzip")
	notModifiedRequest.Header.Set("If-Modified-Since", modTime.Add(time.Hour).UTC().Format(http.TimeFormat))
	notModifiedRecorder := httptest.NewRecorder()
	server.static(notModifiedRecorder, notModifiedRequest)
	if notModifiedRecorder.Code != http.StatusNotModified || notModifiedRecorder.Header().Get("Content-Encoding") != "" || notModifiedRecorder.Body.Len() != 0 {
		t.Fatalf("cold 304 response mismatch: status=%d encoding=%q body=%d", notModifiedRecorder.Code, notModifiedRecorder.Header().Get("Content-Encoding"), notModifiedRecorder.Body.Len())
	}
	if _, ok := server.gzipCache.get("assets/app.js"); ok {
		t.Fatal("cold 304 populated the static gzip cache")
	}

	getRequest := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8622/assets/app.js", nil)
	getRequest.Header.Set("Accept-Encoding", "gzip")
	getRecorder := httptest.NewRecorder()
	server.static(getRecorder, getRequest)
	if getRecorder.Code != http.StatusOK || getRecorder.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET after cold HEAD/304 failed: status=%d encoding=%q", getRecorder.Code, getRecorder.Header().Get("Content-Encoding"))
	}
	if _, ok := server.gzipCache.get("assets/app.js"); !ok {
		t.Fatal("GET did not populate the static gzip cache")
	}
}
