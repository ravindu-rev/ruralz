// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build wasm

package pdk

// The Host Functions of the ruralz.plugin.v1 import module
// (docs/architecture/05-wasm-plugin-system.md "Host Function table"). A
// guest imports only those it calls: the compiler drops the others, so the
// Capabilities the host derives from the imports are the ones its code
// uses.

//go:wasmimport ruralz.plugin.v1 log
func hostLog(level int32, p, l uint32) int32

//go:wasmimport ruralz.plugin.v1 clock_now
func hostClockNow(out uint32) int32

//go:wasmimport ruralz.plugin.v1 random_bytes
func hostRandomBytes(o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 request_info
func hostRequestInfo(field int32, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 request_header_get
func hostRequestHeaderGet(np, nl, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 request_headers_list
func hostRequestHeadersList(o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 request_header_set
func hostRequestHeaderSet(np, nl, vp, vl uint32) int32

//go:wasmimport ruralz.plugin.v1 request_header_remove
func hostRequestHeaderRemove(np, nl uint32) int32

//go:wasmimport ruralz.plugin.v1 request_body_read
func hostRequestBodyRead(offset int64, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 request_body_replace
func hostRequestBodyReplace(p, l uint32) int32

//go:wasmimport ruralz.plugin.v1 consumer_info
func hostConsumerInfo(field int32, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 response_header_get
func hostResponseHeaderGet(np, nl, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 response_header_set
func hostResponseHeaderSet(np, nl, vp, vl uint32) int32

//go:wasmimport ruralz.plugin.v1 response_body_read
func hostResponseBodyRead(offset int64, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 response_body_replace
func hostResponseBodyReplace(p, l uint32) int32

//go:wasmimport ruralz.plugin.v1 response_send
func hostResponseSend(status int32, p, l uint32) int32

//go:wasmimport ruralz.plugin.v1 chunk_read
func hostChunkRead(o, c, out uint32) int32

//go:wasmimport ruralz.plugin.v1 chunk_replace
func hostChunkReplace(p, l uint32) int32

//go:wasmimport ruralz.plugin.v1 context_get
func hostContextGet(kp, kl, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 context_set
func hostContextSet(kp, kl, vp, vl uint32) int32

//go:wasmimport ruralz.plugin.v1 state_get
func hostStateGet(kp, kl, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 state_incr
func hostStateIncr(kp, kl uint32, delta, ttlMillis int64, out uint32) int32

//go:wasmimport ruralz.plugin.v1 metric_add
func hostMetricAdd(np, nl uint32, value int64) int32

//go:wasmimport ruralz.plugin.v1 crypto_digest
func hostCryptoDigest(alg int32, ip, il, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 crypto_hmac
func hostCryptoHMAC(alg int32, kp, kl, ip, il, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 crypto_key_sign
func hostCryptoKeySign(key int32, ip, il, o, c uint32) int32

//go:wasmimport ruralz.plugin.v1 crypto_key_verify
func hostCryptoKeyVerify(key int32, ip, il, sp, sl uint32) int32

//go:wasmimport ruralz.plugin.v1 crypto_key_hmac
func hostCryptoKeyHMAC(key int32, ip, il, o, c uint32) int32
