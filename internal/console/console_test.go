// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

// script is long enough for gzip to make it smaller.
var script = strings.Repeat("console.log('ruralz');\n", 20)

// built returns a handler of files like those a build writes.
func built(t *testing.T) *Handler {
	t.Helper()
	h, err := newHandler(fstest.MapFS{
		"dist/index.html":            {Data: []byte("<!doctype html><p>page</p>")},
		"dist/assets/index-aB12.js":  {Data: []byte(script)},
		"dist/assets/index-cD34.css": {Data: []byte("p{margin:0}")},
		"dist/assets/icon-eF56.svg":  {Data: []byte("<svg/>")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// answer is the status and the header of a recorded answer.
type answer struct {
	StatusCode int
	Header     http.Header
}

// ask sends one request and returns the answer with its body.
func ask(t *testing.T, h http.Handler, method, target string, header http.Header) (answer, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	req.Header = header
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return answer{StatusCode: resp.StatusCode, Header: resp.Header}, string(b)
}

// TestServe answers files, screens and missing files with their status,
// content type and cache policy.
func TestServe(t *testing.T) {
	h := built(t)
	const page = "<!doctype html><p>page</p>"
	for _, tc := range []struct {
		name, method, path         string
		status                     int
		contentType, cache, answer string
	}{
		{"the page", http.MethodGet, "/console/", 200, "text/html; charset=utf-8", cacheNever, page},
		{"the page by name", http.MethodGet, "/console/index.html", 200, "text/html; charset=utf-8", cacheNever, page},
		{"a screen", http.MethodGet, "/console/audit", 200, "text/html; charset=utf-8", cacheNever, page},
		{"a screen's part", http.MethodGet, "/console/access/tokens", 200, "text/html; charset=utf-8", cacheNever, page},
		{"a screen of a name with dots", http.MethodGet, "/console/clusters/eu.example.com", 200, "text/html; charset=utf-8", cacheNever, page},
		{"a script", http.MethodGet, "/console/assets/index-aB12.js", 200, "text/javascript; charset=utf-8", cacheForever, script},
		{"a style sheet", http.MethodGet, "/console/assets/index-cD34.css", 200, "text/css; charset=utf-8", cacheForever, "p{margin:0}"},
		{"an image", http.MethodGet, "/console/assets/icon-eF56.svg", 200, "image/svg+xml", cacheForever, "<svg/>"},
		{"the head of a script", http.MethodHead, "/console/assets/index-aB12.js", 200, "text/javascript; charset=utf-8", cacheForever, ""},
		{"an asset of another build", http.MethodGet, "/console/assets/index-zz99.js", 404, "text/plain; charset=utf-8", cacheNever, "not found\n"},
		{"the assets directory", http.MethodGet, "/console/assets/", 404, "text/plain; charset=utf-8", cacheNever, "not found\n"},
		{"a file the build has not", http.MethodGet, "/console/favicon.ico", 404, "text/plain; charset=utf-8", cacheNever, "not found\n"},
		{"a path out of the directory", http.MethodGet, "/console/../console.go", 404, "text/plain; charset=utf-8", cacheNever, "not found\n"},
		{"a write", http.MethodPost, "/console/", 405, "text/plain; charset=utf-8", cacheNever, "method not allowed\n"},
		{"options", http.MethodOptions, "/console/", 405, "text/plain; charset=utf-8", cacheNever, "method not allowed\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := ask(t, h, tc.method, tc.path, nil)
			if resp.StatusCode != tc.status || body != tc.answer {
				t.Errorf("%s %s = %d %q, want %d %q", tc.method, tc.path, resp.StatusCode, body, tc.status, tc.answer)
			}
			if got := resp.Header.Get("Content-Type"); got != tc.contentType {
				t.Errorf("Content-Type %q, want %q", got, tc.contentType)
			}
			if got := resp.Header.Get("Cache-Control"); got != tc.cache {
				t.Errorf("Cache-Control %q, want %q", got, tc.cache)
			}
			if allow := resp.Header.Get("Allow"); (tc.status == 405) != (allow == "GET, HEAD") {
				t.Errorf("Allow %q", allow)
			}
		})
	}
}

// TestHeadLength tells the length of the body that a HEAD leaves out.
func TestHeadLength(t *testing.T) {
	resp, _ := ask(t, built(t), http.MethodHead, "/console/assets/index-cD34.css", nil)
	if got := resp.Header.Get("Content-Length"); got != "11" {
		t.Errorf("Content-Length %q, want 11", got)
	}
}

// TestRedirect leads /console to its directory with the query, whatever
// host the request names.
func TestRedirect(t *testing.T) {
	for _, tc := range []struct{ target, want string }{
		{"/console", "/console/"},
		{"/console?a=b", "/console/?a=b"},
	} {
		resp, _ := ask(t, built(t), http.MethodGet, tc.target, nil)
		if got := resp.Header.Get("Location"); resp.StatusCode != http.StatusTemporaryRedirect || got != tc.want {
			t.Errorf("%s = %d to %q, want a redirect to %q", tc.target, resp.StatusCode, got, tc.want)
		}
	}
}

// TestServes tells Ruralz Console's paths from the REST API's.
func TestServes(t *testing.T) {
	for path, want := range map[string]bool{
		"/console": true, "/console/": true, "/console/audit": true,
		"/consoles": false, "/api/v1/audit": false, "/": false, "": false,
	} {
		if got := Serves(path); got != want {
			t.Errorf("Serves(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestSecurityHeaders sets the browser's limits on every answer, errors
// and redirects included.
func TestSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
			"base-uri 'none'; form-action 'none'; frame-ancestors 'none'; require-trusted-types-for 'script'; trusted-types 'none'",
		"X-Content-Type-Options":       "nosniff",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
	}
	h := built(t)
	for _, target := range []string{"/console", "/console/", "/console/assets/index-aB12.js", "/console/assets/none.js"} {
		resp, _ := ask(t, h, http.MethodGet, target, nil)
		for name, value := range want {
			if got := resp.Header.Get(name); got != value {
				t.Errorf("%s: %s %q, want %q", target, name, got, value)
			}
		}
	}
}

// TestCompression sends the compressed form to a client that admits it,
// and a file that gzip does not shrink as it is.
func TestCompression(t *testing.T) {
	h := built(t)
	for _, tc := range []struct {
		name   string
		accept []string
		gzip   bool
	}{
		{"none", nil, false},
		{"gzip", []string{"gzip"}, true},
		{"a browser's", []string{"gzip, deflate, br, zstd"}, true},
		{"upper case", []string{"GZIP"}, true},
		{"several fields", []string{"br", "gzip;q=0.5"}, true},
		{"refused", []string{"gzip;q=0"}, false},
		{"refused with decimals and spaces", []string{"gzip; q=0.000"}, false},
		{"anything", []string{"*"}, true},
		{"anything but gzip", []string{"gzip;q=0, *"}, false},
		{"anything but gzip, after it", []string{"*, gzip;q=0"}, false},
		{"nothing but gzip", []string{"*;q=0, gzip"}, true},
		{"another coding", []string{"br"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := ask(t, h, http.MethodGet, "/console/assets/index-aB12.js", http.Header{"Accept-Encoding": tc.accept})
			if got := resp.Header.Get("Content-Encoding") == "gzip"; got != tc.gzip {
				t.Fatalf("compressed %v, want %v", got, tc.gzip)
			}
			if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
				t.Errorf("Vary %q", got)
			}
			if tc.gzip {
				zr, err := gzip.NewReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(zr)
				if err != nil {
					t.Fatal(err)
				}
				body = string(b)
			}
			if body != script {
				t.Errorf("body %q", body)
			}
		})
	}
	resp, body := ask(t, h, http.MethodGet, "/console/assets/icon-eF56.svg", http.Header{"Accept-Encoding": {"gzip"}})
	if resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Vary") != "" || body != "<svg/>" {
		t.Errorf("a file that gzip does not shrink came as %q, %q", resp.Header.Get("Content-Encoding"), body)
	}
}

// TestRefusedBuilds names what is wrong with files no build writes.
func TestRefusedBuilds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
		want  string
	}{
		{"no page", fstest.MapFS{"dist/assets/a.js": {}}, "dist has no index.html"},
		{"a type it does not know", fstest.MapFS{"dist/index.html": {}, "dist/assets/a.wasm": {}}, "dist/assets/a.wasm has no known content type"},
		{"nothing", fstest.MapFS{}, "dist"},
	} {
		if _, err := newHandler(tc.files); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: newHandler = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestEmbedded holds the embedded files, the placeholder or a build that
// make console wrote, to the Content-Security-Policy they are served with:
// every file the page names is there, and nothing in it is inline.
func TestEmbedded(t *testing.T) {
	h, err := New()
	if err != nil {
		t.Fatal(err)
	}
	page := h.files[index].data
	for _, m := range regexp.MustCompile(`(?:src|href)="([^"]*)"`).FindAllSubmatch(page, -1) {
		resp, _ := ask(t, h, http.MethodGet, string(m[1]), nil)
		if !strings.HasPrefix(string(m[1]), Path+"/"+assetsDir+"/") || resp.StatusCode != http.StatusOK {
			t.Errorf("the page names %s, which is %d", m[1], resp.StatusCode)
		}
	}
	for _, inline := range []string{`<style`, `\sstyle=`, `\son\w+=`, `<script(?:[^>]*)>[^<]`, `javascript:`} {
		if found := regexp.MustCompile(inline).Find(page); found != nil {
			t.Errorf("the page holds the inline %q", found)
		}
	}
	if !bytes.Contains(page, []byte("Ruralz Console")) {
		t.Error("the page does not name Ruralz Console")
	}
	for name := range h.files {
		if strings.HasSuffix(name, ".map") {
			t.Errorf("the build ships the source map %s", name)
		}
	}
}
