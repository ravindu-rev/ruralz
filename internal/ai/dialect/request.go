// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Classes of input the built-in detectors of ai.guardrail cannot read, as
// its config.allow names them
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
const (
	ClassInlineMedia = string(v1alpha1.GuardrailInputInlineMedia)
	ClassByReference = string(v1alpha1.GuardrailInputByReference)
	ClassServerTools = string(v1alpha1.GuardrailInputServerTools)
)

// Request is one decoded request of an ai Upstream.
type Request struct {
	Endpoint
	// Facade reports a request in the format of the OpenAI-compatible
	// façade, which Call translates for the dialect of an Attempt. Its Dialect
	// is openai.
	Facade bool
	// Model is the model the client names, which is the name of an AIModel.
	// It is empty for OpModels.
	Model string
	// Stream reports that the client asks for a stream, in the path or in
	// the body.
	Stream bool
	// IncludeUsage reports that the client of a Chat Completions stream
	// asked for its usage chunk. The Node hides the chunk from any other.
	IncludeUsage bool
	// OutputCap is the client's cap on output tokens, the smallest one where
	// it sent several, or nil when it sent none.
	OutputCap *int64
	// ExtendedCache reports that the request asks for the longer lifetime of
	// the Prompt Cache in a way the answer does not repeat, so its cache
	// writes count at that lifetime.
	ExtendedCache bool
	// PromptCacheKey is the client's own prompt_cache_key, and HasCacheKey
	// whether it sent one.
	PromptCacheKey string
	HasCacheKey    bool
	// Tools are the tools the request offers the model.
	Tools []Tool
	// StoredIDs are the IDs of stored provider state the request names.
	StoredIDs []StoredID
	// Items are the input items of a Responses request to the façade that have an ID
	// and are no stored state.
	Items []Item
	// InferenceGeo is the value with which the request chooses where the provider runs
	// the model, or empty.
	InferenceGeo Span
	// CacheMarkers is the number of explicit Prompt Cache markers.
	CacheMarkers int
	Content

	// query is that of the client, which goes to the provider as it came, and alt the
	// value of its alt.
	query, alt string
	// guardrail is the one of Bedrock that the header names, which has to run.
	guardrail Guardrail

	cost     int64
	top      list
	model    Span
	cap      place
	capNames []capField
	usage    place
	cacheKey place
	markers  []slot
	// foreign are the members and the input items that the façade takes and that
	// openai does not define, and foreignMarkers the number of markers among them.
	foreign        []slot
	foreignMarkers int
	betas          []beta
	betaSlot       slot
	// size is that of the form of a request to the façade.
	size formSize
}

// capField is one member of the body that caps the output.
type capField struct {
	slot
	name, value Span
}

// beta is one value of the anthropic_beta of a body for Bedrock, whose place is
// value.
type beta struct {
	slot
	value Span
}

// Tool is one tool a request offers.
type Tool struct {
	// Name is the name of a function tool, and the type of a server tool as
	// the API names it, such as web_search_20260209 or googleSearch.
	Name string
	// Server marks a tool that the provider runs, or that the API did not
	// have when this release was built. The client runs any other.
	Server bool
	// Value is its place in the body.
	Value Span
}

// StoredID is one ID of state a provider holds in its account.
type StoredID struct {
	// ID is the ID as the client sent it.
	ID string
	// Value is its place in the body. Content.Field names the field, for
	// the one ID that a refusal is about.
	Value Span
	// Returned reports a field that takes IDs the Node has returned, and
	// tagged, in an answer. IDs in any other field say nothing about who may
	// use them, so a Route that keeps callers apart refuses them
	// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
	Returned bool
}

// Cost returns the memory that the decoded request holds beside its body, in
// bytes, for the caller to charge to limits.maxBufferedBytes as long as it
// keeps the request.
func (r *Request) Cost() int64 { return r.cost }

