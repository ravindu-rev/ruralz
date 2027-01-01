// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// WebhookOptions configure a Webhook; every field may be left zero.
type WebhookOptions struct {
	// Converters convert the objects, and decide which versions there are;
	// nil selects convert.Default().
	Converters *convert.Registry
	// Version is the release a failure names; empty selects buildinfo's.
	Version string
	// Clock bounds the waits; nil selects clock.Real().
	Clock clock.Clock
	// Logger receives the records of failures; nil discards them.
	Logger *slog.Logger
	// Metrics record what becomes of the requests; nil records nothing.
	Metrics *Metrics
}

// Webhook is the conversion webhook. It is safe for concurrent use.
type Webhook struct {
	conv    *convert.Registry
	version string
	clk     clock.Clock
	// served are the versions there are, as the definitions name them, and
	// kinds the kinds they define.
	served, kinds []string
	max           limits
	text          *budget
	slots         chan struct{}
	failed        failures
	log           *slog.Logger
	met           *Metrics
}

// NewWebhook returns the conversion webhook of a release.
func NewWebhook(o WebhookOptions) *Webhook {
	return newWebhook(o, limits{
		body: MaxBody, objects: MaxObjects, text: MaxText, conversions: max(1, runtime.GOMAXPROCS(0)/2),
		connections: MaxConnections, wait: MaxWait,
	})
}

func newWebhook(o WebhookOptions, most limits) *Webhook {
	if o.Converters == nil {
		o.Converters = convert.Default()
	}
	if o.Version == "" {
		o.Version = buildinfo.Get().Version
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	h := &Webhook{
		conv: o.Converters, version: o.Version, clk: o.Clock, served: Versions(o.Converters.Served()), max: most,
		text: &budget{left: most.text}, slots: make(chan struct{}, most.conversions), failed: failures{clk: o.Clock, log: o.Logger},
		log: o.Logger, met: o.Metrics,
	}
	for _, res := range resources() {
		h.kinds = append(h.kinds, res.Kind)
	}
	return h
}

// resources returns the ten kinds, the namespaced ones first.
func resources() []kube.Resource {
	namespaced, cluster := crd.Resources()
	return append(namespaced, cluster...)
}

// Versions returns apiVersions of a Bundle, such as ruralz/v1alpha1, as the
// definitions name them: ruralz.io/v1alpha1.
func Versions(apiVersions []string) []string {
	out := make([]string, len(apiVersions))
	for i, v := range apiVersions {
		_, version, _ := strings.Cut(v, "/")
		out[i] = crd.Group + "/" + version
	}
	return out
}

// Server returns the server of the webhook and the listener to serve it on,
// over ln: HTTP/1.1, which is all the API server speaks to a webhook, over
// TLS 1.3 with what certificate returns at the time. errorLog receives what
// net/http has to say of a connection.
func (h *Webhook) Server(ln net.Listener, certificate func() (*tls.Certificate, error), errorLog slog.Handler) (*http.Server, net.Listener) {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler: faultlog.Handler(h.log, h), Protocols: protocols, MaxHeaderBytes: MaxHeaderBytes,
		ReadHeaderTimeout: ReadHeaderTimeout, ReadTimeout: ReadTimeout, WriteTimeout: WriteTimeout, IdleTimeout: IdleTimeout,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS13,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return certificate() },
		},
		ErrorLog: slog.NewLogLogger(errorLog, slog.LevelDebug),
	}, limit(ln, h.max.connections)
}

// errBusy is a request that the bounds of all requests leave no room for.
var errBusy = errors.New("the conversion webhook has as many requests as it takes at a time")

// tooLongError is a body over the bound, which it holds.
type tooLongError int

func (e tooLongError) Error() string {
	return "the request is longer than the " + strconv.Itoa(int(e)) + " bytes the conversion webhook takes"
}

// unreadError is a body that did not arrive.
type unreadError struct{ cause error }

func (e *unreadError) Error() string { return "the request's body was not read: " + e.cause.Error() }

// refusedError is a request that is answered with a failure of the contract.
type refusedError struct {
	// reason is what a record says, object names the object it is about, if
	// any, and message is what the API server shows.
	reason, object, message string
}

func (e *refusedError) Error() string { return e.message }

