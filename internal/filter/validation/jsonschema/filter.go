// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeValidationJSONSchema

// Codes, each registered in internal/errcode.
const (
	// CodeConfig is an invalid config.schema.
	CodeConfig = "RZ-CFG-005"
	// CodeRejected is a request body the Policy refuses.
	CodeRejected = "RZ-RT-009"
)

// Problem details of RZ-RT-009. They are fixed operator-facing text; a
// mismatch names a keyword location of the schema and never request
// content.
const (
	// DetailContentType: the media type is not JSON.
	DetailContentType = "Content-Type is not JSON"
	// DetailCoding: the body has a content coding, which the Node does not
	// decode, so what the Upstream reads is not what the schema would check.
	DetailCoding = "Request body has a content coding"
	// DetailEmpty: the body is empty.
	DetailEmpty = "Request body is empty"
	// DetailInvalid: the body is not one strict JSON value.
	DetailInvalid = "Request body is not valid JSON"
	// DetailNumber: a body number is outside the number bounds while the
	// schema compares numbers (package documentation).
	DetailNumber = "Request body has a number out of range"
	// DetailMismatch prefixes the keyword location of a schema mismatch;
	// a mismatch at the schema root is DetailMismatch alone.
	DetailMismatch = "Request body does not match the schema"
)

// Errors handed to the executor as the cause of cannot decide.
var (
	// errDecodedTooLarge: the decoded body costs more than
	// filter.DecodedLimitFactor times the raw limit (413 RZ-RT-003).
	errDecodedTooLarge = fmt.Errorf("validation.json-schema: decoded body over its limit: %w", filter.ErrTooLarge)
	// errWorkingSetTooLarge: the decision pass may hold more than
	// WorkingSetFactor times the raw limit besides the decoded values (413
	// RZ-RT-003).
	errWorkingSetTooLarge = fmt.Errorf("validation.json-schema: validating the body may hold more than its working-set limit: %w", filter.ErrTooLarge)
	// errNestingTooDeep: a body value is nested as deep as the schema's
	// nesting limit, where one value may take more than MaxEvaluations
	// evaluations, on a path whose state does not bound it (413
	// RZ-RT-003).
	errNestingTooDeep = fmt.Errorf("validation.json-schema: the body nests deeper than validating it under the schema is bounded: %w", filter.ErrTooLarge)
	// errWorkTooLarge: validating the body may take more than WorkPerByte
	// work units per byte of the raw limit (413 RZ-RT-003).
	errWorkTooLarge = fmt.Errorf("validation.json-schema: validating the body may take more than its work limit: %w", filter.ErrTooLarge)
	// errReservationTooLarge: the decoded values and the decision pass's
	// working set hold more than ReservationFactor times the raw limit
	// together (413 RZ-RT-003).
	errReservationTooLarge = fmt.Errorf("validation.json-schema: the decoded body and the working set of validating it exceed the reservation limit: %w", filter.ErrTooLarge)
	// errNoMessage: the Exchange has no message in onRequestBody.
	errNoMessage = errors.New("validation.json-schema: no request message")
)

// maxDetailLocation bounds the keyword location a detail quotes
// (proposed): a longer one is cut back to its longest ancestor that fits,
// which is still a location in the schema.
const maxDetailLocation = 256

// mismatchDetail returns the RZ-RT-009 detail for a keyword location.
func mismatchDetail(keywordLocation string) string {
	if len(keywordLocation) > maxDetailLocation {
		keywordLocation = keywordLocation[:strings.LastIndexByte(keywordLocation[:maxDetailLocation+1], '/')]
	}
	if keywordLocation == "" {
		return DetailMismatch
	}
	return DetailMismatch + " at " + keywordLocation
}

// Factory builds validation.json-schema Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// sharedKey keys a compiled Schema in a snapshot's filter.Shared.
type sharedKey struct{ sum [32]byte }