// CallCost returns a bound of the memory that a Call takes beside the body and
// the Echo that it writes, in bytes, copies that are gone before it returns
// included: with these two it is all that a Call takes, and once that has returned,
// what they take is all that is left. It is known as soon as the request is,
// whatever the dialect of the provider, so a caller reserves it from
// limits.maxBufferedBytes before every Call, and has Attempt.Memory reserve the
// other two. The header fields of a Call and the strings of its Attempt are the
// caller's own and do not count.
//
// An edit of the client's own body takes 100 bytes or so for each stored ID,
// marker and beta in there. A translation takes no copy of any text, however
// long, but the places of what is in the body: 16 bytes for each value and each
// member name, some 50 more for each message, tool call and tool, and 8 for
// each member name in the longest arguments of a call. That is less than 10
// times the body for one of nothing but digits, and less than a tenth of it for
// one of long texts.
func (r *Request) CallCost() int64 {
	cuts := int64(r.cuts())
	edits := taken((ownEdits+int64(len(r.StoredIDs))+cuts)*editSize) + taken(cuts*slotSize)
	// The ID that the provider knows is no longer than the one with a tag behind it.
	for _, id := range r.StoredIDs {
		edits += taken(int64(id.Value.End - id.Value.Start))
	}
	for i := range r.Items {
		edits += taken(int64(r.Items[i].value.End - r.Items[i].value.Start))
	}
	translation := r.size.cost()
	if r.Facade && r.API == APIResponses {
		translation += echoBase
	}
	return callBase + max(edits, translation)
}

const (
	// callBase is what a Call takes whatever the request is, with the rounding
	// of the body to whole pages.
	callBase = 16 << 10
	// echoBase is the rounding of Call.Echo to whole pages.
	echoBase = 8 << 10
	// ownEdits is the number of edits that the Node makes for itself: of the
	// model, of the cap, which takes two, of include_usage and of
	// prompt_cache_key.
	ownEdits = 5
)

// cuts is the number of places that a Call may take something out of. The ID of an item
// goes out or gets another one.
func (r *Request) cuts() int {
	return len(r.markers) + len(r.foreign) + len(r.capNames) + len(r.betas) + len(r.Items)
}

// ServerTools returns the names of the server tools the request offers.
func (r *Request) ServerTools() []string {
	var names []string
	for _, t := range r.Tools {
		if t.Server {
			names = append(names, t.Name)
		}
	}
	return names
}

// Approximate reports that no usage can say what the request costs in full:
// it offers a server tool whose calls the provider does not report in its
// usage, such as code execution billed by container time
// (docs/architecture/06-ai-llm-gateway.md "Cost tracking and attribution").
func (r *Request) Approximate() bool {
	for _, t := range r.Tools {
		if t.Server && !r.reported(t.Name) {
			return true
		}
	}
	return false
}

// reported says whether the answers of the API report the calls of a server
// tool: web_search of Responses, web_search and web_fetch of Anthropic.
func (r *Request) reported(tool string) bool {
	switch r.API {
	case APIResponses:
		return strings.HasPrefix(tool, string(v1alpha1.AIServerToolWebSearch))
	case APIMessages, APIInvoke:
		return strings.HasPrefix(tool, string(v1alpha1.AIServerToolWebSearch)) ||
			strings.HasPrefix(tool, string(v1alpha1.AIServerToolWebFetch))
	default:
		return false
	}
}

// CapOutput returns C, the output cap of an attempt: the smaller of the
// client's cap and limits.maxOutputTokens, whichever is set where only one
// is, and nil where neither is. A client's larger cap is lowered, never
// refused (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates").
func (r *Request) CapOutput(limit *int64) *int64 {
	switch {
	case r.OutputCap == nil:
		return limit
	case limit == nil || *r.OutputCap <= *limit:
		return r.OutputCap
	default:
		return limit
	}
}

