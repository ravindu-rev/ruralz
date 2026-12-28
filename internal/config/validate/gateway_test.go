// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strings"
	"testing"
)

// gatewayWith returns the base Bundle whose Gateway file has text placed
// before the line anchor, which it holds once.
func gatewayWith(t *testing.T, anchor, text string) map[string]string {
	t.Helper()
	files := readDirs(t, baseDir)
	g := files["ruralz.yaml"]
	if strings.Count(g, anchor) != 1 {
		t.Fatalf("the base Gateway holds %q %d times, want once", anchor, strings.Count(g, anchor))
	}
	files["ruralz.yaml"] = strings.Replace(g, anchor, text+anchor, 1)
	return files
}

// TestChunkCap: a set limits.maxChunkBytes is at least 32 KiB and at most a
// quarter of limits.maxBufferedBytes, authored or default (RZ-CFG-005 at the
// field, naming where the budget is set); a default is never a finding,
// however small the budget, since the Node lowers it.
func TestChunkCap(t *testing.T) {
	const path = "spec.limits.maxChunkBytes"
	tests := []struct {
		name, limits string
		want         []string // per finding, a part of its text form
	}{
		{"default beside a small budget", "maxBufferedBytes: 1Mi", nil},
		{"materialized default", "maxRequestBodyBytes: 1Mi", nil},
		{"least", "maxChunkBytes: 32Ki", nil},
		{"below least", "maxChunkBytes: 32767", []string{"limits.maxChunkBytes is 32767 bytes, below the least cap of 32768 bytes (32Ki)"}},
		{"share of an authored budget", "maxBufferedBytes: 8Mi, maxChunkBytes: 2Mi", nil},
		{"past that share", "maxBufferedBytes: 8Mi, maxChunkBytes: 2097153", []string{
			"limits.maxChunkBytes is 2097153 bytes, more than the 2097152 bytes that streams may hold, 25% of limits.maxBufferedBytes (8388608) (lower maxChunkBytes or raise maxBufferedBytes) (maxBufferedBytes set in ",
		}},
		{"share of the default budget", "maxChunkBytes: 128Mi", nil},
		{"past that share", "maxChunkBytes: 134217729", []string{"more than the 134217728 bytes that streams may hold, 25% of limits.maxBufferedBytes (536870912) (lower maxChunkBytes or raise maxBufferedBytes)\n"}},
		{"the default value, written out, past the share", "maxBufferedBytes: 2Mi, maxChunkBytes: 1Mi", []string{"limits.maxChunkBytes is 1048576 bytes, more than the 524288 bytes"}},
		{"below least and past the share", "maxBufferedBytes: 64Ki, maxChunkBytes: 20Ki", []string{"below the least cap", "more than the 16384 bytes"}},
	}
	v := newValidator(t, nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, files := loadFiles(t, gatewayWith(t, "  trustedProxies:", "  limits: {"+tt.limits+"}\n"))
			_, ds := stageH(t, v, b, files, 2)
			if len(ds) != len(tt.want) {
				t.Fatalf("%d findings, want %d:\n%s", len(ds), len(tt.want), diagText(t, ds))
			}
			text := diagText(t, ds)
			for i, d := range ds {
				if d.Code != CodeSchema || d.Path.String() != path {
					t.Errorf("finding %s at %s, want %s at %s", d.Code, d.Path, CodeSchema, path)
				}
				if !strings.Contains(text, tt.want[i]) {
					t.Errorf("no finding says %q:\n%s", tt.want[i], text)
				}
			}
		})
	}
}

// TestListenerHTTP3: http3 needs an https listener, since HTTP/3 has no
// cleartext form, and one without proxyProtocol, since a QUIC connection
// carries no PROXY protocol header; http3AdvertisedPort needs a listener
// that serves HTTP/3, which any other would ignore (RZ-CFG-005 at the
// field).
func TestListenerHTTP3(t *testing.T) {
	const http = "    - name: https\n" // where the http listener ends
	tests := []struct {
		name, before, line string
		want               string // "" for no finding
	}{
		{"https", "      tls:\n", "      http3: true\n", ""},
		{"https with an advertised port", "      tls:\n", "      http3: true\n      http3AdvertisedPort: 443\n", ""},
		{"http with http3 off", http, "      http3: false\n", ""},
		{"https with proxyProtocol off", "      tls:\n", "      http3: true\n      proxyProtocol: false\n", ""},
		{"proxyProtocol with http3 off", "      tls:\n", "      http3: false\n      proxyProtocol: true\n", ""},
		{
			"proxyProtocol", "      tls:\n", "      http3: true\n      proxyProtocol: true\n",
			`spec.listeners[name=https].http3: listener "https" requires a PROXY protocol header on every connection, which an HTTP/3 connection cannot carry (remove http3, or serve it on a listener without proxyProtocol)`,
		},
		{
			"http", http, "      http3: true\n",
			`spec.listeners[name=http].http3: listener "http" has protocol http, and HTTP/3 runs over TLS only (use protocol https, or remove http3)`,
		},
		{
			"http with an advertised port too", http, "      http3: true\n      http3AdvertisedPort: 443\n",
			`spec.listeners[name=http].http3: listener "http" has protocol http, and HTTP/3 runs over TLS only (use protocol https, or remove http3)`,
		},
		{
			"advertised port without http3", "      tls:\n", "      http3AdvertisedPort: 443\n",
			`spec.listeners[name=https].http3AdvertisedPort: listener "https" advertises a port for HTTP/3 without http3: true, which would serve it (set http3: true, or remove http3AdvertisedPort)`,
		},
		{
			"advertised port with http3 off", "      tls:\n", "      http3: false\n      http3AdvertisedPort: 443\n",
			`spec.listeners[name=https].http3AdvertisedPort: listener "https" advertises a port for HTTP/3 without http3: true, which would serve it (set http3: true, or remove http3AdvertisedPort)`,
		},
	}
	v := newValidator(t, nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, files := loadFiles(t, gatewayWith(t, tt.before, tt.line))
			_, ds := stageH(t, v, b, files, 2)
			text := diagText(t, ds)
			if tt.want == "" {
				if len(ds) > 0 {
					t.Errorf("want no diagnostics, got:\n%s", text)
				}
				return
			}
			if len(ds) != 1 || !strings.Contains(text, "error "+CodeSchema+" Gateway/edge "+tt.want+"\n") {
				t.Errorf("want one %s %s, got:\n%s", CodeSchema, tt.want, text)
			}
		})
	}
}