// ServeHTTP implements http.Handler.
func (h *Webhook) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if status, message := check(req); status != 0 {
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", http.MethodPost)
		}
		refuse(w, status, message)
		return
	}
	begun := h.clk.Now()
	held := &hold{b: h.text}
	defer held.release()
	answer, became, err := h.answer(req, held)
	if err != nil {
		h.fail(req.Context(), w, err, begun)
		return
	}
	h.met.answered(became, h.clk.Since(begun))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	// The API server notices an answer that does not arrive.
	_, _ = w.Write(answer)
}

// check returns the status and the message of a request that is none of the
// API server's, which its header tells, and 0 for one that may be.
func check(req *http.Request) (int, string) {
	if req.URL.Path != Path {
		return http.StatusNotFound, "the conversion webhook serves " + Path + " only"
	}
	if req.Method != http.MethodPost {
		return http.StatusMethodNotAllowed, "the conversion webhook takes a POST only"
	}
	if t, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || t != "application/json" {
		return http.StatusUnsupportedMediaType, "the conversion webhook takes application/json only"
	}
	if e := req.Header.Get("Content-Encoding"); e != "" && !strings.EqualFold(e, "identity") {
		return http.StatusUnsupportedMediaType, "the conversion webhook takes no encoded body"
	}
	return 0, ""
}

// answer returns the text that answers req: a ConversionReview with the
// objects converted, or with the failure of a request that cannot be served.
// The result says which one it is.
func (h *Webhook) answer(req *http.Request, held *hold) ([]byte, result, error) {
	ctx := req.Context()
	body, err := h.read(req.Body, req.ContentLength, held)
	if err != nil {
		return nil, 0, err
	}
	if err := h.turn(ctx); err != nil {
		return nil, 0, err
	}
	defer func() { <-h.slots }()
	rv, err := readReview(body, h.max.objects)
	if err != nil {
		return nil, 0, err
	}
	answer, err := h.convert(ctx, rv, held)
	var no *refusedError
	if !errors.As(err, &no) {
		return answer, resultConverted, err
	}
	h.failed.add(ctx, no.reason, no.object)
	answer = append(begin(nil, rv.uid), `],"result":{"status":"Failed","message":`...)
	if answer, err = jsonval.AppendString(answer, clip(no.message, maxMessage)); err != nil {
		return nil, 0, fmt.Errorf("the message of a failure: %w", err)
	}
	return append(answer, `}}}`...), resultRefused, nil
}

// read returns the body. Its buffer grows as the bytes arrive: a length that
// is only announced takes nothing from other requests.
func (h *Webhook) read(body io.Reader, announced int64, held *hold) ([]byte, error) {
	// One byte over the bound tells a longer body from one that fits.
	most := h.max.body + 1
	size := FirstText
	if announced > 0 && announced < FirstText {
		size = int(announced) + 1
	}
	buf := make([]byte, 0, min(size, most))
	for {
		var ok bool
		if buf, ok = held.grow(buf, 1, most); !ok {
			return nil, errBusy
		}
		n, err := body.Read(buf[len(buf):min(cap(buf), most)])
		buf = buf[:len(buf)+n]
		switch {
		case len(buf) == most:
			return nil, tooLongError(h.max.body)
		case errors.Is(err, io.EOF):
			return buf, nil
		case err != nil:
			return nil, &unreadError{cause: err}
		}
	}
}