// Build compiles env.Config's schema, reusing the Schema of env.Previous
// when the normalized document is unchanged and sharing one Schema per
// document within a snapshot. A schema that does not compile is an error
// carrying RZ-CFG-005, as are a config of the wrong type and an empty
// schema. A ctx that has ended is its error, unchanged and without a
// code, at the start and between the stages of a compile (the library's
// own compile cannot be interrupted), so a canceled or superseded
// snapshot compile stops early; so is a failure of env.Shared that is no
// finding about the schema. Such an error without an RZ-CFG code is an
// operational failure of the snapshot compile, not a rejection of the
// Revision: the filter.Factory contract says every error carries one and
// does not record these exceptions yet.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.ValidationJSONSchemaConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "validation.json-schema: config is %T, want *v1alpha1.ValidationJSONSchemaConfig", env.Config)
	}
	if len(cfg.Schema) == 0 {
		return nil, errcode.Errorf(CodeConfig, "validation.json-schema: config.schema is required")
	}
	status := errcode.Status(CodeRejected)
	if status == 0 {
		return nil, errcode.Errorf(CodeConfig, "validation.json-schema: %s has no registered status", CodeRejected)
	}
	p, issues := prepare(cfg.Schema)
	if len(issues) > 0 {
		return nil, errcode.Wrap(CodeConfig, &CompileError{Issues: issues})
	}
	limits := limitsOf(env.Limits.MaxRequestBodyBytes)
	prev, _ := env.Previous.(*Filter)
	if prev != nil && prev.schema.sum == p.sum && prev.status == status && prev.limits == limits {
		// Carried over unchanged: its Schema also serves the other
		// Policies of this snapshot with the same document that build
		// after it. When one of them built first (a new Policy has no
		// Previous, so it compiled the document again), this Policy takes
		// that Schema too, so the snapshot holds one per document.
		if env.Shared == nil {
			return prev, nil
		}
		v, err := env.Shared.Get(sharedKey{p.sum}, func() (any, error) { return prev.schema, nil })
		if err != nil {
			return nil, err
		}
		if s, _ := v.(*Schema); s != nil && s != prev.schema && s.sum == p.sum {
			return newFilter(s, status, limits), nil
		}
		return prev, nil
	}
	var held *Schema
	if prev != nil && prev.schema.sum == p.sum {
		// Same document under new limits.
		held = prev.schema
	}
	schema, err := share(ctx, env.Shared, p, held)
	if err != nil {
		return nil, err
	}
	return newFilter(schema, status, limits), nil
}

// Load returns the Schema of the document raw for a Factory whose Policy holds
// schemas of its own, as an ai.mcp Policy does: the one held returns for the
// document's Sum, those of the previous snapshot's Filter, else the one that a
// Policy of this snapshot has put into shared, else a new one. The snapshot
// holds one per document either way. A document that does not compile is a
// *CompileError with RZ-CFG-005; held and shared may be nil.
func Load(ctx context.Context, shared filter.Shared, raw json.RawMessage, held func(sum [32]byte) *Schema) (*Schema, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, issues := prepare(raw)
	if len(issues) > 0 {
		return nil, errcode.Wrap(CodeConfig, &CompileError{Issues: issues})
	}
	var s *Schema
	if held != nil {
		s = held(p.sum)
	}
	return share(ctx, shared, p, s)
}

// share returns the Schema of p that the snapshot's shared table holds, putting
// held there when it is not nil and holds none yet, for the other Policies of
// the snapshot with the same document, else a new one. An error of a compile
// carries RZ-CFG-005; any other, such as a canceled snapshot compile, is not a
// finding about the schema.
func share(ctx context.Context, shared filter.Shared, p *prepared, held *Schema) (*Schema, error) {
	build := func() (any, error) { return compileShared(ctx, p) }
	if held != nil {
		build = func() (any, error) { return held, nil }
	}
	var v any
	var err error
	if shared != nil {
		v, err = shared.Get(sharedKey{p.sum}, build)
	} else {
		v, err = build()
	}
	if err != nil {
		return nil, err
	}
	schema, _ := v.(*Schema)
	if schema == nil || schema.sum != p.sum {
		return nil, fmt.Errorf("validation.json-schema: shared schema has type %T", v)
	}
	return schema, nil
}

