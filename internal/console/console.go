// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package console serves Ruralz Console, the single-page application that
// make console builds from console/ into dist/, under /console on 8090
// (docs/engineering/02-repository-layout-and-conventions.md "Ruralz
// Console assets"). A build without it serves the committed placeholder
// page, which says so. The files are public: what they show comes from the
// REST API, which checks every request.
package console

import (
	"bytes"
	"compress/gzip"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// Path is where Ruralz Control serves Ruralz Console.
const Path = "/console"

// Names in dist.
const (
	root      = "dist"
	index     = "index.html"
	assetsDir = "assets"
)

// Cache-Control of a file whose name holds the hash of its content, and of
// everything else, which a new release changes under the same name.
const (
	cacheForever = "public, max-age=31536000, immutable"
	cacheNever   = "no-store"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the files of Ruralz Console under Path.
type Handler struct{ files map[string]file }

// file is one file with the headers it is served with.
type file struct {
	data, zipped             []byte // zipped is nil when gzip saves nothing
	contentType, cachePolicy string
}

// New returns the Handler of the embedded files.
func New() (*Handler, error) { return newHandler(dist) }

// newHandler reads the files under root, compresses them once, and
// refuses one without a known content type or a build without its page.
func newHandler(fsys fs.FS) (*Handler, error) {
	h := &Handler{files: map[string]file{}}
	err := fs.WalkDir(fsys, root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		served := strings.TrimPrefix(name, root+"/")
		f := file{data: data, contentType: contentType(served), cachePolicy: cacheNever}
		if f.contentType == "" {
			return fmt.Errorf("%s has no known content type", name)
		}
		if strings.HasPrefix(served, assetsDir+"/") {
			f.cachePolicy = cacheForever
		}
		if f.zipped, err = zip(data); err != nil {
			return err
		}
		h.files[served] = f
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("console: %w", err)
	}
	if _, ok := h.files[index]; !ok {
		return nil, fmt.Errorf("console: %s has no %s", root, index)
	}
	return h, nil
}

// contentType returns the content type of a file the build writes, empty
// for any other. It is a table of its own because the host's MIME table,
// which package mime reads, can differ.
func contentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	}
	return ""
}

// zip compresses data, or returns nil when that does not make it smaller.
func zip(data []byte) ([]byte, error) {
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if b.Len() >= len(data) {
		return nil, nil
	}
	return b.Bytes(), nil
}

// policy is the Content-Security-Policy: script, style, images and
// requests of this origin alone, nothing inline, no frame around the page
// and no markup made from a string.
func policy() string {
	return strings.Join([]string{
		"default-src 'none'", "script-src 'self'", "style-src 'self'", "img-src 'self'", "connect-src 'self'",
		"base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'",
		"require-trusted-types-for 'script'", "trusted-types 'none'",
	}, "; ")
}

// Serves reports whether a request path is Ruralz Console's.
func Serves(urlPath string) bool {
	return urlPath == Path || strings.HasPrefix(urlPath, Path+"/")
}

// ServeHTTP answers GET and HEAD with the file a path names. A path that
// names none is a screen's address, which the page routes itself, unless
// its first segment is a file name or the assets directory: that is a file
// this build does not have.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", policy())
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", cacheNever)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		header.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, Path+"/")
	if !ok {
		// Everything the page names is relative to the directory.
		to := Path + "/"
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, to, http.StatusTemporaryRedirect) //nolint:gosec // G710: the path is Ruralz Console's own, and only the query is the request's.
		return
	}
	f, ok := h.files[name]
	if !ok {
		if first, _, _ := strings.Cut(name, "/"); first == assetsDir || strings.Contains(first, ".") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		f = h.files[index]
	}
	body := f.data
	if f.zipped != nil {
		header.Set("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Values("Accept-Encoding")) {
			header.Set("Content-Encoding", "gzip")
			body = f.zipped
		}
	}
	header.Set("Content-Type", f.contentType)
	header.Set("Cache-Control", f.cachePolicy)
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

// acceptsGzip reports whether an Accept-Encoding header, which may come in
// several fields, admits gzip: by its name or by *, unless its weight is
// zero.
func acceptsGzip(fields []string) bool {
	accepted, named := false, false
	for item := range strings.SplitSeq(strings.Join(fields, ","), ",") {
		coding, params, _ := strings.Cut(item, ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding != "gzip" && (coding != "*" || named) {
			continue
		}
		named = named || coding == "gzip"
		weight := 1.0
		if q, ok := strings.CutPrefix(strings.ToLower(strings.ReplaceAll(params, " ", "")), "q="); ok {
			if v, err := strconv.ParseFloat(q, 64); err == nil {
				weight = v
			}
		}
		accepted = weight > 0
	}
	return accepted
}