// turn waits for one of the slots, which the caller gives back.
func (h *Webhook) turn(ctx context.Context) error {
	select {
	case h.slots <- struct{}{}:
		return nil
	default:
	}
	t := h.clk.NewTimer(h.max.wait)
	defer t.Stop()
	select {
	case h.slots <- struct{}{}:
		return nil
	case <-t.C():
		return errBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

// begin appends an answer up to its first object.
func begin(dst, uid []byte) []byte {
	dst = append(dst, `{"apiVersion":"`+reviewVersion+`","kind":"`+reviewKind+`","response":{"uid":`...)
	dst = append(dst, uid...)
	return append(dst, `,"convertedObjects":[`...)
}

// convert returns the answer to rv with every object converted. A
// refusedError says why there is none.
func (h *Webhook) convert(ctx context.Context, rv review, held *hold) ([]byte, error) {
	if rv.fault != "" {
		return nil, &refusedError{reason: "malformed", message: "the ConversionReview is malformed: " + rv.fault}
	}
	if rv.count > h.max.objects {
		return nil, &refusedError{reason: "too many objects", message: fmt.Sprintf("the request holds %d objects, and the conversion webhook takes %d", rv.count, h.max.objects)}
	}
	if reason, message := h.unserved(rv.target); reason != "" {
		return nil, &refusedError{reason: reason, message: "the objects are wanted in " + message}
	}
	const end = `],"result":{"status":"Success"}}}`
	size := len(begin(nil, rv.uid)) + len(end)
	for _, o := range rv.objects {
		size += len(o.text) + len(rv.target) + len(`,`)
	}
	out, ok := held.grow(nil, size, 0)
	if !ok {
		return nil, errBusy
	}
	out = begin(out, rv.uid)
	for i, o := range rv.objects {
		text, err := h.object(ctx, o, rv.target, o.label(i))
		if err != nil {
			return nil, err
		}
		// A converter may write more than the version.
		if out, ok = held.grow(out, len(text)+len(`,`)+len(end), math.MaxInt); !ok {
			return nil, errBusy
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, text...)
	}
	return append(out, end...), nil
}

// unserved says why the release does not serve apiVersion, for a record and
// as the end of a message, and nothing about one that it serves.
func (h *Webhook) unserved(apiVersion string) (reason, message string) {
	if slices.Contains(h.served, apiVersion) {
		return "", ""
	}
	name := diag.Quote(apiVersion)
	if !strings.HasPrefix(apiVersion, crd.Group+"/") {
		return "another group", name + ", which is not of the group " + crd.Group
	}
	return "a version this release does not serve", name + ", which this release of Ruralz Control (" + h.version + ") does not serve: it serves " +
		strings.Join(h.served, " and ") + ", and a definition gets another version once the upgrade to the release that serves it is finalized"
}

// object returns the text of o in the version target.
func (h *Webhook) object(ctx context.Context, o object, target, label string) ([]byte, error) {
	if reason, message := h.unserved(o.apiVersion); reason != "" {
		return nil, &refusedError{reason: reason, object: label, message: label + " is in " + message}
	}
	if !slices.Contains(h.kinds, o.kind) {
		return nil, &refusedError{reason: "another kind", object: label, message: label + " is of no kind of the group " + crd.Group + ", which has " + strings.Join(h.kinds, ", ")}
	}
	if o.apiVersion == target {
		return o.text, nil
	}
	text, ds, err := render.ConvertObject(ctx, o.text, target, h.conv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if text == nil {
		return nil, &refusedError{reason: "not convertible", object: label, message: label + " does not convert to " + target + problems(ds)}
	}
	return text, nil
}

// problems says what the errors of ds are, for the end of a message.
func problems(ds diag.List) string {
	var out strings.Builder
	sep := ": "
	for _, d := range ds {
		if d.Severity == diag.SeverityWarning {
			continue
		}
		out.WriteString(sep)
		if len(d.Path) > 0 {
			out.WriteString(d.Path.String() + ": ")
		}
		out.WriteString(d.Message + " (" + d.Code + ")")
		sep = "; "
	}
	return out.String()
}

// fail answers a request that the contract has no answer for, and that began
// at begun.
func (h *Webhook) fail(ctx context.Context, w http.ResponseWriter, err error, begun time.Time) {
	var long tooLongError
	var unread *unreadError
	reason, status, became := "internal", http.StatusInternalServerError, resultFailed
	switch {
	case ctx.Err() != nil:
		// Whoever asked is gone.
		return
	case errors.Is(err, errBusy):
		reason, status, became = "busy", http.StatusServiceUnavailable, resultBusy
		w.Header().Set("Retry-After", "1")
	case errors.As(err, &long):
		reason, status, became = "a body over the bound", http.StatusRequestEntityTooLarge, resultRefused
	case errors.As(err, &unread):
		reason, status, became = "a body that did not arrive", http.StatusBadRequest, resultRefused
	case errors.Is(err, errMalformed):
		reason, status, became = "malformed", http.StatusBadRequest, resultRefused
	}
	h.failed.add(ctx, reason, "")
	h.met.answered(became, h.clk.Since(begun))
	refuse(w, status, clip(err.Error(), maxMessage))
}

// refuse answers with an error of HTTP, whose text the API server shows. The
// connection closes, as the body may not have been read.
func refuse(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message+"\n")
}