// compileShared compiles a prepared document, wrapping failures with
// RZ-CFG-005; an ended ctx stops it between stages with its error.
func compileShared(ctx context.Context, p *prepared) (*Schema, error) {
	s, issues, err := compilePrepared(p, refusingLoader{}, ctx.Err)
	if err != nil {
		return nil, err
	}
	if len(issues) > 0 {
		return nil, errcode.Wrap(CodeConfig, &CompileError{Issues: issues})
	}
	return s, nil
}

// defaultMaxRequestBodyBytes is the limits.maxRequestBodyBytes a Gateway
// gets when it sets none (10 MiB, the configuration default), used when the
// snapshot leaves BuildEnv.Limits unset.
const defaultMaxRequestBodyBytes = 10 << 20

// WorkingSetFactor bounds the memory validation may hold (package
// documentation "Working set"): besides the decoded values, the decision
// pass may hold at most WorkingSetFactor times limits.maxRequestBodyBytes,
// or MinScaledLimit when that is larger, or the body is oversized, and the
// location pass runs only when it fits the same bound.
const WorkingSetFactor = 2 * filter.DecodedLimitFactor

// ReservationFactor bounds what Handle reserves for one body while it is
// validated: the decoded values, at the size that they take
// (internal/jsonval "Memory"; roundedItems says what is left out), and the
// working set of the pass that runs, together at most ReservationFactor
// times limits.maxRequestBodyBytes (or MinScaledLimit, the larger), so that
// with the raw body the request side holds at most ReservationFactor+1
// times the raw limit (130 MiB at the 10 MiB default), and 1.5 MiB more
// below MinScaledLimit. A body whose reservation would exceed it is
// oversized before the pass is reserved; a failing body whose location pass
// would exceed it is refused with DetailMismatch alone. Until its values
// are decoded, a body is held to the decoded limit alone, with which they
// take at most 17 times the raw limit.
const ReservationFactor = 12

// bodyLimits are the limits a Filter applies to one request body, all
// derived from limits.maxRequestBodyBytes.
type bodyLimits struct {
	// decoded bounds the decoded values at the decoder's charge (bytes),
	// workingSet what either pass may hold besides them (bytes), reserve
	// what both hold together (bytes), work the work of validation (work
	// units). A Filter built outside Factory.Build leaves them zero: no
	// bound.
	decoded, workingSet, reserve, work int64
}

// MinScaledLimit is the smallest limits.maxRequestBodyBytes the
// working-set, reservation and work limits scale from (proposed): below
// it they are those of MinScaledLimit, 1 MiB, 1.5 MiB and 2^25 work
// units. What validating any body holds and takes has parts that do not
// grow with the body: the decision pass's wrapper, a call-stack chain per
// value along the path, a regexp matcher of the largest program that may
// match a string, the evaluations at the root; scaled from a limit of a
// few KiB they exceeded it, so a valid body of a few bytes was refused
// with 413 ({} under true at 1 and 2 KiB, a 616-byte order composed four
// levels deep at 16 KiB). The decoded limit still scales from the raw
// limit.
const MinScaledLimit = 128 << 10

// limitsOf returns the limits for a raw body limit: filter.DecodedLimitFactor
// times it for the decoded values, and from it or MinScaledLimit, the larger,
// WorkingSetFactor times for the working set, ReservationFactor times for the
// reservation and WorkPerByte times for the work. An unset limit is the
// configuration default, so a snapshot that forgets Limits never decodes
// without a budget; a limit too large to multiply gets the largest bounds.
func limitsOf(rawLimit int64) bodyLimits {
	scaled := rawLimit
	if scaled > 0 {
		scaled = max(scaled, MinScaledLimit)
	}
	return bodyLimits{
		decoded: decodedLimit(rawLimit), workingSet: scaledLimit(scaled, WorkingSetFactor),
		reserve: scaledLimit(scaled, ReservationFactor), work: workLimit(scaled),
	}
}

