// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Bounds of the external gates' queries (targets).
const (
	// queryTimeout bounds one query, and maxAnswer its answer.
	queryTimeout = 10 * time.Second
	maxAnswer    = 1 << 20
	// maxQueries bounds how many queries run at once; the others wait for
	// the next pass.
	maxQueries = 8
)

// Prometheus names the store the external gates query, the
// metrics.prometheus settings of the process configuration
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"): the base URL of its HTTP API, the file of the CA
// certificates it is trusted by, empty for the system's, and the file of a
// bearer token, empty for none.
type Prometheus struct {
	URL, CAFile, TokenFile string
}

// querier runs PromQL that returns one value.
type querier interface {
	query(ctx context.Context, promql string) (float64, error)
}

// client queries the store the process configuration names now, each query
// for at most timeout. It reads the CA and token files at every query, as
// either may be replaced under the same path.
type client struct {
	settings func() Prometheus
	timeout  time.Duration
}

// errNoStore is the answer of every external gate without a store.
var errNoStore = errors.New("metrics.prometheus.url is not set")

// query implements querier with one instant query, evaluated at the store's
// present time.
func (c *client) query(ctx context.Context, promql string) (float64, error) {
	s := c.settings()
	if s.URL == "" {
		return 0, errNoStore
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		return 0, fmt.Errorf("metrics.prometheus.url: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	form := url.Values{"query": {promql}, "timeout": {c.timeout.String()}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.JoinPath("api/v1/query").String(), strings.NewReader(form.Encode()))
	if err != nil {
		return 0, fmt.Errorf("metrics.prometheus.url: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if s.TokenFile != "" {
		token, err := os.ReadFile(s.TokenFile)
		if err != nil {
			return 0, fmt.Errorf("metrics.prometheus.tokenFile: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	tr, err := transport(s.CAFile)
	if err != nil {
		return 0, err
	}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		// The error of a request names its URL, which holds no secret.
		return 0, fmt.Errorf("query the metrics store: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := readAnswer(ctx, resp.Body)
	if err != nil {
		return 0, err
	}
	return parseAnswer(resp.StatusCode, b)
}

// readAnswer returns an answer of at most maxAnswer that came before ctx
// ended.
func readAnswer(ctx context.Context, body io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, maxAnswer+1))
	if err == nil {
		// A store that notices the end of the request ends its answer there,
		// which may still arrive and look complete.
		err = ctx.Err()
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the metrics store's answer: %w", err)
	case len(b) > maxAnswer:
		return nil, fmt.Errorf("the metrics store answered more than %d bytes", maxAnswer)
	}
	return b, nil
}

// transport returns an HTTP transport of one query that trusts caFile, or
// the system roots.
func transport(caFile string) (*http.Transport, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the path the process configuration names.
		if err != nil {
			return nil, fmt.Errorf("metrics.prometheus.caFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("metrics.prometheus.caFile %s holds no PEM certificate", caFile)
		}
		cfg.RootCAs = pool
	}
	return &http.Transport{TLSClientConfig: cfg, Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}, nil
}

// answer is the JSON answer of the Prometheus HTTP API to an instant query.
type answer struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

// parseAnswer returns the one value of an answer: a scalar, or an instant
// vector of one sample. NaN, what a ratio without any request is, compares
// with no threshold, so it is no value.
func parseAnswer(status int, b []byte) (float64, error) {
	var a answer
	err := json.Unmarshal(b, &a)
	if why := strings.Trim(a.ErrorType+": "+a.Error, ": "); err == nil && why != "" {
		return 0, fmt.Errorf("the metrics store answered HTTP %d: %s", status, clip(why))
	}
	if err != nil || a.Status != "success" || status != http.StatusOK {
		return 0, fmt.Errorf("the metrics store answered HTTP %d without a result", status)
	}
	var sample [2]json.RawMessage
	switch a.Data.ResultType {
	case "scalar":
		if err := json.Unmarshal(a.Data.Result, &sample); err != nil {
			return 0, errors.New("the metrics store answered a scalar without a value")
		}
	case "vector":
		var series []struct {
			Value []json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(a.Data.Result, &series); err != nil {
			return 0, errors.New("the metrics store answered a vector it did not encode")
		}
		switch {
		case len(series) == 0:
			return 0, errors.New("the query returned no value")
		case len(series) > 1:
			return 0, fmt.Errorf("the query returned %d values, not one", len(series))
		case len(series[0].Value) != 2:
			return 0, errors.New("the query returned a histogram, not one value")
		}
		copy(sample[:], series[0].Value)
	default:
		return 0, fmt.Errorf("the query returned a %s, not one value", clip(a.Data.ResultType))
	}
	var text string
	if err := json.Unmarshal(sample[1], &text); err != nil {
		return 0, errors.New("the query returned a value that is no number")
	}
	v, err := strconv.ParseFloat(text, 64)
	switch {
	case err != nil && !errors.Is(err, strconv.ErrRange):
		return 0, errors.New("the query returned a value that is no number")
	case math.IsNaN(v):
		return 0, errors.New("the query returned NaN, which is no value")
	}
	return v, nil
}

// format writes a value as Prometheus does.
func format(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	default:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
}

// probe is the external gates' readings of one Rollout in the gate window
// that opened at window. A new leader reads them anew: a value that did not
// hold failed the gate in the pass that read it.
type probe struct {
	window time.Time
	gates  map[string]*gateProbe
}

// gateProbe is one external gate's reading and its queries: when the last
// one started and whether it still runs.
type gateProbe struct {
	reading Reading
	read    bool
	started time.Time
	busy    bool
}

// readings returns what a Rollout's external gates returned in the gate
// window under way and starts the queries that are due: one when the window
// opens, one every interval, and one once it ends, so the last value is
// never of before the end.
func (t *Term) readings(ctx context.Context, r fleet.Rollout) []Reading {
	if r.WindowAt.IsZero() || r.Revert != nil || r.Spec == nil || len(r.Spec.Gates) == 0 || r.State == fleet.RolloutPaused {
		delete(t.probes, r.ID)
		return nil
	}
	p := t.probes[r.ID]
	if p == nil || !p.window.Equal(r.WindowAt) {
		p = &probe{window: r.WindowAt, gates: map[string]*gateProbe{}}
		t.probes[r.ID] = p
	}
	end := r.WindowAt.Add(window(r, r.Dispatched-1))
	var out []Reading
	for _, g := range r.Spec.Gates {
		q := p.gates[g.Name]
		if q == nil {
			q = &gateProbe{}
			p.gates[g.Name] = q
		}
		due := q.started.Add(fleet.GateInterval(g))
		switch {
		case q.started.IsZero():
			due = t.now
		case q.started.Before(end) && end.Before(due):
			due = end
		}
		switch {
		case q.busy:
		case t.now.Before(due):
			t.at(due)
		case t.querying < maxQueries:
			t.ask(ctx, q, g)
		}
		if q.read {
			out = append(out, q.reading)
		}
	}
	return out
}

// ask runs the query of an external gate beside the passes.
func (t *Term) ask(ctx context.Context, q *gateProbe, g v1alpha1.RolloutGate) {
	q.busy, q.started = true, t.now
	t.querying++
	t.jobs.start(ctx, func(ctx context.Context) func() {
		var v float64
		err := t.e.attempt(ctx, func() (err error) {
			v, err = t.e.query.query(ctx, g.Prometheus.Query)
			return err
		})
		at := t.e.o.Clock.Now().UTC()
		return func() {
			t.querying--
			q.busy, q.read = false, true
			next := Reading{Name: g.Name, At: at, Broken: q.reading.Broken}
			if err != nil {
				next.Error = clip(err.Error())
			} else {
				next.Value, next.Holds = format(v), Holds(g.Threshold, v)
				if !next.Holds && next.Broken == "" {
					next.Broken = next.Value
				}
			}
			q.reading = next
		}
	})
}
