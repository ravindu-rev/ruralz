// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"iter"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// geminiModels is how a Gemini body names a model: as a resource.
const geminiModels = "models/"

// The fields of the Gemini API under their camelCase names
// (https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta,
// https://ai.google.dev/api/generate-content,
// https://ai.google.dev/api/embeddings).
const (
	geminiFields = "model contents systemInstruction tools toolConfig safetySettings generationConfig " +
		"cachedContent serviceTier continuationToken"
	geminiEmbedFields  = "model content taskType title"
	geminiConfigFields = "candidateCount maxOutputTokens responseSchema responseJsonSchema _responseJsonSchema " +
		"responseFormat responseMimeType responseModalities mediaResolution speechConfig thinkingConfig imageConfig"
	geminiContentFields = "parts role"
	geminiPartData      = "text inlineData functionCall functionResponse fileData executableCode " +
		"codeExecutionResult toolCall toolResponse"
	geminiPartFields     = geminiPartData + " thought thoughtSignature partMetadata videoMetadata mediaResolution"
	geminiCallFields     = "id name args partialArgs willContinue"
	geminiPieceFields    = "jsonPath stringValue numberValue boolValue nullValue willContinue"
	geminiResponseFields = "id name response parts scheduling"
	geminiBlobFields     = "mimeType data displayName"
	geminiFileFields     = "mimeType fileUri displayName"
	geminiFormatFields   = "text image audio"
	geminiTypeFields     = "mimeType schema"
	geminiFunctionFields = "name description behavior parameters parametersJsonSchema response responseJsonSchema"
	geminiToolFields     = "functionDeclarations googleSearch googleSearchRetrieval codeExecution " +
		"computerUse urlContext fileSearch mcpServers googleMaps retrieval enterpriseWebSearch"

	// Inside the objects of generationConfig, geminiConfigWords are the
	// settings. What is left there are names of speakers.
	geminiConfigNames = "voiceConfig prebuiltVoiceConfig multiSpeakerVoiceConfig speakerVoiceConfigs speaker " +
		"imageOutputOptions"
	geminiConfigWords = "voiceName languageCode thinkingLevel aspectRatio imageSize mimeType"
)

// geminiState names the fields of server tools that hold IDs of documents
// kept in the account: the stores of File Search, and for Vertex AI those
// of its search and of its RAG engine
// (https://ai.google.dev/gemini-api/docs/file-search,
// https://docs.cloud.google.com/vertex-ai/generative-ai/docs/reference/rest/v1/Tool).
const geminiState = "fileSearchStoreNames file_search_store_names datastore dataStore data_store engine " +
	"ragCorpus rag_corpus ragFileIds rag_file_ids"

// protoFields yields the members of the object at p with their values. The
// API is defined in protobuf, whose JSON parsers take a field under its
// camelCase and under its snake_case name, so either is yielded as the
// camelCase one, and an object that sends both is refused
// (docs/architecture/06-ai-llm-gateway.md "Surface decoder"). known are the
// fields the API documents for the object, at most 64.
func (d *decoder) protoFields(p jsonval.Pos, known string) iter.Seq2[string, jsonval.Pos] {
	return func(yield func(string, jsonval.Pos) bool) {
		var seen uint64
		for k, v := range d.members(p) {
			name, bit := d.protoName(k, known)
			if seen&bit != 0 {
				d.refuse(k, "is sent under both of its names")
			}
			seen |= bit
			if !yield(name, v) {
				return
			}
		}
	}
}

// protoName returns the camelCase name of the field at k and the bit of its
// position in known, and nothing for a field that is not in there. A name that
// differs from a known one in case only is refused.
func (d *decoder) protoName(k jsonval.Pos, known string) (string, uint64) {
	word := d.word(k)
	folds := false
	bit := uint64(1)
	for n := range strings.SplitSeq(known, " ") {
		if protoField(word, n) {
			d.mark(k)
			return n, bit
		}
		folds = folds || spells(word, n, false, true) || spells(word, n, true, true)
		bit <<= 1
	}
	if folds {
		d.refuse(k, "differs from a field of the API in case only")
	}
	return "", 0
}

// protoField reports whether word is n, the camelCase name of a field, or its
// snake_case one.
func protoField(word []byte, n string) bool {
	return spells(word, n, false, false) || spells(word, n, true, false)
}