// refusal returns the error that refuses a scanned body under the limits
// before the library runs, or nil: a value as deep as the schema's nesting
// limit where the states do not bound it, a decision pass whose working
// set is over its limit, or work over the work limit (each
// filter.ErrTooLarge).
func (l bodyLimits) refusal(scan *bodyScan) error {
	switch {
	case scan.deep:
		return errNestingTooDeep
	case l.workingSet > 0 && scan.decideMemory() > l.workingSet:
		return errWorkingSetTooLarge
	case scan.workOver():
		return errWorkTooLarge
	}
	return nil
}

// decodedLimit returns the decode cost budget for a raw body limit:
// filter.DecodedLimitFactor times the limit.
func decodedLimit(rawLimit int64) int64 {
	return scaledLimit(rawLimit, filter.DecodedLimitFactor)
}

// scaledLimit returns factor times the raw body limit, the configuration
// default when unset, or the largest multiple that fits.
func scaledLimit(rawLimit, factor int64) int64 {
	if rawLimit <= 0 {
		rawLimit = defaultMaxRequestBodyBytes
	}
	return min(rawLimit, math.MaxInt64/factor) * factor
}

// Filter is a compiled validation.json-schema Policy. It is immutable
// apart from its decoder pool and safe for concurrent Handle calls.
type Filter struct {
	schema *Schema
	status int
	limits bodyLimits
	// decoders pools strict decoders; a Decoder drops oversized scratch
	// after each call, so the pool never pins a large body.
	decoders *sync.Pool
}

var _ filter.Filter = (*Filter)(nil)

func newFilter(s *Schema, status int, limits bodyLimits) *Filter {
	opts := jsonval.Options{MapObjects: true, MaxCost: limits.decoded}
	return &Filter{
		schema:   s,
		status:   status,
		limits:   limits,
		decoders: &sync.Pool{New: func() any { return jsonval.NewDecoder(opts) }},
	}
}

// Schema returns the compiled schema.
func (f *Filter) Schema() *Schema { return f.schema }

// Handle validates the client request body in onRequestBody and continues
// in every other Phase. A refused body is Respond with 400 RZ-RT-009. A
// decoded body that is oversized, whose validation may hold more than its
// working-set limit or take more than its work limit, whose reservation
// would exceed its reservation limit, or that nests as deep as the schema's
// nesting limit where the states do not bound it, is CannotDecide with
// filter.ErrTooLarge, and one whose decoded values or whose validation the
// budget has no room for with filter.ErrBudget, both of which the executor
// answers under either failureMode. A body the message cannot supply, a
// request whose context ends before validation, or an internal validator
// error, is CannotDecide with the class default.
//
// Everything that Handle builds is reserved before it is built: the decoded
// values while they are decoded, which stay reserved until validation ends,
// their last use, and the working set of each pass before it runs.
// Validation runs in two passes (package documentation "Working set"): the
// decision pass, then, for a body that fails, the location pass that names
// the failing keyword, when its working set fits the same limits, its work
// the work limit with the first pass's, and the budget its reservation; a
// failing body that does not get one is refused with DetailMismatch alone.
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != phase.OnRequestBody {
		return filter.Next()
	}
	msg := x.Message()
	if msg == nil {
		return filter.Undecided("", errNoMessage)
	}
	h := msg.Header()
	if !jsonContentType(h["Content-Type"]) {
		return f.reject(DetailContentType)
	}
	if httpfield.NamesCoding(h["Content-Encoding"]) {
		return f.reject(DetailCoding)
	}
	body, err := msg.Body(ctx)
	if err != nil {
		return filter.Undecided("", fmt.Errorf("validation.json-schema: request body: %w", err))
	}
	if len(body) == 0 {
		return f.reject(DetailEmpty)
	}
	v, held, err := f.decode(body, x)
	switch {
	case errors.Is(err, jsonval.ErrTooLarge):
		return filter.Undecided("", errDecodedTooLarge)
	case errors.Is(err, filter.ErrBudget):
		return filter.Undecided("", err)
	case err != nil:
		return f.reject(DetailInvalid)
	}
	defer x.Release(held)
	scan := bodyScan{ws: &f.schema.work, numbers: f.schema.numbers, workLimit: f.limits.work}
	if f.limits.work <= 0 {
		scan.workLimit = maxWorkLimit
	}
	scan.scan(v)
	if scan.bad {
		return f.reject(DetailNumber)
	}
	if err := f.limits.refusal(&scan); err != nil {
		return filter.Undecided("", err)
	}
	// The decision pass's working set (package documentation) is reserved
	// beside the decoded values, within the reservation limit. The work is
	// bounded, never reserved.
	decoded, working := held-scan.rounded, scan.decideMemory()
	if f.limits.reserve > 0 && addCap(decoded, working) > f.limits.reserve {
		return filter.Undecided("", errReservationTooLarge)
	}
	// The library takes no context: a request that has ended is not
	// validated.
	if err := ctx.Err(); err != nil {
		return filter.Undecided("", err)
	}
	if err := reserve(x, working); err != nil {
		return filter.Undecided("", err)
	}
	defer x.Release(working)
	if f.schema.valid(v) {
		return filter.Next()
	}
	return f.locate(ctx, x, v, &scan, decoded)
}

