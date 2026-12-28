// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package keys is the State Store key layout
// (docs/architecture/11-scalability-and-distributed-state.md
// "Distributed state catalog"): the rz:rl:, rz:qt:, rz:tb:, rz:tr:, rz:rc:
// and rz:sc: prefixes with rzplg: reserved for Plugin state, the escaping
// of free-form names, the hash tags that keep one partition in one Redis
// Cluster slot, the CRC16 slot function, the Response Cache generation,
// partition and lease keys with their hash fields and the generation
// token's text, the Semantic Cache's keys, fields and entry names, and the
// entry MAC.
//
// Every builder appends to dst and allocates nothing when dst has the
// capacity; the layout is a compatibility surface (the release document's
// "State Store layout changes"), pinned by golden files under testdata/.
package keys

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Key prefixes. Another prefix needs a "Distributed state catalog" row.
const (
	// PrefixRateLimit holds Rate Limit TATs.
	PrefixRateLimit = "rz:rl:"
	// PrefixQuota holds the counters of Consumer quotas: Quota's, and those
	// of a Token Budget by config.consumerQuota.
	PrefixQuota = "rz:qt:"
	// PrefixBudget holds the counters of a Token Budget's config.limits.
	PrefixBudget = "rz:tb:"
	// PrefixReservation holds the records of Token Budget reservations that
	// wait for their settlement.
	PrefixReservation = "rz:tr:"
	// PrefixCache holds Response Cache generations, partitions and leases.
	PrefixCache = "rz:rc:"
	// PrefixSemantic holds the Semantic Cache: partitions, entries, the
	// ledger of each principal, and the names and the registry of the
	// valkey-search indexes.
	PrefixSemantic = "rz:sc:"
	// PrefixPlugin holds Plugin state, apart from every built-in key (pack
	// section 8.7 rule 7; AppendPlugin).
	PrefixPlugin = "rzplg:"
)

// Prefixes returns every key prefix in catalog order, the reserved one
// last.
func Prefixes() []string {
	return []string{PrefixRateLimit, PrefixQuota, PrefixBudget, PrefixReservation, PrefixCache, PrefixSemantic, PrefixPlugin}
}

// Reserved reports whether key lies in the Plugin namespace (rzplg:),
// which no built-in Filter writes.
func Reserved(key string) bool { return strings.HasPrefix(key, PrefixPlugin) }

// AppendPlugin appends the key of one Plugin guest key
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules", State
// Store): "rzplg:", the Environment name, ":", the decimal byte length of
// the Policy name, ":", the Policy name and the guest key as given.
// Environment and Policy names hold no ":", and the length prefix ends the
// Policy name without a separator the guest key could repeat, so no two
// Policies' or Environments' keys meet, and none meets a built-in rz:
// key. A brace pair in the guest key is a Redis Cluster hash tag, which
// only places the Policy's own keys.
func AppendPlugin(dst []byte, environment, policy, key string) []byte {
	dst = append(dst, PrefixPlugin...)
	dst = append(dst, environment...)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, int64(len(policy)), 10)
	dst = append(dst, ':')
	dst = append(dst, policy...)
	return append(dst, key...)
}

// Response Cache key suffixes and partition hash fields. A variant field
// is its prefix followed by the lowercase hex SHA-256 of the
// Vary-selected values (V). A variant has no generation field: its entry
// records the generation token it was written under, inside the MAC.
const (
	// SuffixGeneration ends the per-URI generation key, which holds the
	// URI's generation token (AppendToken).
	SuffixGeneration = ":gen"
	// SuffixLease ends the per-partition fill and revalidation lease key.
	SuffixLease = ":lease"
	// FieldNames holds the Vary names the partition was stored under.
	FieldNames = "n"
	// FieldOrder holds the variant digests in store order (at most 8).
	FieldOrder = "o"
	// FieldTime prefixes a variant's store time in server milliseconds,
	// less the time the write waited since its response arrived (t:<V>).
	FieldTime = "t:"
	// FieldEntry prefixes a variant's opaque, MAC-tagged entry (e:<V>).
	FieldEntry = "e:"
)

// Lengths of the fixed-size keys and fields, for stack buffers.
const (
	// HexLen is the length of a lowercase hex SHA-256 digest.
	HexLen = 2 * len(statestore.Digest{})
	// ReservationLen is the length of a reservation record's key.
	ReservationLen = len(PrefixReservation) + 2*len(statestore.ReservationID{}) + 1 + 1 + HexLen + 1
	// CacheGenerationLen is the length of a generation key.
	CacheGenerationLen = len(PrefixCache) + 1 + HexLen + 1 + len(SuffixGeneration)
	// CachePartitionLen is the length of a partition hash key.
	CachePartitionLen = len(PrefixCache) + 1 + HexLen + 1 + HexLen + 1
	// CacheLeaseLen is the length of a partition lease key.
	CacheLeaseLen = CachePartitionLen + len(SuffixLease)
	// FieldLen is the length of a variant field name.
	FieldLen = 2 + HexLen
	// TokenLen is the length of a generation token as the generation key
	// holds it: 32 lowercase hex characters.
	TokenLen = 2 * len(statestore.Token{})
)

