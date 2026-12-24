// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import (
	"encoding/binary"
	"runtime"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
)

// Log writes one guest log line at level (log.write).
func Log(level abi.Level, msg string) error {
	r := hostLog(int32(level), strPtr(msg), length(msg))
	runtime.KeepAlive(msg)
	return errOf(r)
}

// ClockNow returns the host clock in Unix nanoseconds (clock.read).
func ClockNow() (int64, error) {
	var out [8]byte
	r := hostClockNow(ptr(out[:]))
	if err := errOf(r); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(out[:])), nil //nolint:gosec // G115: the host writes an i64.
}

// RandomBytes fills b from the host random source (random.read).
func RandomBytes(b []byte) error {
	r := hostRandomBytes(ptr(b), length(b))
	runtime.KeepAlive(b)
	return errOf(r)
}

// RequestInfo returns one request metadata field
// (request.metadata.read).
func RequestInfo(field abi.RequestInfoField) (string, error) {
	b, err := readOutput(func(buf []byte) int32 { return hostRequestInfo(int32(field), ptr(buf), length(buf)) })
	return string(b), err
}

// RequestHeader returns the request header name, its values joined by a
// comma and a space; ErrAbsent when the request has none, or when it is a
// credential header and the Plugin lacks credentials.read
// (request.headers.read).
func RequestHeader(name string) (string, error) {
	b, err := readOutput(func(buf []byte) int32 {
		r := hostRequestHeaderGet(strPtr(name), length(name), ptr(buf), length(buf))
		runtime.KeepAlive(name)
		return r
	})
	return string(b), err
}

// RequestHeaders returns every request header field the Plugin may read,
// names lowercased, in name order (request.headers.read).
func RequestHeaders() ([]Header, error) {
	b, err := readOutput(func(buf []byte) int32 { return hostRequestHeadersList(ptr(buf), length(buf)) })
	if err != nil {
		return nil, err
	}
	return decodeHeaders(b)
}

// SetRequestHeader sets a request header (request.headers.write).
func SetRequestHeader(name, value string) error {
	r := hostRequestHeaderSet(strPtr(name), length(name), strPtr(value), length(value))
	runtime.KeepAlive(name)
	runtime.KeepAlive(value)
	return errOf(r)
}

// RemoveRequestHeader removes a request header (request.headers.write).
func RemoveRequestHeader(name string) error {
	r := hostRequestHeaderRemove(strPtr(name), length(name))
	runtime.KeepAlive(name)
	return errOf(r)
}

// ReadRequestBody reads the request body from offset into b and returns
// the bytes read, 0 at the end (request.body.read).
func ReadRequestBody(offset int64, b []byte) (int, error) {
	r := hostRequestBodyRead(offset, ptr(b), length(b))
	runtime.KeepAlive(b)
	if err := errOf(r); err != nil {
		return 0, err
	}
	return int(r), nil
}

// RequestBody reads the whole request body (request.body.read).
func RequestBody() ([]byte, error) {
	var off int64
	return readStream(func(buf []byte) int32 {
		r := hostRequestBodyRead(off, ptr(buf), length(buf))
		if r > 0 {
			off += int64(r)
		}
		return r
	})
}

// ReplaceRequestBody replaces the request body (request.body.write).
func ReplaceRequestBody(b []byte) error {
	r := hostRequestBodyReplace(ptr(b), length(b))
	runtime.KeepAlive(b)
	return errOf(r)
}

// ConsumerInfo returns one field of the matched Consumer; ErrAbsent
// without one (consumer.read).
func ConsumerInfo(field abi.ConsumerInfoField) (string, error) {
	b, err := readOutput(func(buf []byte) int32 { return hostConsumerInfo(int32(field), ptr(buf), length(buf)) })
	return string(b), err
}

// ResponseHeader returns the response header name (response.headers.read).
func ResponseHeader(name string) (string, error) {
	b, err := readOutput(func(buf []byte) int32 {
		r := hostResponseHeaderGet(strPtr(name), length(name), ptr(buf), length(buf))
		runtime.KeepAlive(name)
		return r
	})
	return string(b), err
}

// SetResponseHeader sets a response header (response.headers.write).
func SetResponseHeader(name, value string) error {
	r := hostResponseHeaderSet(strPtr(name), length(name), strPtr(value), length(value))
	runtime.KeepAlive(name)
	runtime.KeepAlive(value)
	return errOf(r)
}

// ReadResponseBody reads the response body from offset into b and
// returns the bytes read, 0 at the end (response.body.read).
func ReadResponseBody(offset int64, b []byte) (int, error) {
	r := hostResponseBodyRead(offset, ptr(b), length(b))
	runtime.KeepAlive(b)
	if err := errOf(r); err != nil {
		return 0, err
	}
	return int(r), nil
}

