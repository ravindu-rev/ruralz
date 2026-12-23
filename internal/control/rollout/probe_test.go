// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scalar is the answer to an instant query that returns v.
func scalar(v string) string {
	return `{"status":"success","data":{"resultType":"scalar","result":[1780315200.123,"` + v + `"]}}`
}

// metricsServer starts a metrics store over TLS and returns it with the
// file of its CA certificate.
func metricsServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv, written(t, "ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
}

// written writes a file of a test.
func written(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// asking returns a client of the settings s points to.
func asking(s *Prometheus) *client {
	return &client{settings: func() Prometheus { return *s }, timeout: time.Minute}
}

// TestQueryOfAMetricsStore asks a store as its HTTP API says, trusting the
// CA the process configuration names and presenting its token, both read
// again at every query.
func TestQueryOfAMetricsStore(t *testing.T) {
	type got struct {
		method, path, token, kind string
		form                      url.Values
	}
	var last got
	srv, ca := metricsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		last = got{method: r.Method, path: r.URL.Path, token: r.Header.Get("Authorization"), kind: r.Header.Get("Content-Type"), form: r.PostForm}
		_, _ = w.Write([]byte(scalar("0.25")))
	})
	token := written(t, "token", "first\n")
	s := &Prometheus{URL: srv.URL + "/prometheus/", CAFile: ca, TokenFile: token}
	c := asking(s)
	const promql = `sum(rate(checkout_errors_total{env="prod"}[5m])) / 2`
	v, err := c.query(t.Context(), promql)
	if err != nil || v != 0.25 {
		t.Fatalf("query = %v, %v, want 0.25", v, err)
	}
	if last.method != http.MethodPost || last.path != "/prometheus/api/v1/query" || last.token != "Bearer first" || last.kind != "application/x-www-form-urlencoded" {
		t.Errorf("the store was asked with %+v", last)
	}
	if last.form.Get("query") != promql || last.form.Get("timeout") != "1m0s" || len(last.form) != 2 {
		t.Errorf("the store was asked for %v", last.form)
	}

	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.query(t.Context(), promql); err != nil || last.token != "Bearer second" {
		t.Errorf("after the token changed the store got %q, %v", last.token, err)
	}
	s.TokenFile = ""
	if _, err := c.query(t.Context(), promql); err != nil || last.token != "" {
		t.Errorf("without a token file the store got %q, %v", last.token, err)
	}

	// The settings are those of now, and so are the files.
	for name, test := range map[string]struct {
		s    Prometheus
		want string
	}{
		"no store":            {Prometheus{}, "metrics.prometheus.url is not set"},
		"no trust":            {Prometheus{URL: srv.URL}, "certificate"},
		"no CA file":          {Prometheus{URL: srv.URL, CAFile: ca + ".gone"}, "metrics.prometheus.caFile: "},
		"no certificate":      {Prometheus{URL: srv.URL, CAFile: token}, "metrics.prometheus.caFile " + token + " holds no PEM certificate"},
		"no token file":       {Prometheus{URL: srv.URL, CAFile: ca, TokenFile: token + ".gone"}, "metrics.prometheus.tokenFile: "},
		"a URL of no meaning": {Prometheus{URL: "https://store:port"}, "metrics.prometheus.url: "},
	} {
		*s = test.s
		if _, err := c.query(t.Context(), promql); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, test.want)
		}
	}
	*s = Prometheus{URL: srv.URL, CAFile: ca}
	if _, err := c.query(t.Context(), promql); err != nil {
		t.Errorf("after the settings are right again: %v", err)
	}
}

// TestQueryTakesNoRedirect sends a query and its token nowhere but to the
// store the process configuration names.
func TestQueryTakesNoRedirect(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		_, _ = w.Write([]byte(scalar("1")))
	}))
	defer other.Close()
	srv, ca := metricsServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	_, err := asking(&Prometheus{URL: srv.URL, CAFile: ca, TokenFile: written(t, "token", "secret")}).query(t.Context(), "up")
	if err == nil || err.Error() != "the metrics store answered HTTP 307 without a result" || reached {
		t.Errorf("query = %v, the other server was reached: %t", err, reached)
	}
}