// upperHex is the digit set of %XX escapes; hexDigits that of digests.
const (
	upperHex  = "0123456789ABCDEF"
	hexDigits = "0123456789abcdef"
)

// AppendHex appends the lowercase hex encoding of d.
func AppendHex(dst []byte, d statestore.Digest) []byte { return hex.AppendEncode(dst, d[:]) }

// unreserved reports whether c stays unescaped in a key: [A-Za-z0-9._-].
func unreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}

// AppendEscaped appends s with every byte outside [A-Za-z0-9._-] written
// as %XX in uppercase hex, so '{', '}' and ':' never appear and distinct
// names give distinct keys. RFC 1123 labels, such as Policy names, are
// unchanged.
func AppendEscaped(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if unreserved(c) {
			dst = append(dst, c)
			continue
		}
		dst = append(dst, '%', upperHex[c>>4], upperHex[c&0x0f])
	}
	return dst
}

// Unescape reverses AppendEscaped; ok is false for text AppendEscaped
// never produces (a reserved byte, a malformed or lowercase escape, or an
// escape of an unreserved byte).
func Unescape(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if unreserved(c) {
			b.WriteByte(c)
			continue
		}
		if c != '%' || i+2 >= len(s) {
			return "", false
		}
		hi, okHi := unhex(s[i+1])
		lo, okLo := unhex(s[i+2])
		if !okHi || !okLo {
			return "", false
		}
		v := hi<<4 | lo
		if unreserved(v) {
			return "", false
		}
		b.WriteByte(v)
		i += 2
	}
	return b.String(), true
}

// unhex decodes one uppercase hex digit.
func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// AppendDuration appends d in the canonical form time.Duration.String
// gives it (1s, 1m0s, 24h0m0s, 1.5s, 100ms), without allocating.
func AppendDuration(dst []byte, d time.Duration) []byte {
	if d == 0 {
		return append(dst, "0s"...)
	}
	// Two's complement: negating the unsigned value is exact for every
	// negative d, including math.MinInt64.
	u := uint64(d) //nolint:gosec // reinterpreted, then negated below when d < 0
	if d < 0 {
		dst = append(dst, '-')
		u = -u
	}
	switch {
	case u < uint64(time.Microsecond):
		dst = strconv.AppendUint(dst, u, 10)
		return append(dst, "ns"...)
	case u < uint64(time.Millisecond):
		dst = appendDecimal(dst, u, uint64(time.Microsecond), 3)
		return append(dst, "µs"...)
	case u < uint64(time.Second):
		dst = appendDecimal(dst, u, uint64(time.Millisecond), 6)
		return append(dst, "ms"...)
	}
	h := u / uint64(time.Hour)
	u -= h * uint64(time.Hour)
	m := u / uint64(time.Minute)
	u -= m * uint64(time.Minute)
	if h > 0 {
		dst = strconv.AppendUint(dst, h, 10)
		dst = append(dst, 'h')
	}
	if h > 0 || m > 0 {
		dst = strconv.AppendUint(dst, m, 10)
		dst = append(dst, 'm')
	}
	dst = appendDecimal(dst, u, uint64(time.Second), 9)
	return append(dst, 's')
}

// appendDecimal appends v/unit with the remainder as a fraction of digits
// places, trailing zeros removed.
func appendDecimal(dst []byte, v, unit uint64, digits int) []byte {
	dst = strconv.AppendUint(dst, v/unit, 10)
	frac := v % unit
	if frac == 0 {
		return dst
	}
	var buf [9]byte
	for i := digits - 1; i >= 0; i-- {
		buf[i] = byte('0' + frac%10)
		frac /= 10
	}
	n := digits
	for n > 0 && buf[n-1] == '0' {
		n--
	}
	dst = append(dst, '.')
	return append(dst, buf[:n]...)
}

// appendTag appends {<hex d>}.
func appendTag(dst []byte, d statestore.Digest) []byte {
	dst = append(dst, '{')
	dst = AppendHex(dst, d)
	return append(dst, '}')
}

// AppendRateLimit appends the GCRA key of one limits[] entry (ADR-0008
// Keys row): rz:rl:<policy>:<requests>/<window>:{<hex of the config.key
// digest>}. Every limit of one Policy and key shares the hash tag, so one
// script updates them together; a changed requests or window is a new
// key.
func AppendRateLimit(dst []byte, policy string, l statestore.GCRALimit, d statestore.Digest) []byte {
	dst = append(dst, PrefixRateLimit...)
	dst = AppendEscaped(dst, policy)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, l.Requests, 10)
	dst = append(dst, '/')
	dst = AppendDuration(dst, l.Window)
	dst = append(dst, ':')
	return appendTag(dst, d)
}

// AppendQuota appends the counter key of one Quota window: rz:qt:<escaped
// consumerQuota>:<window>:<window start in Unix milliseconds>:{<hex of the
// config.key digest>}.
func AppendQuota(dst []byte, name string, window time.Duration, start time.Time, d statestore.Digest) []byte {
	dst = append(dst, PrefixQuota...)
	dst = AppendEscaped(dst, name)
	dst = append(dst, ':')
	dst = AppendDuration(dst, window)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, start.UnixMilli(), 10)
	dst = append(dst, ':')
	return appendTag(dst, d)
}

