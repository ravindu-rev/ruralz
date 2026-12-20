// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !wasm

package pdk

// Outside WebAssembly there is no host: every Host Function answers
// ERR_ABSENT, so the package builds and its pure helpers test on any
// platform.

const noHost int32 = -1

func hostLog(_ int32, _, _ uint32) int32 { return noHost }

func hostClockNow(_ uint32) int32 { return noHost }

func hostRandomBytes(_, _ uint32) int32 { return noHost }

func hostRequestInfo(_ int32, _, _ uint32) int32 { return noHost }

func hostRequestHeaderGet(_, _, _, _ uint32) int32 { return noHost }

func hostRequestHeadersList(_, _ uint32) int32 { return noHost }

func hostRequestHeaderSet(_, _, _, _ uint32) int32 { return noHost }

func hostRequestHeaderRemove(_, _ uint32) int32 { return noHost }

func hostRequestBodyRead(_ int64, _, _ uint32) int32 { return noHost }

func hostRequestBodyReplace(_, _ uint32) int32 { return noHost }

func hostConsumerInfo(_ int32, _, _ uint32) int32 { return noHost }

func hostResponseHeaderGet(_, _, _, _ uint32) int32 { return noHost }

func hostResponseHeaderSet(_, _, _, _ uint32) int32 { return noHost }

func hostResponseBodyRead(_ int64, _, _ uint32) int32 { return noHost }

func hostResponseBodyReplace(_, _ uint32) int32 { return noHost }

func hostResponseSend(_ int32, _, _ uint32) int32 { return noHost }

func hostChunkRead(_, _, _ uint32) int32 { return noHost }

func hostChunkReplace(_, _ uint32) int32 { return noHost }

func hostContextGet(_, _, _, _ uint32) int32 { return noHost }

func hostContextSet(_, _, _, _ uint32) int32 { return noHost }

func hostStateGet(_, _, _, _ uint32) int32 { return noHost }

func hostStateIncr(_, _ uint32, _, _ int64, _ uint32) int32 { return noHost }

func hostMetricAdd(_, _ uint32, _ int64) int32 { return noHost }

func hostCryptoDigest(_ int32, _, _, _, _ uint32) int32 { return noHost }

func hostCryptoHMAC(_ int32, _, _, _, _, _, _ uint32) int32 { return noHost }

func hostCryptoKeySign(_ int32, _, _, _, _ uint32) int32 { return noHost }

func hostCryptoKeyVerify(_ int32, _, _, _, _ uint32) int32 { return noHost }

func hostCryptoKeyHMAC(_ int32, _, _, _, _ uint32) int32 { return noHost }
