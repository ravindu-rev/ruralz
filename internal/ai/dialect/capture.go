// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import "bytes"

// What a span shows of a request and of an answer
// (docs/architecture/10-observability.md "Content capture") is made of the parts
// of a Content. This file is what a recorder has to know of them beside, since
// only this package knows the types of every API.

// modality is what media show or play.
type modality uint8

const (
	modalityNone modality = iota
	modalityImage
	modalityAudio
	modalityVideo
	modalityDocument
)

// String returns the modality in the word of the gen_ai conventions, and "" for
// modalityNone.
func (m modality) String() string {
	switch m {
	case modalityImage:
		return "image"
	case modalityAudio:
		return "audio"
	case modalityVideo:
		return "video"
	case modalityDocument:
		return "document"
	default:
		return ""
	}
}

// modalityOf returns the modality of a media type such as image/png: anything
// but an image, a sound or a video is a document.
func modalityOf(mediaType []byte) modality {
	kind, _, _ := bytes.Cut(mediaType, []byte("/"))
	switch pickFold("image audio video", kind) {
	case "image":
		return modalityImage
	case "audio":
		return modalityAudio
	case "video":
		return modalityVideo
	default:
		if len(mediaType) == 0 {
			return modalityNone
		}
		return modalityDocument
	}
}

// Modality returns what a part of KindMedia is: image, audio, video or document,
// by the type that its API gives it or, where that says nothing of it, by the
// media type beside the data. It is "" for a part of another kind and for media
// that nothing tells of.
func (p *Part) Modality() string {
	if p.Kind != KindMedia {
		return ""
	}
	switch p.Type {
	case "image", "image_url", "input_image", "images", "image_generation_call":
		return modalityImage.String()
	case "audio", "input_audio":
		return modalityAudio.String()
	case "video":
		return modalityVideo.String()
	case "document", "document_url", "file", "input_file", "web_fetch_tool_result":
		return modalityDocument.String()
	default:
		return p.modality.String()
	}
}

// clientCalls are the types of the calls of tools that the client runs, and of
// the pieces that only such a call arrives in. The pieces of a call that a
// Messages stream gives are of one type whoever runs the tool, so there the part
// that starts the call tells.
const clientCalls = "function function_call custom tool_use functionCall toolUse custom_tool_call computer_call " +
	"local_shell_call apply_patch_call function_call_arguments custom_tool_call_input " + messagesCallPiece

// messagesCallPiece is the type of a piece of the arguments of any call in a
// Messages stream.
const messagesCallPiece = "input_json_delta"

// ServerTool reports the call of a tool that the provider runs or calls itself,
// also where the client has to approve it first, or what such a tool answered.
// The client runs any other tool that a part is about.
func (p *Part) ServerTool() bool {
	switch p.Kind {
	case KindToolCall:
		return !has(clientCalls, p.Type)
	case KindToolResult:
		// An answer holds the result of no tool of the client.
		return p.Role == RoleAssistant
	default:
		return false
	}
}

// Head returns the start of raw, the text between the quotes of a JSON string:
// all of it where that is at most n bytes long, and otherwise as much as fits in
// them without a part of an escape sequence, a surrogate pair or a character at
// its end.
func Head(raw []byte, n int) []byte {
	if len(raw) <= n {
		return raw
	}
	return raw[:cutRaw(raw, max(n, 0))]
}

// Limit sets the AnswerOptions.MaxCost of the reads that follow, for a caller
// that reserves the memory of each by the length of its frame.
func (r *Reader) Limit(maxCost int64) { r.maxCost = maxCost }

const (
	// readerBytes is what a Reader takes with nothing in it.
	readerBytes = 4 << 10
	// entryBytes and endedBytes are what a Reader keeps at the most for each part
	// that is open and for each item that ended ahead of others: the room of the
	// maps that they are in.
	entryBytes = 400
	endedBytes = 48
)

// Kept returns a bound of the memory that r has in use between two frames, in
// bytes, beside that of its AnswerOptions: a few KiB for most streams, and less
// than 1 MiB for any.
func (r *Reader) Kept() int64 {
	return readerBytes + r.index.Kept() + 8*int64(cap(r.known)) +
		int64(r.entries)*entryBytes + int64(len(r.ended.ahead))*endedBytes
}