// protoEach yields the objects of a repeated field. Google's parsers also
// take one object in the place of the array, as examples of its own
// documentation send contents and parts.
func (d *decoder) protoEach(v jsonval.Pos) iter.Seq2[int, jsonval.Pos] {
	return func(yield func(int, jsonval.Pos) bool) {
		switch d.x.Kind(v) {
		case jsonval.KindInvalid, jsonval.KindNull:
		case jsonval.KindObjectStart:
			yield(0, v)
		case jsonval.KindArrayStart:
			for i, e := range d.elements(v) {
				if d.object(e) && !yield(i, e) {
					return
				}
			}
		default:
			d.refuse(v, "is neither an object nor an array")
		}
	}
}

// gemini reads the body of generateContent, streamGenerateContent or
// embedContent.
func (d *decoder) gemini() {
	r := d.r
	if r.Operation == OpEmbed {
		d.geminiEmbedding()
		return
	}
	r.cap = d.field("generationConfig", jsonval.NoPos, "maxOutputTokens")
	for name, v := range d.protoFields(0, geminiFields) {
		switch name {
		case "model":
			d.geminiModel(v)
		case "contents":
			for i, c := range d.protoEach(v) {
				d.message, d.block, d.role = i, 0, RoleUser
				d.geminiContent(c)
				d.sweep(c)
			}
			d.message, d.role = -1, RoleNone
		case "systemInstruction":
			d.role = RoleSystem
			d.geminiContent(v)
			d.sweep(v)
			d.role = RoleNone
		case "tools":
			for _, t := range d.protoEach(v) {
				d.geminiTool(t)
			}
		case "toolConfig":
			// What is left of it are names of functions.
			d.shape(v, "functionCallingConfig allowedFunctionNames retrievalConfig latLng", "mode languageCode")
		case "safetySettings":
			d.shape(v, "", "category threshold method")
		case "serviceTier":
			d.setting(v)
		case "generationConfig":
			r.cap = d.field(d.nameOf(v), v, "maxOutputTokens")
			if d.object(v) {
				d.geminiConfig(v)
			}
		case "cachedContent":
			d.stored(name, v, v, false)
		case "continuationToken":
			// The token holds the state of the model, encrypted; the provider
			// stores nothing
			// (https://ai.google.dev/gemini-api/docs/long-decode).
			d.uninspected(KindReference, name, v)
		default:
		}
	}
}

// geminiEmbedding reads the body of embedContent.
func (d *decoder) geminiEmbedding() {
	for name, v := range d.protoFields(0, geminiEmbedFields) {
		switch name {
		case "model":
			d.geminiModel(v)
		case "taskType":
			d.setting(v)
		case "title":
			d.text(KindText, name, v)
		case "content":
			d.message, d.block, d.role = 0, 0, RoleUser
			d.geminiContent(v)
			d.sweep(v)
			d.message, d.role = -1, RoleNone
		default:
		}
	}
}

// geminiModel reads the model of a body whose path names one too. Two
// models in one request are ambiguous.
func (d *decoder) geminiModel(v jsonval.Pos) {
	if d.draft {
		d.model(v)
		return
	}
	if !d.string(v) {
		return
	}
	name, ok := cutStart(d.inside(v), geminiModels)
	if !ok {
		name = d.inside(v)
	}
	if !jsonval.TextIs(name, d.r.Model) {
		d.refuse(v, "names another model than the path")
		return
	}
	d.mark(v)
	d.r.model = d.span(v)
}

// geminiConfig reads generationConfig.
func (d *decoder) geminiConfig(p jsonval.Pos) {
	for name, v := range d.protoFields(p, geminiConfigFields) {
		switch name {
		case "maxOutputTokens":
			// The cap stays under the name the client gave it.
			d.r.cap.name = d.nameOf(v)
			d.outputCap(p, v-1, v, true, false)
		case "candidateCount":
			d.choices(v)
		case "responseSchema", "responseJsonSchema", "_responseJsonSchema":
			d.schema(name, v)
		case "responseFormat":
			for _, f := range d.protoFields(v, geminiFormatFields) {
				for name, w := range d.protoFields(f, geminiTypeFields) {
					if name == "mimeType" {
						d.setting(w)
					}
				}
			}
			d.schema(name, v)
		case "responseMimeType", "responseModalities", "mediaResolution":
			d.setting(v)
		case "speechConfig", "thinkingConfig", "imageConfig":
			d.shape(v, geminiConfigNames, geminiConfigWords)
		default:
		}
	}
}

// geminiContent reads one Content: the parts of one message.
func (d *decoder) geminiContent(p jsonval.Pos) {
	if !d.object(p) {
		return
	}
	for name, v := range d.protoFields(p, geminiContentFields) {
		if name == "role" && d.string(v) {
			d.geminiRole(v)
		}
	}
	for name, v := range d.protoFields(p, geminiContentFields) {
		if name == "parts" {
			d.geminiParts(v)
		}
	}
}