// Attempt is what the model router chose for one call of a provider.
type Attempt struct {
	// Provider is the account to call.
	Provider *v1alpha1.AIProviderSpec
	// Model is the provider's own name of the model.
	Model string
	// OutputCap is C, from Request.CapOutput.
	OutputCap *int64
	// Account is the name of the AIProvider. It says which of Origins are its own, and
	// goes, as a hash, into the reasoning that the façade gives a client of the
	// Responses API, which no other account can read.
	Account string
	// PromptCacheKey is the prompt_cache_key to send, from
	// isolation.CacheKey, and "" to leave the client's own.
	PromptCacheKey string
	// StoredIDs are the IDs of Request.StoredIDs as the provider knows them,
	// in their order, from isolation.Keeper.Resolve; nil leaves them. None is
	// longer than the client's own, which has a tag behind it.
	StoredIDs []string
	// Origins say where each of Request.Items is from, in their order, from
	// isolation.Keeper.Origins; nil leaves the IDs of all of them.
	Origins []Origin
	// DisablePromptCache is cache.prompt.mode: disabled of the AIModel.
	DisablePromptCache bool
	// Guardrail is the guardrail that the header of the request names as the Policies of
	// the attempt have left that, from GuardrailOf; nil leaves the one of the client. It
	// matters to a translation for bedrock alone, whose body has it. Any other provider
	// that runs one reads it from the header.
	Guardrail *Guardrail
	// MaxBody bounds the body that Call writes, in bytes, for a caller that has
	// reserved so much for it. A larger one is a SizeError before any memory is
	// taken for it, and any other takes its own length at once. 0 is no bound.
	// The body of the client itself, which a native request without an edit
	// goes out as, is none that Call writes.
	//
	// What a translation writes is at most 8 times the client's body and 1 KiB,
	// beside a guardrail that the header names, and for the embeddings of gemini
	// 256 bytes and the name of the model beside each of at most 2,048 texts.
	// Nearly every one is smaller than the client's. It bounds Call.Echo by
	// itself, which is at most that long too.
	MaxBody int64
	// MaxEvent is the longest event that a stream may have, in bytes: the
	// limits.maxChunkBytes of the Gateway. The events of Responses repeat the request,
	// so the façade refuses to stream one that leaves no room for anything else in them,
	// before it asks the provider in vain. 0 is no bound.
	MaxEvent int64
	// Memory reserves what the body that Call writes takes, once its length is known
	// and before it is there, and what Call.Echo takes, and nothing for the body of the
	// client itself. nil is for a caller that has reserved MaxBody for each of them.
	Memory Memory
}

// reserve has a.Memory reserve a body of size bytes.
func (a *Attempt) reserve(size int64) error {
	if a.Memory == nil {
		return nil
	}
	if err := a.Memory(jsonval.AllocSize(size, false)); err != nil {
		return &memoryError{err}
	}
	return nil
}

// body returns the body that write writes, as written does it, within MaxBody and with
// memory from Memory.
func (a *Attempt) body(write func(w *writer)) ([]byte, error) {
	var w writer
	size, err := w.measure(a.MaxBody, write)
	if err == nil {
		err = a.reserve(int64(size))
	}
	if err != nil {
		return nil, err
	}
	return w.fill(nil, size, write)
}

// Call is one HTTP request to a provider, without its base URL and its
// credential.
type Call struct {
	Method string
	// Path is the escaped path below the base URL, and Query the raw query.
	Path, Query string
	Header      http.Header
	// InBody are the header fields of the client's API that Body has in the words of
	// another one. What a Policy of the attempt has made of them is in there too, so
	// that none of them goes out beside it.
	InBody []string
	// Body is nil for a request without one. It may be the client's own
	// body, so nothing may change it.
	Body []byte
	// Echo is what the answer to a client of the Responses API repeats of its
	// request, for TranslatorOptions, where the façade has translated that.
	Echo []byte
	// DroppedMarkers is the number of explicit Prompt Cache markers the
	// provider has no use for and that were left out, for
	// ruralz_ai_cache_markers_dropped_total.
	DroppedMarkers int
	// Format says how the provider answers, for a Reader, a Scanner or, on the
	// façade, a Translator.
	Format Format
}

// errStoredIDs reports an Attempt whose StoredIDs or whose Origins are not those of
// the request.
var errStoredIDs = errors.New("dialect: the attempt has another number of IDs than the request")

// Call returns the call that sends the request to the provider of a: of a
// native request the client's own bytes with the edits of
// docs/architecture/06-ai-llm-gateway.md "Native passthrough" and no other
// change, and of one to the façade what asks for the same in the dialect of
// the provider. OpenAI gets the body of the client then, with those edits.
//
// A Refusal says that the provider cannot be asked for this. On the façade, and
// for a provider or a model that Suits refuses, that is so for the one candidate, and
// another may well be. A SizeError says that the body would be larger than a.MaxBody.
// With any error there is no Call, nor a part of one.
func (r *Request) Call(header http.Header, a Attempt) (*Call, error) {
	if err := r.Suits(a.Provider, a.Model); err != nil {
		return nil, err
	}
	if r.Facade && a.Provider.Dialect != r.Dialect {
		return r.translate(header, a)
	}
	c := &Call{
		Method: r.Method(), Path: r.Path(a.Model), Query: r.query,
		Header: r.ProviderHeader(header, a.Provider.AllowedBetas),
		Format: r.Format(),
	}
	if r.Operation == OpModels {
		c.Header.Del("Content-Type")
		return c, nil
	}
	if r.Facade {
		// The Node has read the body as JSON, whatever the client calls it.
		c.Header.Set("Content-Type", "application/json")
	}
	if !a.DisablePromptCache {
		c.DroppedMarkers = r.foreignMarkers
	}
	cuts := r.cuts()
	e := newEditor(r.Body, r.top, ownEdits+len(r.StoredIDs)+cuts, cuts)
	if err := r.edit(e, a); err != nil {
		return nil, err
	}
	var err error
	if c.Body, err = e.bytes(a.MaxBody, a.reserve); err != nil {
		return nil, refuseEdit(err)
	}
	return c, nil
}

