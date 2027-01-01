// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/redact"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

// Tests for rejections of docs/architecture/03-data-plane.md "Activation"
// and the validation gate: the warn record, the count, lastRejected,
// transient retries with full-jitter backoff, readiness while no Revision
// is active, the compile deadline (RZ-CFG-044) and faults (RZ-CFG-045).

func TestRejectedRevisionKeepsServing(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-040", 3, "kind AIModel is not served by this release")))
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-040") == 1 })
	r.idle()
	if r.active() != rev("A").Digest || !r.ready.Ready() {
		t.Fatal("a rejected Revision changed what the Node serves")
	}
	recs := r.logs.find("revision rejected")
	if len(recs) != 1 {
		t.Fatalf("records %+v, want one warn record", recs)
	}
	rec := recs[0]
	if rec.level != 4 || rec.attrs["code"] != "RZ-CFG-040" || rec.attrs["diagnostics"] != int64(1) || rec.attrs["revision"] != rev("B").Digest.Short() {
		t.Errorf("record %+v", rec)
	}
	if f, ok := rec.attrs["findings"].(diag.List); !ok || len(f) != 1 || string(f[0].AppendText(nil)) != "ruralz.yaml:3:1 error RZ-CFG-040: kind AIModel is not served by this release" {
		t.Errorf("findings %#v", rec.attrs["findings"])
	}
	lr := r.l.Snapshots().LastRejected
	if lr == nil || lr.Digest == nil || *lr.Digest != rev("B").Digest.String() || lr.Code != "RZ-CFG-040" || lr.At != "2026-09-26T12:00:00Z" {
		t.Fatalf("lastRejected = %+v", lr)
	}
	// Deterministic: never retried.
	r.clk.Advance(2 * RetryMax)
	r.idle()
	if n := len(r.comp.calls()); n != 2 {
		t.Fatalf("compiled %d times, want 2: a deterministic rejection is not retried", n)
	}
}

func TestParseFailureIsRejectedWithoutDigest(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.clk.Advance(1500 * time.Millisecond)
	r.l.Offer(load(failedResult(diag.List{finding("RZ-CFG-001", 7, "parse error")})))
	r.idle()
	if n := r.metrics.rejections("RZ-CFG-001"); n != 1 {
		t.Fatalf("rejections{RZ-CFG-001} = %d, want 1: parse failures count", n)
	}
	lr := r.l.Snapshots().LastRejected
	if lr == nil || lr.Digest != nil || lr.Code != "RZ-CFG-001" || lr.At != "2026-09-26T12:00:01.5Z" {
		t.Fatalf("lastRejected = %+v, want a null digest", lr)
	}
	if r.active() != rev("A").Digest {
		t.Fatal("the active Revision changed")
	}
}