// geminiParts reads a list of parts.
func (d *decoder) geminiParts(v jsonval.Pos) {
	d.inRow(func() {
		for _, part := range d.protoEach(v) {
			d.geminiPart(part)
		}
	})
}

// geminiRole reads the role of a Content. The system instruction takes any.
func (d *decoder) geminiRole(v jsonval.Pos) {
	var role Role
	switch string(d.word(v)) {
	case "user":
		role = RoleUser
	case "model":
		role = RoleAssistant
	case "function":
		role = RoleTool
	case "system":
		role = RoleSystem
	default:
		return
	}
	d.mark(v)
	if d.role != RoleSystem {
		d.role = role
	}
}

// geminiPart reads one part. A part whose data is in a field that the API
// did not have when this release was built is by reference.
func (d *decoder) geminiPart(p jsonval.Pos) {
	kind := KindText
	if d.x.Kind(d.get(p, "thought")) == jsonval.KindTrue {
		kind = KindReasoning
	}
	data := false
	for name, v := range d.protoFields(p, geminiPartFields) {
		if !d.present(v) {
			continue
		}
		if has(geminiPartData, name) {
			data = true
			d.calling = d.calling && name == "functionCall"
		}
		switch name {
		case "text":
			d.piece(kind, name, v)
		case "inlineData":
			d.geminiBlob(v)
		case "fileData":
			d.geminiFile(v)
		case "functionCall":
			if !d.calling {
				d.caller = Run{Message: d.message, Block: *d.at()}
			}
			d.calling = d.geminiCall(v, d.caller)
		case "functionResponse":
			d.geminiResponse(v)
		case "executableCode", "codeExecutionResult", "toolCall", "toolResponse":
			d.uninspected(KindReference, name, v)
		case "thoughtSignature":
			d.opaque(v)
		case "videoMetadata":
			d.shape(v, "", "startOffset endOffset fps")
		case "mediaResolution":
			d.setting(v)
			d.shape(v, "", "level numTokens")
		default:
		}
	}
	if data {
		return
	}
	for k, v := range d.members(p) {
		if !d.marked(k) && d.present(v) {
			d.mark(k)
			d.uninspected(KindReference, d.label(k), v)
		}
	}
}

// geminiBlob reads inlineData.
func (d *decoder) geminiBlob(p jsonval.Pos) {
	if !d.object(p) {
		return
	}
	first, mediaType := len(d.c.Parts), jsonval.NoPos
	for name, v := range d.protoFields(p, geminiBlobFields) {
		switch name {
		case "data":
			d.uninspected(KindMedia, "inlineData", v)
		case "mimeType":
			d.setting(v)
			mediaType = v
		default:
		}
	}
	for i := range d.c.Parts[first:] {
		d.c.Parts[first+i].modality = modalityOf(d.word(mediaType))
	}
}

// geminiFile reads fileData, a URI the provider fetches or that names a
// file it holds.
func (d *decoder) geminiFile(p jsonval.Pos) {
	if !d.object(p) {
		return
	}
	for name, v := range d.protoFields(p, geminiFileFields) {
		switch name {
		case "fileUri":
			d.uninspected(KindReference, "fileData", v)
			if d.string(v) && !openWeb(d.inside(v)) {
				d.storedID(v, false)
			}
		case "mimeType":
			d.setting(v)
		default:
		}
	}
}

// openWeb reports whether raw, the text of a JSON string, is a URI of http or
// https that anybody may fetch, so that it names neither a file of the Gemini
// API nor an object of the account's storage
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
//
// Google reads the URI with a parser of its own, which may drop a user in front
// of the host, leave out a line break, or map full-width letters and ideographic
// dots to the name of its API. So the host has to be one that every parser reads
// alike, an IP literal or ASCII letters, digits, dots and hyphens, with no user
// and at most a port beside it, and there is no control character in the URI.
func openWeb(raw []byte) bool {
	var buf [urlHead]byte
	n := cutRaw(raw, min(len(raw), len(buf)))
	head := bytes.TrimLeft(jsonval.AppendUnescaped(buf[:0], raw[:n]), " \t\r\n")
	scheme, host, ok := bytes.Cut(head, []byte("://"))
	if !ok || pickFold("http https", scheme) == "" {
		return false
	}
	if end := bytes.IndexAny(host, "/?#"); end >= 0 {
		host = host[:end]
	} else if host = bytes.TrimRight(host, " \t\r\n"); n < len(raw) {
		return false
	}
	if at := bytes.LastIndexByte(host, ':'); at > bytes.LastIndexByte(host, ']') {
		if len(bytes.Trim(host[at+1:], "0123456789")) > 0 {
			return false
		}
		host = host[:at]
	}
	letters := alphanumeric + ".-"
	if ip, ok := bytes.CutPrefix(host, []byte("[")); ok {
		if host, ok = bytes.CutSuffix(ip, []byte("]")); !ok {
			return false
		}
		letters = "0123456789abcdefABCDEF:."
	}
	lower(host)
	return len(host) > 0 && len(bytes.Trim(host, letters)) == 0 &&
		!bytes.Contains(host, []byte("generativelanguage")) && oneLine(raw)
}

