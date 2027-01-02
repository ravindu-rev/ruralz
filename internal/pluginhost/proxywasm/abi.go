// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package proxywasm holds what the proxy-wasm adapter of the Plugin host needs
// of the proxy-wasm ABI without a WebAssembly runtime
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter"): its
// versions and numbers, the text of a root ID, the encoding of header maps and
// property values, the data that the instances of a Plugin share on a Node and the
// metrics that a filter defines. internal/pluginhost runs the filters.
package proxywasm

import "strings"

// Version is a version of the proxy-wasm ABI, which a module names by the
// marker that it exports.
type Version uint8

// The versions that the adapter serves.
const (
	Version010 Version = iota + 1
	Version020
	Version021
)

// Versions returns the versions that the adapter serves, the oldest first.
func Versions() []Version { return []Version{Version010, Version020, Version021} }

// String returns the version as the specification writes it, such as 0.2.1.
func (v Version) String() string {
	switch v {
	case Version010:
		return "0.1.0"
	case Version020:
		return "0.2.0"
	case Version021:
		return "0.2.1"
	default:
		return ""
	}
}

// markerPrefix starts the name of every marker export.
const markerPrefix = "proxy_abi_version_"

// Marker returns the export by which a module names the version, such as
// proxy_abi_version_0_2_1.
func (v Version) Marker() string { return markerPrefix + strings.ReplaceAll(v.String(), ".", "_") }

// IsMarker reports whether an export names a version, one that the adapter
// serves or another.
func IsMarker(export string) bool { return strings.HasPrefix(export, markerPrefix) }

// What a host function answers.
const (
	StatusOK                  int32 = 0
	StatusNotFound            int32 = 1
	StatusBadArgument         int32 = 2
	StatusInvalidMemoryAccess int32 = 6
	StatusEmpty               int32 = 7
	StatusCASMismatch         int32 = 8
	StatusInternalFailure     int32 = 10
)

// Log levels.
const (
	LevelTrace uint32 = iota
	LevelDebug
	LevelInfo
	LevelWarn
	LevelError
	LevelCritical
)

// ActionContinue is the result of a callback that lets the message go on. Any
// other one is a pause: the C++ SDK numbers the ways to pause from 1 on.
const ActionContinue int32 = 0

// The header maps.
const (
	MapRequestHeaders uint32 = iota
	MapRequestTrailers
	MapResponseHeaders
	MapResponseTrailers
	MapGRPCCallInitialMetadata
	MapGRPCCallTrailingMetadata
	MapHTTPCallResponseHeaders
	MapHTTPCallResponseTrailers
)

// The buffers.
const (
	BufferRequestBody uint32 = iota
	BufferResponseBody
	BufferDownstreamData
	BufferUpstreamData
	BufferHTTPCallResponseBody
	BufferGRPCCallMessage
	BufferVMConfiguration
	BufferPluginConfiguration
	BufferForeignFunctionArguments
)

// The streams of a context.
const (
	StreamRequest uint32 = iota
	StreamResponse
	StreamDownstream
	StreamUpstream
)
