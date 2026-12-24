// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"
)

// TestPrometheus accepts a metrics store whose answers nobody on the way
// can make up, and refuses every other setting, naming it but never the
// password it may hold.
func TestPrometheus(t *testing.T) {
	const ca, token = "    caFile: /ca\n", "    tokenFile: /token\n"
	for _, test := range []struct {
		name, url, more string
		// want is what the refusal says, empty for a valid setting.
		want string
	}{
		{name: "none"},
		{name: "https", url: "https://prometheus.monitoring.svc:9090", more: ca + token},
		{name: "a path", url: "https://metrics.example/prom/team"},
		{name: "an IPv6 address", url: "https://[2001:db8::1]:9090"},
		{name: "a proxy on localhost", url: "http://localhost:8005/workspaces/ws-1", more: token},
		{name: "a proxy on 127.0.0.1", url: "http://127.0.0.1:8005"},
		{name: "a proxy on ::1", url: "http://[::1]:8005"},

		{name: "only a CA", more: ca, want: "need metrics.prometheus.url"},
		{name: "only a token", more: token, want: "need metrics.prometheus.url"},
		{name: "cleartext", url: "http://prometheus:9090", want: `metrics.prometheus.url "http://prometheus:9090" is neither an https URL`},
		{name: "cleartext to an address", url: "http://10.0.0.1:9090", want: "is neither an https URL"},
		{name: "cleartext to a mapped loopback address", url: "http://[::ffff:127.0.0.1]:9090", want: "is neither an https URL"},
		{name: "a name that begins like a loopback address", url: "http://127.0.0.1.example", want: "is neither an https URL"},
		{name: "another scheme", url: "grpc://localhost:9090", want: "is neither an https URL"},
		{name: "a CA of a cleartext proxy", url: "http://localhost:8005", more: ca, want: "metrics.prometheus.caFile needs an https metrics.prometheus.url"},
		{name: "no scheme", url: "prometheus.example/api", want: "is not a URL with a host"},
		{name: "no host", url: "https:///prom", want: "is not a URL with a host"},
		{name: "only a port", url: "https://:9090", want: "is not a URL with a host"},
		{name: "a query", url: "https://metrics.example?tenant=a", want: "without query and fragment"},
		{name: "a fragment", url: "https://metrics.example/#a", want: "without query and fragment"},
		{name: "a port out of range", url: "https://metrics.example:70000", want: "metrics.prometheus.url"},
		{name: "no URL", url: "https://metrics.example/%zz", want: "metrics.prometheus.url is not a URL"},
		{name: "a password", url: "https://root:hunter2@metrics.example", want: "metrics.prometheus.tokenFile holds the store's credential"}, //nolint:gosec // G101: a made-up password.
		{name: "a password in what is no URL", url: "https://root:hunter2@metrics.example/%zz", want: "metrics.prometheus.url is not a URL"}, //nolint:gosec // G101: a made-up password.
		{name: "a relative file", url: "https://metrics.example", more: "    tokenFile: token\n", want: `metrics.prometheus.tokenFile "token" is not an absolute path`},
	} {
		in := "keyEncryptionKeyFile: /k\nmetrics:\n  prometheus:\n"
		if test.url != "" {
			in += "    url: '" + test.url + "'\n"
		}
		if in += test.more; test.url == "" && test.more == "" {
			in = "keyEncryptionKeyFile: /k\n"
		}
		c, err := Parse(t.Context(), []byte(in), "c.yaml")
		switch {
		case test.want == "" && (err != nil || c.Metrics.Prometheus.URL != test.url):
			t.Errorf("%s: Parse = %v, want no error", test.name, err)
		case test.want == "":
		case !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), test.want):
			t.Errorf("%s: Parse = %v, want ErrInvalid naming %q", test.name, err, test.want)
		case strings.Contains(err.Error(), "hunter2"):
			t.Errorf("%s: the refusal holds the password: %v", test.name, err)
		}
	}
}