// TestQueryIsBounded ends a query whose answer is too large, that takes too
// long, or whose term ended.
func TestQueryIsBounded(t *testing.T) {
	t.Run("size", func(t *testing.T) {
		srv, ca := metricsServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(scalar("1") + strings.Repeat(" ", maxAnswer)))
		})
		_, err := asking(&Prometheus{URL: srv.URL, CAFile: ca}).query(t.Context(), "up")
		if err == nil || err.Error() != fmt.Sprintf("the metrics store answered more than %d bytes", maxAnswer) {
			t.Errorf("query = %v", err)
		}
	})
	hang := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}
	t.Run("time", func(t *testing.T) {
		srv, ca := metricsServer(t, hang)
		c := asking(&Prometheus{URL: srv.URL, CAFile: ca})
		c.timeout = 10 * time.Millisecond
		if _, err := c.query(t.Context(), "up"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("query = %v, want the deadline", err)
		}
	})
	t.Run("term", func(t *testing.T) {
		srv, ca := metricsServer(t, hang)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := asking(&Prometheus{URL: srv.URL, CAFile: ca}).query(ctx, "up"); !errors.Is(err, context.Canceled) {
			t.Errorf("query = %v, want the cancellation", err)
		}
	})
	t.Run("late", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		if b, err := readAnswer(ctx, strings.NewReader(scalar("1"))); err != nil || string(b) != scalar("1") {
			t.Errorf("an answer in time = %q, %v", b, err)
		}
		cancel()
		if b, err := readAnswer(ctx, strings.NewReader(scalar("1"))); !errors.Is(err, context.Canceled) {
			t.Errorf("an answer after the end of its query = %q, %v", b, err)
		}
	})
}

// TestAnswersOfAMetricsStore takes one value and nothing else from an
// answer.
func TestAnswersOfAMetricsStore(t *testing.T) {
	vector := func(series ...string) string {
		return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(series, ",") + `]}}`
	}
	sample := func(v string) string { return `{"metric":{"job":"x"},"value":[1780315200.123,"` + v + `"]}` }
	tests := []struct {
		name   string
		status int
		body   string
		// want is the value as format writes it, fail the error.
		want, fail string
	}{
		{name: "scalar", body: scalar("0.3"), want: "0.3"},
		{name: "vector of one", body: vector(sample("12")), want: "12"},
		{name: "with warnings", body: `{"status":"success","warnings":["partial"],"data":{"resultType":"scalar","result":[1,"4"]}}`, want: "4"},
		{name: "exponent", body: scalar("1e-9"), want: "0.000000001"},
		{name: "infinite", body: scalar("+Inf"), want: "+Inf"},
		{name: "infinite below", body: vector(sample("-Inf")), want: "-Inf"},
		{name: "beyond range", body: scalar("1e999"), want: "+Inf"},
		{name: "not a number", body: vector(sample("NaN")), fail: "the query returned NaN, which is no value"},
		{name: "empty vector", body: vector(), fail: "the query returned no value"},
		{name: "several series", body: vector(sample("1"), sample("2"), sample("3")), fail: "the query returned 3 values, not one"},
		{name: "histogram", body: vector(`{"metric":{},"histogram":[1,{"count":"1"}]}`), fail: "the query returned a histogram, not one value"},
		{name: "matrix", body: `{"status":"success","data":{"resultType":"matrix","result":[]}}`, fail: "the query returned a matrix, not one value"},
		{name: "string", body: `{"status":"success","data":{"resultType":"string","result":[1,"a"]}}`, fail: "the query returned a string, not one value"},
		{name: "text for a number", body: scalar("many"), fail: "the query returned a value that is no number"},
		{name: "number for a text", body: `{"status":"success","data":{"resultType":"scalar","result":[1,4]}}`, fail: "the query returned a value that is no number"},
		{name: "scalar of another shape", body: `{"status":"success","data":{"resultType":"scalar","result":{}}}`, fail: "the metrics store answered a scalar without a value"},
		{name: "short scalar", body: `{"status":"success","data":{"resultType":"scalar","result":[1]}}`, fail: "the query returned a value that is no number"},
		{name: "vector of another shape", body: `{"status":"success","data":{"resultType":"vector","result":{}}}`, fail: "the metrics store answered a vector it did not encode"},
		{name: "refused query", status: 400, body: `{"status":"error","errorType":"bad_data","error":"1:5: parse error"}`, fail: "the metrics store answered HTTP 400: bad_data: 1:5: parse error"},
		{name: "error without a type", status: 503, body: `{"status":"error","error":"overloaded"}`, fail: "the metrics store answered HTTP 503: overloaded"},
		{name: "success of a failure", status: 500, body: scalar("1"), fail: "the metrics store answered HTTP 500 without a result"},
		{name: "page", status: 502, body: "<html>Bad Gateway</html>", fail: "the metrics store answered HTTP 502 without a result"},
		{name: "other JSON", body: `{"message":"ok"}`, fail: "the metrics store answered HTTP 200 without a result"},
		{name: "nothing", body: "", fail: "the metrics store answered HTTP 200 without a result"},
		{name: "long error", status: 422, body: `{"status":"error","errorType":"execution","error":"` + strings.Repeat("x", 4096) + `"}`, fail: "the metrics store answered HTTP 422: execution: " + strings.Repeat("x", maxDetail-len("execution: ")) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := tt.status
			if status == 0 {
				status = http.StatusOK
			}
			v, err := parseAnswer(status, []byte(tt.body))
			switch {
			case tt.fail != "":
				if err == nil || err.Error() != tt.fail {
					t.Errorf("parseAnswer = %v, %v, want the error %q", v, err, tt.fail)
				}
			case err != nil || format(v) != tt.want:
				t.Errorf("parseAnswer = %v, %v, want %s", v, err, tt.want)
			}
		})
	}
}