// refuseEdit turns edits that a body has no room for into a Refusal. A body
// over its limit is none, nor is one that the Memory has no room for.
func refuseEdit(err error) error {
	if spent(err) {
		return err
	}
	return &Refusal{Reason: "cannot be edited in place", Err: err}
}

// edit makes the edits of a in e.
func (r *Request) edit(e *editor, a Attempt) error {
	if err := r.editModel(e, a.Model); err != nil {
		return err
	}
	if a.OutputCap != nil && r.Operation == OpGenerate {
		r.editCap(e, *a.OutputCap)
	}
	if r.Stream && r.API == APIChat && r.Dialect == v1alpha1.AIDialectOpenAI && !r.IncludeUsage {
		e.set(r.usage, []byte("true"))
	}
	if a.PromptCacheKey != "" && r.cacheKey.name != "" {
		key, err := quoted(a.PromptCacheKey)
		if err != nil {
			return err
		}
		e.set(r.cacheKey, key)
	}
	if a.StoredIDs != nil {
		if len(a.StoredIDs) != len(r.StoredIDs) {
			return errStoredIDs
		}
		for i, id := range a.StoredIDs {
			if err := e.replaceString(r.StoredIDs[i].Value, id); err != nil {
				return err
			}
		}
	}
	if err := r.editItems(e, a); err != nil {
		return err
	}
	if a.DisablePromptCache {
		for _, m := range r.markers {
			e.remove(m)
		}
	}
	for _, s := range r.foreign {
		e.remove(s)
	}
	r.editBetas(e, a.Provider.AllowedBetas)
	return nil
}

// editModel puts the provider's model in the place of the client's, in the
// form the client used.
func (r *Request) editModel(e *editor, model string) error {
	if r.model.End == 0 {
		return nil
	}
	if r.API == APIGemini {
		if _, ok := cutStart(r.inside(r.model), geminiModels); ok {
			model = geminiModels + model
		}
	}
	return e.replaceString(r.model, model)
}

// editCap writes C into the cap field of the API and removes every other
// one. The one the client used is renamed where it is not the API's.
func (r *Request) editCap(e *editor, limit int64) {
	value := strconv.AppendInt(nil, limit, 10)
	rest := r.capNames
	if in := r.cap.object.span; r.cap.value.End == 0 && in.End > 0 && len(rest) > 0 && rest[0].in == in.Start {
		e.replace(rest[0].name, []byte(`"`+r.cap.name+`"`))
		if !r.sameInteger(rest[0].value, limit) {
			e.replace(rest[0].value, value)
		}
		rest = rest[1:]
	} else if !r.sameInteger(r.cap.value, limit) {
		e.set(r.cap, value)
	}
	for _, f := range rest {
		e.remove(f.slot)
	}
}

// sameInteger reports whether the number at s is limit as the Node would
// write it or in another spelling every parser reads as an integer.
func (r *Request) sameInteger(s Span, limit int64) bool {
	return s.End > 0 && string(r.Raw(s)) == string(strconv.AppendInt(nil, limit, 10))
}

// editBetas keeps of the anthropic_beta of a body for Bedrock the values that
// allowed lists, as ProviderHeader does for the header of Anthropic.
func (r *Request) editBetas(e *editor, allowed []string) {
	keep := func(b beta) bool {
		if r.Body[b.value.Start] != '"' {
			return false
		}
		value := r.inside(b.value)
		return len(value) > 0 && slices.ContainsFunc(allowed, func(name string) bool {
			return jsonval.TextIs(value, name)
		})
	}
	if len(r.betas) > 0 && !slices.ContainsFunc(r.betas, keep) {
		e.remove(r.betaSlot)
		return
	}
	for _, b := range r.betas {
		if !keep(b) {
			e.remove(b.slot)
		}
	}
}