// AppendQuotaMonth appends the counter key of one UTC calendar month of a
// Quota (docs/architecture/09-traffic-management-and-resilience.md
// "Quotas"): rz:qt:<escaped consumerQuota>:month:<month start in Unix
// milliseconds>:{<hex of the config.key digest>}.
func AppendQuotaMonth(dst []byte, name string, start time.Time, d statestore.Digest) []byte {
	dst = append(dst, PrefixQuota...)
	dst = AppendEscaped(dst, name)
	dst = append(dst, ":month:"...)
	dst = strconv.AppendInt(dst, start.UnixMilli(), 10)
	dst = append(dst, ':')
	return appendTag(dst, d)
}

// AppendQuotaCounter appends the counter key of one Quota window:
// AppendQuotaMonth with month, else AppendQuota.
func AppendQuotaCounter(dst []byte, name string, window time.Duration, month bool, start time.Time, d statestore.Digest) []byte {
	if month {
		return AppendQuotaMonth(dst, name, start, d)
	}
	return AppendQuota(dst, name, window, start, d)
}

// AppendBudgetCounter appends the key of one Token Budget counter
// (docs/architecture/06-ai-llm-gateway.md "Shared and currency budgets",
// Counters): the Consumer quota's own counter (AppendQuotaCounter) for
// config.consumerQuota, else that of an entry of config.limits,
// rz:tb:<policy>:<unit>:<window>:<window start in Unix
// milliseconds>:{<hex of the config.key digest>}, whose <window> is month
// for a calendar month.
func AppendBudgetCounter(dst []byte, c statestore.BudgetCounter, start time.Time, d statestore.Digest) []byte {
	if c.Quota != "" {
		return AppendQuotaCounter(dst, c.Quota, c.Window, c.Month, start, d)
	}
	dst = append(dst, PrefixBudget...)
	dst = AppendEscaped(dst, c.Policy)
	dst = append(dst, ':')
	dst = AppendEscaped(dst, c.Unit)
	dst = append(dst, ':')
	if c.Month {
		dst = append(dst, "month"...)
	} else {
		dst = AppendDuration(dst, c.Window)
	}
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, start.UnixMilli(), 10)
	dst = append(dst, ':')
	return appendTag(dst, d)
}

// AppendReservation appends the key of a reservation's record,
// rz:tr:<hex id>:{<hex of the counters' digest>}, in the slot of the
// counters it charged.
func AppendReservation(dst []byte, id statestore.ReservationID, d statestore.Digest) []byte {
	dst = append(dst, PrefixReservation...)
	dst = hex.AppendEncode(dst, id[:])
	dst = append(dst, ':')
	return appendTag(dst, d)
}

// AppendCacheGeneration appends the generation key of a URI digest U:
// rz:rc:{<hex U>}:gen.
func AppendCacheGeneration(dst []byte, uri statestore.Digest) []byte {
	dst = append(dst, PrefixCache...)
	dst = appendTag(dst, uri)
	return append(dst, SuffixGeneration...)
}

// AppendCachePartition appends the partition hash key of k:
// rz:rc:{<hex U>:<hex P>}.
func AppendCachePartition(dst []byte, k statestore.CacheKey) []byte {
	dst = append(dst, PrefixCache...)
	dst = append(dst, '{')
	dst = AppendHex(dst, k.URI)
	dst = append(dst, ':')
	dst = AppendHex(dst, k.Partition)
	return append(dst, '}')
}

// AppendCacheLease appends the fill and revalidation lease key of k:
// rz:rc:{<hex U>:<hex P>}:lease.
func AppendCacheLease(dst []byte, k statestore.CacheKey) []byte {
	dst = AppendCachePartition(dst, k)
	return append(dst, SuffixLease...)
}

// AppendField appends a variant field name: prefix (FieldTime or
// FieldEntry) followed by the hex of the variant digest.
func AppendField(dst []byte, prefix string, variant statestore.Digest) []byte {
	dst = append(dst, prefix...)
	return AppendHex(dst, variant)
}

// AppendToken appends a generation token as the generation key holds it:
// 32 lowercase hex characters.
func AppendToken(dst []byte, t statestore.Token) []byte { return hex.AppendEncode(dst, t[:]) }

// ParseToken reads a generation key's value; ok is false for anything but
// 32 lowercase hex characters, which no Node writes.
func ParseToken(s string) (t statestore.Token, ok bool) {
	if len(s) != TokenLen {
		return t, false
	}
	for i := 0; i < len(s); i += 2 {
		hi, okHi := lowerHex(s[i])
		lo, okLo := lowerHex(s[i+1])
		if !okHi || !okLo {
			return statestore.Token{}, false
		}
		t[i/2] = hi<<4 | lo
	}
	return t, true
}

// lowerHex decodes one lowercase hex digit.
func lowerHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}