// locate runs the location pass for v, a body the decision pass refused,
// and returns the refusal: with the failing keyword when the pass fits its
// limits (scan holds the body's bounds, decoded what the reservation limit
// counts of its decoded values), DetailMismatch alone otherwise; an internal
// validator error is cannot decide.
func (f *Filter) locate(ctx context.Context, x filter.Exchange, v any, scan *bodyScan, decoded int64) filter.Result {
	switch {
	case f.limits.workingSet > 0 && scan.locateMemory() > f.limits.workingSet,
		f.limits.reserve > 0 && addCap(decoded, scan.locateMemory()) > f.limits.reserve,
		scan.locateOver(), ctx.Err() != nil:
		return f.reject(DetailMismatch)
	}
	if extra := scan.locateMemory() - scan.decideMemory(); extra > 0 {
		if err := x.Reserve(extra); err != nil {
			return f.reject(DetailMismatch)
		}
		defer x.Release(extra)
	}
	// Should the passes disagree, which only the library could make them
	// do, validate reports the document root ("") and the decision stands.
	loc, _, err := f.schema.validate(v, func() bool { return ctx.Err() != nil })
	if err != nil {
		return filter.Undecided("", err)
	}
	return f.reject(mismatchDetail(loc))
}

// decode decodes body strictly with a pooled decoder, into memory that it
// reserves from b before it takes it: held bytes stay reserved for v, and
// after an error none. An error that is not about the body matches
// filter.ErrBudget.
func (f *Filter) decode(body []byte, b Budget) (v any, held int64, err error) {
	d, _ := f.decoders.Get().(*jsonval.Decoder)
	if d == nil {
		d = jsonval.NewDecoder(jsonval.Options{MapObjects: true, MaxCost: f.limits.decoded})
	}
	v, _, held, err = d.DecodeWithin(body, b)
	f.decoders.Put(d)
	if err != nil {
		if _, ok := errors.AsType[*jsonval.Error](err); !ok {
			err = refused(err)
		}
	}
	return v, held, err
}

// reject returns 400 RZ-RT-009 with detail.
func (f *Filter) reject(detail string) filter.Result {
	return filter.Reply(&filter.Response{Status: f.status, Code: CodeRejected, Detail: detail})
}

// jsonContentType checks the Content-Type field lines for JSON
// (jsonval.IsJSONContent), with parameters that are all charset=utf-8 (name and
// value case-insensitive, the value optionally quoted); empty parameters are
// allowed as RFC 9110 allows them.
func jsonContentType(lines []string) bool {
	if !jsonval.IsJSONContent(lines) {
		return false
	}
	_, params, found := strings.Cut(lines[0], ";")
	for found {
		var p string
		p, params, found = strings.Cut(params, ";")
		if p = strings.Trim(p, " \t"); p != "" && !charsetUTF8(p) {
			return false
		}
	}
	return true
}

// charsetUTF8 reports whether the parameter p is charset=utf-8.
func charsetUTF8(p string) bool {
	name, value, ok := strings.Cut(p, "=")
	if !ok || !strings.EqualFold(name, "charset") {
		return false
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	return strings.EqualFold(value, "utf-8")
}