// ResponseBody reads the whole response body (response.body.read).
func ResponseBody() ([]byte, error) {
	var off int64
	return readStream(func(buf []byte) int32 {
		r := hostResponseBodyRead(off, ptr(buf), length(buf))
		if r > 0 {
			off += int64(r)
		}
		return r
	})
}

// ReplaceResponseBody replaces the response body (response.body.write).
func ReplaceResponseBody(b []byte) error {
	r := hostResponseBodyReplace(ptr(b), length(b))
	runtime.KeepAlive(b)
	return errOf(r)
}

// SendResponse sets the response the Phase answers with when it returns
// Respond: a status from 200 to 599 and its body (response.send).
func SendResponse(status int, body []byte) error {
	r := hostResponseSend(int32(status), ptr(body), length(body)) //nolint:gosec // G115: a status code.
	runtime.KeepAlive(body)
	return errOf(r)
}

// ReadChunk reads the rest of the onChunk call's chunk and its direction
// (stream.read).
func ReadChunk() ([]byte, abi.Direction, error) {
	var dir [4]byte
	b, err := readStream(func(buf []byte) int32 { return hostChunkRead(ptr(buf), length(buf), ptr(dir[:])) })
	return b, abi.Direction(binary.LittleEndian.Uint32(dir[:])), err //nolint:gosec // G115: the host writes 0 or 1.
}

// ReplaceChunk replaces the chunk forwarded (stream.write).
func ReplaceChunk(b []byte) error {
	r := hostChunkReplace(ptr(b), length(b))
	runtime.KeepAlive(b)
	return errOf(r)
}

// ContextGet returns the per-request context value of key; ErrAbsent when
// unset (context.use).
func ContextGet(key string) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostContextGet(strPtr(key), length(key), ptr(buf), length(buf))
		runtime.KeepAlive(key)
		return r
	})
}

// ContextSet sets the per-request context value of key (context.use).
func ContextSet(key string, value []byte) error {
	r := hostContextSet(strPtr(key), length(key), ptr(value), length(value))
	runtime.KeepAlive(key)
	runtime.KeepAlive(value)
	return errOf(r)
}

// StateGet returns the State Store value of key, the decimal text an
// increment left; ErrAbsent when unset (state.read).
func StateGet(key string) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostStateGet(strPtr(key), length(key), ptr(buf), length(buf))
		runtime.KeepAlive(key)
		return r
	})
}

// StateIncr adds delta to the State Store integer of key, giving a key
// without an expiry ttlMillis, and returns the new value (state.write).
func StateIncr(key string, delta, ttlMillis int64) (int64, error) {
	var out [8]byte
	r := hostStateIncr(strPtr(key), length(key), delta, ttlMillis, ptr(out[:]))
	runtime.KeepAlive(key)
	if err := errOf(r); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(out[:])), nil //nolint:gosec // G115: the host writes an i64.
}

// MetricAdd adds value to the guest event counter name (metrics.write).
func MetricAdd(name string, value int64) error {
	r := hostMetricAdd(strPtr(name), length(name), value)
	runtime.KeepAlive(name)
	return errOf(r)
}

// Digest returns the digest of in (crypto.use).
func Digest(alg abi.Alg, in []byte) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostCryptoDigest(int32(alg), ptr(in), length(in), ptr(buf), length(buf))
		runtime.KeepAlive(in)
		return r
	})
}

// HMAC returns the HMAC of in under key (crypto.use).
func HMAC(alg abi.Alg, key, in []byte) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostCryptoHMAC(int32(alg), ptr(key), length(key), ptr(in), length(in), ptr(buf), length(buf))
		runtime.KeepAlive(key)
		runtime.KeepAlive(in)
		return r
	})
}

// Key is the handle of a host-held key rz_configure received in place of
// an x-ruralz-key field: the guest signs, verifies and computes HMACs with
// it while its bytes stay in the host.
type Key int32

// Sign returns the JWS-form signature of in by the key (crypto.use).
func (k Key) Sign(in []byte) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostCryptoKeySign(int32(k), ptr(in), length(in), ptr(buf), length(buf))
		runtime.KeepAlive(in)
		return r
	})
}

// Verify checks a JWS-form signature of in by the key: nil when it is
// valid, ErrInvalid when it is not (crypto.use).
func (k Key) Verify(in, sig []byte) error {
	r := hostCryptoKeyVerify(int32(k), ptr(in), length(in), ptr(sig), length(sig))
	runtime.KeepAlive(in)
	runtime.KeepAlive(sig)
	return errOf(r)
}

// HMAC returns the HMAC of in under the key (crypto.use).
func (k Key) HMAC(in []byte) ([]byte, error) {
	return readOutput(func(buf []byte) int32 {
		r := hostCryptoKeyHMAC(int32(k), ptr(in), length(in), ptr(buf), length(buf))
		runtime.KeepAlive(in)
		return r
	})
}