// urlHead is how much of a URL is looked at for its host. A name in the DNS has
// at most 253 characters.
const urlHead = 1 << 10

// oneLine reports whether raw, the text of a JSON string, has no control
// character but for space around all of it.
func oneLine(raw []byte) bool {
	begun, broken := false, false
	u := jsonval.Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		for _, c := range piece {
			switch {
			case c == ' ':
			case isSpace(c):
				broken = begun
			case broken, c < ' ', c == 0x7f:
				return false
			default:
				begun = true
			}
		}
	}
	return true
}

// geminiCall reads functionCall, a part of the call that at names. Vertex AI
// streams arguments in pieces, in partialArgs, and takes them back so
// (https://docs.cloud.google.com/vertex-ai/generative-ai/docs/reference/rest/v1/Content).
// The parts that have them say, all but the last one, that the next part goes on
// with the same call, which is what geminiCall returns. Pieces beside whole
// arguments are a call of their own here, so that each is read.
func (d *decoder) geminiCall(p jsonval.Pos, at Run) (more bool) {
	if !d.object(p) {
		return false
	}
	id, name := jsonval.NoPos, jsonval.NoPos
	args, pieces := jsonval.NoPos, jsonval.NoPos
	for field, v := range d.protoFields(p, geminiCallFields) {
		switch {
		case field == "id":
			id = v
		case field == "name":
			name = v
		case !d.present(v):
		case field == "args":
			args = v
		case field == "partialArgs":
			pieces = v
		case field == "willContinue":
			more = d.bool(v)
		}
	}
	if args != jsonval.NoPos || pieces == jsonval.NoPos {
		d.call("functionCall", id, name, args)
	}
	if pieces != jsonval.NoPos {
		d.geminiPieces(id, name, pieces, at)
	}
	return more
}

// partialType is the type of a call, whose arguments may come in pieces.
const partialType = "functionCall"

// geminiPieces reads partialArgs. Each entry has a value, and says with a JSONPath
// where in the arguments of the call it stands. A string may come in many of them,
// which are one text (join).
func (d *decoder) geminiPieces(id, name, v jsonval.Pos, run Run) {
	p := d.add(KindToolCall, partialType, v)
	p.ID, p.Name, p.partial = d.idSpan(id), d.idSpan(name), true
	run.Kind, run.Type = p.Kind, p.Type
	d.callID(id)
	d.scalars(name)
	// said is the path whose place run has.
	said := jsonval.NoPos
	for _, e := range d.protoEach(v) {
		path, text, more := jsonval.NoPos, jsonval.NoPos, false
		for field, w := range d.protoFields(e, geminiPieceFields) {
			switch field {
			case "jsonPath":
				path = w
			case "stringValue":
				text = w
			case "willContinue":
				more = d.bool(w)
			default:
			}
		}
		piece := d.x.Kind(text) == jsonval.KindString && !d.brief
		if piece && !d.x.Same(path, said) {
			run.Place, said = d.placeAt(path), path
		}
		arg := argPiece{run: run, path: -1, loose: run.Place == "", more: more || run.Place == ""}
		for q := range d.all(e) {
			if d.marked(q) {
				continue
			}
			switch {
			case q == text:
				arg.text = len(d.c.Texts)
			case q == path && d.x.Kind(q) == jsonval.KindString && len(d.inside(q)) > 0:
				arg.path = len(d.c.Texts)
			}
			d.scalar(q, FormString)
		}
		if piece {
			d.c.args = push(&d.walker, d.c.args, arg, argPieceSize)
		}
	}
	d.scalars(v)
}