// TestLastRejected checks what /debug/snapshots says of the last rejected
// load: its digest, null without one, the code and the message of its first
// error, its time, and when the Node tries it again, null when it does not.
func TestLastRejected(t *testing.T) {
	digest, next := rev("B").Digest.String(), "2026-09-26T12:00:01Z"
	const at = "2026-09-26T12:00:00Z"
	warning := diag.Diagnostic{Code: "RZ-CFG-043", Severity: diag.SeverityWarning, Message: "a hot limit"}
	for _, tc := range []struct {
		name string
		load source.Load
		// refused are the findings of each compile of B.
		refused diag.List
		want    adminapi.Rejection
	}{
		{
			name: "refused for good, a warning beside its errors", load: load(result("B")),
			refused: diag.List{warning, finding("RZ-CFG-040", 3, "kind AIModel is not served"), finding("RZ-CFG-026", 9, "missing")},
			want:    adminapi.Rejection{Digest: &digest, Code: "RZ-CFG-040", Message: "kind AIModel is not served", At: at},
		},
		{
			name: "refused before it had a digest", load: load(failedResult(diag.List{finding("RZ-CFG-001", 7, "parse error")})),
			want: adminapi.Rejection{Code: "RZ-CFG-001", Message: "parse error", At: at},
		},
		{
			name: "tried again", load: load(result("B")), refused: diag.List{finding("RZ-CFG-026", 4, "the file is missing")},
			want: adminapi.Rejection{Digest: &digest, Code: "RZ-CFG-026", Message: "the file is missing", At: at, RetryAt: &next},
		},
		{
			name: "loaded again after the compile deadline", load: source.Load{Err: source.ErrDeadline, Trigger: source.TriggerSettled},
			want: adminapi.Rejection{
				Code: "RZ-CFG-044", At: at, RetryAt: &next,
				Message: "the Revision was not ready to publish within the compile deadline of 1m0s; the active Revision keeps serving",
			},
		},
		{
			name: "a fault of the load", load: source.Load{Err: errors.New("unexpected")},
			want: adminapi.Rejection{
				Code: "RZ-CFG-045", At: at,
				Message: "an internal fault while validating, compiling or activating the Revision; the active Revision keeps serving",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.comp.script(rev("B").Digest, findings(tc.refused...))
			r.start()
			r.booted()
			r.l.Offer(tc.load)
			waitFor(t, "the rejection", func() bool { return r.metrics.rejections(tc.want.Code) == 1 })
			if got := r.l.Snapshots().LastRejected; !reflect.DeepEqual(got, &tc.want) {
				t.Errorf("lastRejected %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestCompileDeadlineNamesThePolicies: the message of a Revision that was not
// ready at the compile deadline says the Filters of which Policies the compile
// was still building, so that the operator sees which Plugin takes that long to
// start.
func TestCompileDeadlineNamesThePolicies(t *testing.T) {
	r := newRig(t)
	started := make(chan struct{})
	r.comp.script(rev("B").Digest, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
		close(started)
		<-ctx.Done()
		return nil, nil, &compile.BuildingError{Policies: `Policy "waf" (Plugin "coraza")`, Err: ctx.Err()}
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	<-started
	r.clk.Advance(CompileDeadline)
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-044") == 1 })
	const want = `the Revision was not ready to publish within the compile deadline of 1m0s: it was still building the Filters of ` +
		`Policy "waf" (Plugin "coraza"); the active Revision keeps serving`
	if got := r.l.Snapshots().LastRejected; got == nil || got.Code != "RZ-CFG-044" || got.Message != want || got.RetryAt == nil {
		t.Errorf("lastRejected %+v, want one that is retried with the message %q", got, want)
	}
}

// TestLastRejectedOfARetry: each failed try is a rejection of its own, with its
// time and that of the next try, drawn from the backoff.
func TestLastRejectedOfARetry(t *testing.T) {
	r := newRig(t)
	r.l.rnd = fixedRand{v: ^uint64(0)} // the longest waits
	r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-039", 1, "port 8080 is in use")))
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	for _, try := range []struct {
		at, retryAt string
		wait        time.Duration
	}{
		{at: "2026-09-26T12:00:00Z", retryAt: "2026-09-26T12:00:02Z", wait: 2 * time.Second},
		{at: "2026-09-26T12:00:02Z", retryAt: "2026-09-26T12:00:06Z", wait: 4 * time.Second},
	} {
		var lr *adminapi.Rejection
		waitFor(t, "the rejection at "+try.at, func() bool {
			lr = r.l.Snapshots().LastRejected
			return lr != nil && lr.At == try.at
		})
		if lr.RetryAt == nil || *lr.RetryAt != try.retryAt || lr.Message != "port 8080 is in use" {
			t.Errorf("lastRejected %+v, want a retry at %s", lr, try.retryAt)
		}
		r.armed(try.wait)
		r.clk.Advance(try.wait)
	}
}

// TestLastRejectedWhileANewerLoadWaits: a Revision that is refused for good
// while the source has rendered it once more is tried again at once, and one
// that another Revision replaced meanwhile is not, though its failure would
// pass.
func TestLastRejectedWhileANewerLoadWaits(t *testing.T) {
	now := "2026-09-26T12:00:00Z"
	for _, tc := range []struct {
		name    string
		newer   string
		refused diag.Diagnostic
		retryAt *string
	}{
		{name: "the same Revision", newer: "B", refused: finding("RZ-CFG-040", 3, "not served"), retryAt: &now},
		{name: "another Revision", newer: "C", refused: finding("RZ-CFG-026", 3, "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			compiling, waits := make(chan struct{}, 2), make(chan struct{})
			// The first compile ends once the newer load waits; the one of that
			// load, if any, runs until the test ends.
			r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
				compiling <- struct{}{}
				<-waits
				return nil, diag.List{tc.refused}, nil
			}, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
				<-ctx.Done()
				return nil, nil, ctx.Err()
			})
			r.start()
			r.booted()
			r.l.Offer(load(result("B")))
			<-compiling
			r.l.Offer(load(result(tc.newer)))
			close(waits)
			waitFor(t, "the rejection", func() bool { return r.metrics.rejections(tc.refused.Code) == 1 })
			if lr := r.l.Snapshots().LastRejected; lr.Code != tc.refused.Code || !reflect.DeepEqual(lr.RetryAt, tc.retryAt) {
				t.Errorf("lastRejected %+v, want retryAt %v", lr, tc.retryAt)
			}
		})
	}
}

// recordedFindings returns the diagnostics a warn record of msg and the
// debug records after it carry, in record order: the warn record's
// findings, then each debug record's finding.
func recordedFindings(t *testing.T, recs []record) (diag.List, int64) {
	t.Helper()
	var out diag.List
	var count int64
	for _, rec := range recs {
		switch rec.level {
		case slog.LevelWarn:
			f, ok := rec.attrs["findings"].(diag.List)
			if !ok {
				t.Fatalf("findings %#v, want the diagnostics", rec.attrs["findings"])
			}
			out = append(out, f...)
			count, _ = rec.attrs["diagnostics"].(int64)
		case slog.LevelDebug:
			d, ok := rec.attrs["finding"].(diag.Diagnostic)
			if !ok {
				t.Fatalf("finding %#v, want a diagnostic", rec.attrs["finding"])
			}
			out = append(out, d)
		default:
			t.Fatalf("record %+v at level %v, want warn or debug", rec, rec.level)
		}
	}
	return out, count
}

// TestRejectionLogsTenFindings checks the records of a rejected load: up
// to ten diagnostics in the warn record, the rest at debug one per record,
// each a diag.Diagnostic the sink writes in its JSON form, so together
// they hold every diagnostic of the load, in order.
func TestRejectionLogsTenFindings(t *testing.T) {
	r := newRig(t)
	var ds diag.List
	for i := range 12 {
		ds = append(ds, finding("RZ-CFG-009", i+1, "reference "+strconv.Itoa(i)))
	}
	r.start()
	r.booted()
	r.l.Offer(load(failedResult(ds)))
	r.idle()
	recs := r.logs.find("revision rejected")
	var warn, debug int
	for _, rec := range recs {
		switch rec.level {
		case slog.LevelWarn:
			warn++
			if f := rec.attrs["findings"].(diag.List); len(f) != 10 || rec.attrs["diagnostics"] != int64(12) {
				t.Errorf("warn record carries %d findings of %v, want 10 of 12", len(f), rec.attrs["diagnostics"])
			}
		case slog.LevelDebug:
			debug++
			if rec.attrs["code"] != "RZ-CFG-009" {
				t.Errorf("debug record %+v", rec)
			}
		default:
			t.Errorf("record %+v at level %v, want warn or debug", rec, rec.level)
		}
	}
	if warn != 1 || debug != 2 {
		t.Fatalf("%d warn and %d debug records, want 1 and 2", warn, debug)
	}
	if got, n := recordedFindings(t, recs); n != 12 || !reflect.DeepEqual(got, ds) {
		t.Errorf("the records carry %d of %d diagnostics:\n%+v\nwant\n%+v", len(got), n, got, ds)
	}
	if n := r.metrics.rejections("RZ-CFG-009"); n != 1 {
		t.Fatalf("rejections = %d, want one per load", n)
	}
}

// lockedBuffer is a Writer the log sink's worker writes to while the test
// waits.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRejectionRecordsReadBack checks the rejection records as the Node's
// log sink writes them, through its redaction hook: the findings and
// finding members of the JSON lines read back with
// diag.Diagnostic.UnmarshalJSON to the load's diagnostics, which write the
// same text and JSON forms (docs/architecture/03-data-plane.md
// "Activation").
func TestRejectionRecordsReadBack(t *testing.T) {
	out := &lockedBuffer{}
	sink, err := logsink.New(logsink.Options{Stdout: out, Level: slog.LevelDebug, ReplaceAttr: redact.Default().ReplaceAttr})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sink.Run(ctx) }()

	r := newRig(t)
	r.cfg.Logger = sink.Logger("reload")
	if r.l, err = New(r.cfg); err != nil {
		t.Fatal(err)
	}
	ds := diag.List{{
		Code: "RZ-CFG-009", Severity: diag.SeverityError, Location: diag.Location{File: "routes/a.yaml", Line: 1, Column: 9},
		Resource: &diag.ResourceID{Kind: "Route", Name: "a"},
		Path: diag.Path{
			diag.Field("spec"), diag.Field("composition"), diag.Field("steps"), diag.Keyed("name", "stock & <x>"),
			diag.Index(2), diag.Item(json.Number("1.5")), diag.Item(json.RawMessage(`{"a":[true]}`)), diag.Field("upstream"),
		},
		Message: "Upstream \"inventroy\" not found\non two lines", Hint: `did you mean "inventory"?`,
		Related: []diag.Related{{Location: diag.Location{File: "upstreams/i.yaml", Line: 2, Column: 3}, Message: "declared in"}},
	}}
	for i := range 11 {
		ds = append(ds, finding("RZ-CFG-005", i+2, "rule "+strconv.Itoa(i)))
	}
	r.start()
	r.booted()
	r.l.Offer(load(failedResult(ds)))
	r.idle()
	r.stop()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	var got diag.List
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var rec struct {
			Msg      string           `json:"msg"`
			Findings diag.List        `json:"findings"`
			Finding  *diag.Diagnostic `json:"finding"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		switch rec.Msg {
		case "revision rejected":
			got = append(got, rec.Findings...)
		case "revision rejected: finding":
			got = append(got, *rec.Finding)
		}
	}
	for _, w := range []func(io.Writer, diag.List) error{diag.WriteText, diag.WriteJSON} {
		var a, b bytes.Buffer
		if err := w(&a, ds); err != nil {
			t.Fatal(err)
		}
		if err := w(&b, got); err != nil {
			t.Fatal(err)
		}
		if a.String() != b.String() {
			t.Errorf("the records read back write\n%s\nthe load's diagnostics write\n%s", b.String(), a.String())
		}
	}
}

// TestRejectionAfterDigestKeepsWarnings checks a load rejected after the
// digest: its records hold the warnings the configuration pipeline
// reported with the failing step's findings, sorted, while its code is
// the step's first error's and its warnings make it no more transient.
func TestRejectionAfterDigestKeepsWarnings(t *testing.T) {
	r := newRig(t)
	served := finding("RZ-CFG-040", 3, "kind AIModel is not served by this release")
	r.comp.script(rev("B").Digest, findings(served))
	r.start()
	r.booted()
	res := result("B")
	warns := diag.List{
		{Code: "RZ-CFG-043", Severity: diag.SeverityWarning, Message: "a hot limit", Location: diag.Location{File: "ruralz.yaml", Line: 9, Column: 5}},
		{Code: "RZ-CFG-013", Severity: diag.SeverityWarning, Message: "a secret-like variable", Location: diag.Location{File: "ruralz.yaml", Line: 2, Column: 7}},
	}
	res.Diagnostics = warns
	r.l.Offer(load(res))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-040") == 1 })
	r.idle()
	recs := r.logs.find("revision rejected")
	if len(recs) != 1 || recs[0].attrs["code"] != "RZ-CFG-040" {
		t.Fatalf("records %+v, want one rejection with the step's code", recs)
	}
	want := diag.List{warns[1], served, warns[0]}
	if got, n := recordedFindings(t, recs); n != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("the record carries %d of %d diagnostics:\n%+v\nwant\n%+v", len(got), n, got, want)
	}
	r.clk.Advance(2 * RetryMax)
	r.idle()
	if n := len(r.comp.calls()); n != 2 {
		t.Fatalf("compiled %d times, want 2: warnings make no rejection transient", n)
	}
}

// TestFailedSignatureComesFirst: a signature that does not pass gives a load
// its code and stands first in its record, whatever other findings the Bundle
// has before it; the others follow in the order of diagnostics.
func TestFailedSignatureComesFirst(t *testing.T) {
	r := newRig(t)
	broken, late, unsigned := finding("RZ-CFG-028", 3, "an artifact of another kind"), finding("RZ-CFG-063", 7, "an artifact of another kind"), finding("RZ-CFG-063", 9, "no valid signature")
	unsigned.SignatureFailed = true
	r.comp.script(rev("B").Digest, findings(unsigned, late, broken))
	r.start()
	r.booted()
	res := result("B")
	warn := diag.Diagnostic{Code: "RZ-CFG-043", Severity: diag.SeverityWarning, Message: "a hot limit", Location: diag.Location{File: "ruralz.yaml", Line: 5, Column: 5}}
	res.Diagnostics = diag.List{warn}
	r.l.Offer(load(res))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-063") == 1 })
	r.idle()
	recs := r.logs.find("revision rejected")
	if len(recs) != 1 || recs[0].attrs["code"] != "RZ-CFG-063" {
		t.Fatalf("records %+v, want one rejection with the code of the failed signature", recs)
	}
	want := diag.List{unsigned, broken, warn, late}
	if got, n := recordedFindings(t, recs); n != 4 || !reflect.DeepEqual(got, want) {
		t.Errorf("the record carries %d of %d diagnostics:\n%+v\nwant\n%+v", len(got), n, got, want)
	}
	if lr := r.l.Snapshots().LastRejected; lr == nil || lr.Code != "RZ-CFG-063" {
		t.Errorf("lastRejected %+v, want the code of the failed signature", lr)
	}
}

func TestTransientRejectionIsRetried(t *testing.T) {
	r := newRig(t)
	secret := finding("RZ-CFG-026", 4, "file:/etc/ruralz/tls.key is unreadable")
	// Two rejections, then the third compile succeeds.
	r.comp.script(rev("B").Digest, findings(secret), findings(secret), func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the first rejection", func() bool { return r.metrics.rejections("RZ-CFG-026") == 1 })
	r.idle()
	// The fixed jitter draws 0: the first retry waits RetryMin.
	r.armed(RetryMin)
	r.clk.Advance(RetryMin - time.Millisecond)
	r.idle()
	if n := len(r.comp.calls()); n != 2 {
		t.Fatalf("compiled %d times before the retry was due", n)
	}
	r.clk.Advance(time.Millisecond)
	waitFor(t, "the first retry", func() bool { return len(r.comp.calls()) == 3 })
	r.idle()
	if p := r.l.Snapshots().Pending; p == nil || *p != rev("B").Digest.String() {
		t.Fatal("the retried Revision is not pending")
	}
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")
	// Counted once; the failed retry logged at info.
	if n := r.metrics.rejections("RZ-CFG-026"); n != 1 {
		t.Fatalf("rejections = %d, want 1 for the one load", n)
	}
	if recs := r.logs.find("revision retry rejected"); len(recs) != 1 || recs[0].level != 0 {
		t.Fatalf("retry records %+v", recs)
	}
}

func TestBackoff(t *testing.T) {
	// Full jitter from 1 s to min(60 s, 1 s × 2^n).
	r := newRig(t)
	for n, ceiling := range map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 5: 32 * time.Second, 6: time.Minute, 9: time.Minute} {
		r.l.rnd = fixedRand{v: 0}
		if got := r.l.backoffLocked(n); got != RetryMin {
			t.Errorf("backoff(%d) with the lowest draw = %v, want 1s", n, got)
		}
		r.l.rnd = fixedRand{v: ^uint64(0)}
		if got := r.l.backoffLocked(n); got != ceiling {
			t.Errorf("backoff(%d) with the highest draw = %v, want %v", n, got, ceiling)
		}
	}
}

func TestEveryTransientCode(t *testing.T) {
	for _, code := range []string{"RZ-CFG-026", "RZ-CFG-039", "RZ-CFG-042", "RZ-CFG-044"} {
		if !(rejection{diags: diag.List{finding(code, 1, "x")}}).transient() {
			t.Errorf("%s is not transient", code)
		}
	}
	mixed := rejection{diags: diag.List{finding("RZ-CFG-026", 1, "x"), finding("RZ-CFG-040", 2, "y")}}
	if mixed.transient() {
		t.Error("a load with one deterministic failure is transient")
	}
	warnOnly := rejection{diags: diag.List{{Code: "RZ-CFG-043", Severity: diag.SeverityWarning}}}
	if warnOnly.transient() {
		t.Error("a load without errors is transient")
	}
	withWarn := rejection{diags: diag.List{finding("RZ-CFG-039", 1, "x"), {Code: "RZ-CFG-043", Severity: diag.SeverityWarning}}}
	if !withWarn.transient() {
		t.Error("a warning beside transient errors made the load deterministic")
	}
}

func TestRetryEndsWhenTheSourceChanges(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-039", 1, "listener \"web\": port 8080 in use")))
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-039") == 1 })
	r.l.Offer(load(result("C")))
	r.waitActive("C")
	r.clk.Advance(2 * RetryMax)
	r.idle()
	n := 0
	for _, in := range r.comp.calls() {
		if in.Validated.Revision.Digest == rev("B").Digest {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("B compiled %d times, want 1: a newer load replaces the retry", n)
	}
}

func TestBootTransientRejectionReadiness(t *testing.T) {
	// While no Revision is active, /readyz names each unresolved secretRef
	// and unbound listener of the boot load being retried; a refused State
	// Store URL is retried but names no reason.
	r := newRig(t)
	r.comp.script(rev("A").Digest, findings(
		finding("RZ-CFG-026", 3, "file:/run/secrets/tls.pem is unreadable"),
		finding("RZ-CFG-042", 5, "the State Store URL has no credentials"),
		finding("RZ-CFG-039", 9, "listener \"web\": port 8080 in use"),
	), func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	want := []string{"no_revision/", "secrets_unresolved/RZ-CFG-026", "listeners_unbound/RZ-CFG-039"}
	if got := r.reasons(); !slices.Equal(got, want) {
		t.Fatalf("reasons %v, want %v", got, want)
	}
	if d := r.ready.Readyz().Reasons[1].Detail; d != "file:/run/secrets/tls.pem is unreadable" {
		t.Errorf("detail %q", d)
	}
	// The secret appears: the retry activates and the Node is ready.
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("A")
	if !r.ready.Ready() {
		t.Fatalf("/readyz %+v after the retry activated", r.ready.Readyz())
	}
}

func TestBootStoreURLRejectionReadiness(t *testing.T) {
	// A boot load refused only for its State Store URL (RZ-CFG-042) is
	// retried, and /readyz names nothing for it beside no_revision.
	r := newRig(t)
	r.comp.script(rev("A").Digest, findings(
		finding("RZ-CFG-042", 5, "the State Store URL has no credentials"),
	), func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	if got := r.reasons(); !slices.Equal(got, []string{"no_revision/"}) {
		t.Fatalf("reasons %v, want no_revision only", got)
	}
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("A")
	if !r.ready.Ready() {
		t.Fatalf("/readyz %+v after the retry activated", r.ready.Readyz())
	}
}

func TestBootDeterministicRejectionReadiness(t *testing.T) {
	// A boot load that is not retried leaves only no_revision.
	r := newRig(t)
	r.comp.script(rev("A").Digest, findings(finding("RZ-CFG-040", 2, "unserved")))
	r.start()
	r.booted()
	if got := r.reasons(); !slices.Equal(got, []string{"no_revision/"}) {
		t.Fatalf("reasons %v, want no_revision only", got)
	}
	if recs := r.logs.find("no usable configuration"); len(recs) != 1 {
		t.Fatalf("records %+v", recs)
	}
}

func TestNewerFailureNeverChangesReadiness(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-026", 1, "missing secret"), finding("RZ-CFG-039", 2, "port in use")))
	r.start()
	r.booted()
	syncs := r.notifier.n.Load()
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-026") == 1 })
	r.idle()
	if !r.ready.Ready() || r.ready.Readyz().Revision != rev("A").Digest.Short() {
		t.Fatalf("/readyz %+v, want ready with A", r.ready.Readyz())
	}
	if r.notifier.n.Load() != syncs {
		t.Error("a failed newer Revision synced STATUS=")
	}
}

func TestLoadPastTheDeadlineReloads(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.l.Offer(source.Load{Err: source.ErrDeadline, Trigger: source.TriggerSettled})
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-044") == 1 })
	if lr := r.l.Snapshots().LastRejected; lr == nil || lr.Digest != nil {
		t.Fatalf("lastRejected = %+v", lr)
	}
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	waitFor(t, "the source to load again", func() bool {
		_, reloads, _ := r.src.counts()
		return reloads == 1
	})
}

func TestLoadPanicIsAFault(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.l.Offer(source.Load{Err: &source.PanicError{Value: "stage F", Stack: []byte("goroutine 1 [running]:\n")}})
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-045") == 1 })
	recs := r.logs.find("fault while activating")
	if len(recs) != 1 || recs[0].level != 8 || recs[0].attrs["stack"] != "goroutine 1 [running]:\n" ||
		recs[0].attrs["error"] != "source: the load panicked with a value of type string" {
		t.Fatalf("fault records %+v, want one error record with the type of the panic and the stack", recs)
	}
}

func TestCompileDeadline(t *testing.T) {
	// A compile still running when what remains of the 60 s deadline after
	// the load expires is rejected with the transient RZ-CFG-044.
	r := newRig(t)
	started := make(chan struct{})
	r.comp.script(rev("B").Digest, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
		close(started)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	ld := load(result("B"))
	ld.Spent = 20 * time.Second
	r.l.Offer(ld)
	<-started
	r.clk.Advance(40*time.Second - time.Millisecond)
	if n := r.metrics.rejections("RZ-CFG-044"); n != 0 {
		t.Fatal("rejected before the deadline")
	}
	r.clk.Advance(time.Millisecond)
	// The record follows the count.
	waitFor(t, "the deadline rejection", func() bool { return len(r.logs.find("revision rejected")) != 0 })
	recs := r.logs.find("revision rejected")
	if n := r.metrics.rejections("RZ-CFG-044"); n != 1 || len(recs) != 1 || recs[0].attrs["retry_in"] == nil {
		t.Fatalf("%d rejections, records %+v, want one that is retried", n, recs)
	}
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")
}

func TestCompilePanicIsRecovered(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
		panic("broken compile")
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the fault", func() bool { return r.metrics.rejections("RZ-CFG-045") == 1 })
	r.idle()
	if r.active() != rev("A").Digest {
		t.Fatal("the Node stopped serving A")
	}
	recs := r.logs.find("fault while activating")
	if len(recs) != 1 || recs[0].attrs["stack"] == nil || recs[0].attrs["error"] != "panicked with a value of type string" {
		t.Fatalf("records %+v, want the type of the panic and the stack", recs)
	}
	// Deterministic once reproduced: not retried.
	r.clk.Advance(2 * RetryMax)
	r.idle()
	if n := len(r.comp.calls()); n != 2 {
		t.Fatalf("compiled %d times", n)
	}
}

func TestErrorWithoutCodeIsAFault(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
		return nil, nil, errors.New("index out of range")
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the fault", func() bool { return r.metrics.rejections("RZ-CFG-045") == 1 })
	if recs := r.logs.find("fault while activating"); len(recs) != 1 || recs[0].attrs["error"] != "index out of range" {
		t.Fatalf("records %+v", recs)
	}
}

func TestPrepareFailureRejectsWithItsCode(t *testing.T) {
	// A port that cannot be bound rejects the Revision with the transient
	// RZ-CFG-039; the Parts readied before abort, the snapshot is
	// discarded, the active Revision keeps serving.
	r := newRig(t)
	r.start()
	r.booted()
	r.parts[1].set(func(p *fakePart) { p.prepareErr = bindError("admin port 9902: address in use") })
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-039") == 1 })
	r.idle()
	b := rev("B").Digest.Short()
	if !r.ev.has("abort:listeners:"+b) || r.ev.has("activate:"+b) {
		t.Fatalf("events %v, want the listeners aborted and B never activated", r.ev.all())
	}
	if c := r.comp.last(); c.discarded.Load() != 1 {
		t.Fatal("the rejected snapshot was not discarded")
	}
	if r.active() != rev("A").Digest {
		t.Fatal("the active Revision changed")
	}
	lr := r.l.Snapshots().LastRejected
	if lr == nil || lr.Code != "RZ-CFG-039" {
		t.Fatalf("lastRejected %+v", lr)
	}
	// Retried: the port frees.
	r.parts[1].set(func(p *fakePart) { p.prepareErr = nil })
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")
}

func TestPrepareErrorWithoutCodeIsAFault(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.parts[0].set(func(p *fakePart) { p.prepareErr = errors.New("unexpected") })
	r.l.Offer(load(result("B")))
	waitFor(t, "the fault", func() bool { return r.metrics.rejections("RZ-CFG-045") == 1 })
}

// TestPassingFindingsAreRetried checks that a compile whose every finding
// is transient for a reason its code does not tell, as a Plugin artifact
// whose registry did not answer, is retried with backoff.
func TestPassingFindingsAreRetried(t *testing.T) {
	r := newRig(t)
	r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
		return nil, diag.List{finding("RZ-CFG-028", 7, "Plugin \"filter\": the artifact is unavailable")}, compile.ErrTransient
	}, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-028") == 1 })
	r.idle()
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")
}

// TestUnavailableArtifactIsRetried checks that a compile refused only for
// policy artifacts whose registry did not answer is retried with backoff,
// while the same RZ-CFG-054 for a deterministic failure is not.
func TestUnavailableArtifactIsRetried(t *testing.T) {
	r := newRig(t)
	unavailable := finding("RZ-CFG-054", 7, "policy artifact registry.example/p@sha256:... is unavailable: connection refused")
	r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
		return nil, diag.List{unavailable}, compile.ErrArtifactsUnavailable
	}, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-054") == 1 })
	r.idle()
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")

	deterministic := finding("RZ-CFG-054", 7, "policy artifact registry.example/p@sha256:...: no valid signature")
	r.comp.script(rev("C").Digest, findings(deterministic))
	r.l.Offer(load(result("C")))
	waitFor(t, "the deterministic rejection", func() bool { return r.metrics.rejections("RZ-CFG-054") == 2 })
	waitFor(t, "the loader to settle", r.settled)
	if p := r.l.Snapshots().Pending; p != nil {
		t.Errorf("pending %s, want no retry of a deterministic RZ-CFG-054", *p)
	}
	if (rejection{diags: diag.List{deterministic}}).transient() {
		t.Error("a deterministic RZ-CFG-054 is transient")
	}
	if !(rejection{diags: diag.List{unavailable}, passing: true}).transient() {
		t.Error("an unavailable artifact is not transient")
	}
}