// join finds out which strings of partialArgs in the body are the pieces of one text:
// those of one call whose paths say one place, whatever they say of others that follow.
//
// A piece whose path says no place could belong to any string of its call, and must not
// pass for a text of its own, which nobody would read beside the rest. So it goes on
// with the string that is open, the one that has had a piece last of those that wait
// for more, and without one it is a piece of one text with all others like it. before
// is where a stream stood in front of the body, and has the strings that were open
// there. The ones that are open behind it go to after, unless that is nil.
func (d *decoder) join(before, after *flow) {
	args := d.c.args
	if len(args) == 0 {
		if after != nil && !after.more {
			after.open = nil
		}
		return
	}
	// A map with room for a quarter more than all of them has no table that is full
	// before the others, and does not grow. It takes less than what is counted.
	size := taken(3*int64(len(args))*argPieceSize) + taken(8*int64(len(args)))
	if d.charge(size); d.err != nil {
		return
	}
	d.scratch += size
	// last is the last piece of each string so far, and waiting are the pieces of the
	// call at hand that promise more. One with a piece behind it does not count.
	last, waiting := make(map[Run]int, len(args)+len(args)/4), make([]int, 0, len(args))
	var open []string
	for i := range args {
		p := &args[i]
		if i == 0 || !p.run.sameCall(&args[i-1].run) {
			if waiting, open = waiting[:0], nil; p.run.Message == before.message && p.run.Block == before.block {
				open = before.open
			}
		}
		if p.loose {
			for len(waiting) > 0 && args[waiting[len(waiting)-1]].next > 0 {
				waiting = waiting[:len(waiting)-1]
			}
			if n := len(waiting); n > 0 {
				p.run = args[waiting[n-1]].run
			} else {
				open = p.run.still(open, last)
			}
		}
		if at, ok := last[p.run]; ok {
			args[at].next, p.later = i, true
			p.again = p.path >= 0 && args[at].path >= 0 &&
				bytes.Equal(d.c.Raw(d.c.Texts[p.path].Span), d.c.Raw(d.c.Texts[args[at].path].Span))
		}
		if last[p.run] = i; p.more {
			waiting = append(waiting, i)
		}
	}
	if after == nil {
		return
	}
	// What was open there still is in the call that goes on, but for the strings with a
	// piece here.
	open, after.open = after.open, nil
	if !after.more {
		return
	}
	run := Run{Message: after.message, Block: after.block, Kind: KindToolCall, Type: partialType}
	for _, run.Place = range open {
		if _, had := last[run]; !had {
			after.open = push(&d.walker, after.open, run.Place, stringSize)
		}
	}
	for i := range args {
		if p := &args[i]; p.more && p.next == 0 && p.run.sameCall(&run) {
			after.open = push(&d.walker, after.open, p.run.Place, stringSize)
		}
	}
}

// sameCall reports whether two strings of partialArgs belong to one call.
func (r *Run) sameCall(o *Run) bool { return r.Message == o.Message && r.Block == o.Block }

// still makes r, a string without a Place, the last one of open which has no piece in
// last, and returns open up to there: a string that has one is either among the pieces
// that wait there, or it is not open any more.
func (r *Run) still(open []string, last map[Run]int) []string {
	for ; len(open) > 0; open = open[:len(open)-1] {
		r.Place = open[len(open)-1]
		if _, had := last[*r]; !had {
			return open
		}
	}
	r.Place = ""
	return nil
}

// geminiResponse reads functionResponse.
func (d *decoder) geminiResponse(p jsonval.Pos) {
	if !d.object(p) {
		return
	}
	id, tool := jsonval.NoPos, jsonval.NoPos
	first := len(d.c.Parts)
	for name, v := range d.protoFields(p, geminiResponseFields) {
		switch name {
		case "id":
			id = v
		case "name":
			tool = v
		case "response":
			d.value(KindToolResult, "functionResponse", v)
		case "parts":
			d.geminiParts(v)
		case "scheduling":
			d.setting(v)
		default:
		}
	}
	d.result("functionResponse", first, id, tool)
}

// geminiTool reads one Tool, which may hold function declarations and
// several tools of Google side by side.
func (d *decoder) geminiTool(p jsonval.Pos) {
	for name, v := range d.protoFields(p, geminiToolFields) {
		switch {
		case name == "functionDeclarations":
			for _, f := range d.protoEach(v) {
				for name, w := range d.protoFields(f, geminiFunctionFields) {
					if name == "behavior" {
						d.setting(w)
					}
				}
				d.function(f, d.get(f, "name"))
			}
		case d.present(v):
			if name == "" {
				name = d.label(v - 1)
			}
			d.mark(v - 1)
			d.state(v, jsonval.NoPos, "", geminiState)
			d.serverTool(v, name)
		}
	}
}
