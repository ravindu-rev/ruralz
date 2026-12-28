// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"bufio"
	"bytes"
	"flag"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Tests for the key layout: prefixes, the golden key layout, escaping,
// canonical durations and allocation-free builders.

// update rewrites the golden files: go test ./internal/statestore/keys -update.
var update = flag.Bool("update", false, "rewrite testdata golden files")

// fixedStart is a 720h window start: 30-day windows align to the Unix epoch.
func fixedStart() time.Time {
	w := int64(720 * time.Hour / time.Millisecond)
	ms := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC).UnixMilli()
	return time.UnixMilli(ms - ms%w).UTC()
}

// goldenKeys are the key layout cases.
func goldenKeys() [][2]string {
	user := statestore.DigestOf("user-42")
	u := statestore.DigestOf("https\x00example.com\x00/v1/catalog\x00")
	p := statestore.DigestOf("gold")
	v := statestore.DigestOf("accept-encoding=gzip")
	ck := statestore.CacheKey{URI: u, Partition: p}
	day := time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)
	month := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	id := statestore.ReservationID{0x00, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32}
	ix := statestore.SemanticIndex{AIModel: "chat", Provider: "openai", Model: "text-embedding-3-small", Dimensions: 1536}.ID()
	entry := EntryIDOf([]byte{0, 0, 0x80, 0x3f})
	s := func(b []byte) string { return string(b) }
	return [][2]string{
		{"ratelimit-1s", s(AppendRateLimit(nil, "ratelimit-gold", statestore.GCRALimit{Requests: 100, Window: time.Second, Burst: 100}, user))},
		{"ratelimit-1m", s(AppendRateLimit(nil, "ratelimit-gold", statestore.GCRALimit{Requests: 5000, Window: time.Minute}, user))},
		{"ratelimit-24h", s(AppendRateLimit(nil, "ratelimit-daily", statestore.GCRALimit{Requests: 1, Window: 24 * time.Hour}, user))},
		{"ratelimit-1500ms", s(AppendRateLimit(nil, "ratelimit-edge", statestore.GCRALimit{Requests: 3, Window: 1500 * time.Millisecond}, user))},
		{"ratelimit-empty-digest", s(AppendRateLimit(nil, "ratelimit-gold", statestore.GCRALimit{Requests: 10, Window: time.Second}, statestore.DigestOf("")))},
		{"quota-720h", s(AppendQuota(nil, "monthly-requests", 720*time.Hour, fixedStart(), user))},
		{"quota-24h", s(AppendQuota(nil, "daily-requests", 24*time.Hour, day, user))},
		{"quota-escape-braces", s(AppendQuota(nil, "a{b}", time.Hour, day, user))},
		{"quota-escape-colon", s(AppendQuota(nil, "a:b", time.Hour, day, user))},
		{"quota-escape-percent", s(AppendQuota(nil, "%", time.Hour, day, user))},
		{"quota-escape-utf8", s(AppendQuota(nil, "é", time.Hour, day, user))},
		{"quota-month", s(AppendQuotaMonth(nil, "monthly-requests", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), user))},
		{"quota-month-escaped", s(AppendQuotaMonth(nil, "a{b}", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), user))},
		{"budget-quota", s(AppendBudgetCounter(nil, statestore.BudgetCounter{Quota: "daily-tokens", Window: 24 * time.Hour}, day, user))},
		{"budget-quota-month", s(AppendBudgetCounter(nil, statestore.BudgetCounter{Quota: "monthly-spend", Month: true}, month, user))},
		{"budget-tokens", s(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "token-budget-team", Unit: "tokens", Window: 24 * time.Hour}, day, user))},
		{"budget-currency-month", s(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "token-budget-team", Unit: "USD", Month: true}, month, user))},
		{"budget-escaped", s(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "a{b}", Unit: "c:d", Window: time.Minute}, day, user))},
		{"reservation", s(AppendReservation(nil, id, user))},
		{"cache-generation", s(AppendCacheGeneration(nil, u))},
		{"cache-partition", s(AppendCachePartition(nil, ck))},
		{"cache-lease", s(AppendCacheLease(nil, ck))},
		{"cache-token", s(AppendToken(nil, statestore.Token{0x00, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32}))},
		{"field-names", FieldNames},
		{"field-order", FieldOrder},
		{"field-time", s(AppendField(nil, FieldTime, v))},
		{"field-entry", s(AppendField(nil, FieldEntry, v))},
		{"digest-empty", s(AppendHex(nil, statestore.DigestOf("")))},
		{"semantic-index", s(AppendSemanticIndex(nil, ix))},
		{"semantic-index-id", s(AppendIndexID(nil, ix))},
		{"semantic-partition", s(AppendSemanticPartition(nil, ix, user, p))},
		{"semantic-order", s(AppendSemanticOrder(nil, ix, user, p))},
		{"semantic-entry", s(AppendSemanticEntry(nil, ix, user, p, entry))},
		{"semantic-entry-id", s(AppendEntryID(nil, entry))},
		{"semantic-ledger", s(AppendSemanticLedger(nil, user))},
		{"semantic-partitions", s(AppendSemanticPartitions(nil, user))},
		{"semantic-field", s(AppendSemanticField(nil, ix, p))},
		{"semantic-tag", s(AppendSemanticTag(nil, user, p))},
		{"semantic-registry", SemanticIndexes},
		{"semantic-probe", SemanticProbe},
	}
}

func TestKeyLayoutGolden(t *testing.T) {
	// Exact formats are a compatibility surface.
	const path = "testdata/keys.golden"
	var got bytes.Buffer
	for _, kv := range goldenKeys() {
		got.WriteString(kv[0] + "\t" + kv[1] + "\n")
	}
	if *update {
		if err := os.WriteFile(path, got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("key layout changed:\ngot:\n%s\nwant:\n%s", got.Bytes(), want)
	}
	// Every golden line names a case exactly once.
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(want))
	for sc.Scan() {
		name, _, _ := strings.Cut(sc.Text(), "\t")
		if seen[name] {
			t.Fatalf("golden case %q repeated", name)
		}
		seen[name] = true
	}
}

func TestKeyLayoutShapes(t *testing.T) {
	// Explicit expectations independent of the golden file.
	user := statestore.DigestOf("user-42")
	hexUser := string(AppendHex(nil, user))
	cases := []struct {
		name, got, want string
	}{
		{"gcra 1s", string(AppendRateLimit(nil, "ratelimit-gold", statestore.GCRALimit{Requests: 100, Window: time.Second}, user)), "rz:rl:ratelimit-gold:100/1s:{" + hexUser + "}"},
		{"gcra 1m0s", string(AppendRateLimit(nil, "ratelimit-gold", statestore.GCRALimit{Requests: 5000, Window: time.Minute}, user)), "rz:rl:ratelimit-gold:5000/1m0s:{" + hexUser + "}"},
		{"quota 720h0m0s", string(AppendQuota(nil, "monthly-requests", 720*time.Hour, time.UnixMilli(1757376000000), user)), "rz:qt:monthly-requests:720h0m0s:1757376000000:{" + hexUser + "}"},
		{"quota escaped", string(AppendQuota(nil, "a{b}:c%é", time.Hour, time.UnixMilli(0), user)), "rz:qt:a%7Bb%7D%3Ac%25%C3%A9:1h0m0s:0:{" + hexUser + "}"},
		{"quota month", string(AppendQuotaMonth(nil, "monthly-requests", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), user)), "rz:qt:monthly-requests:month:1788220800000:{" + hexUser + "}"},
		{"quota counter month", string(AppendQuotaCounter(nil, "m", time.Hour, true, time.UnixMilli(0), user)), "rz:qt:m:month:0:{" + hexUser + "}"},
		{"quota counter window", string(AppendQuotaCounter(nil, "m", time.Hour, false, time.UnixMilli(0), user)), "rz:qt:m:1h0m0s:0:{" + hexUser + "}"},
		// A Token Budget by Consumer quota draws on the quota's own counter;
		// each entry of config.limits has one per Policy, unit and window.
		{
			"budget by consumer quota", string(AppendBudgetCounter(nil, statestore.BudgetCounter{Quota: "daily-tokens", Window: 24 * time.Hour}, time.UnixMilli(1790380800000), user)),
			"rz:qt:daily-tokens:24h0m0s:1790380800000:{" + hexUser + "}",
		},
		{
			"budget by consumer quota, month", string(AppendBudgetCounter(nil, statestore.BudgetCounter{Quota: "monthly-spend", Window: time.Hour, Month: true}, time.UnixMilli(1788220800000), user)),
			"rz:qt:monthly-spend:month:1788220800000:{" + hexUser + "}",
		},
		{
			"budget in tokens", string(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "token-budget-team", Unit: "tokens", Window: 24 * time.Hour}, time.UnixMilli(1790380800000), user)),
			"rz:tb:token-budget-team:tokens:24h0m0s:1790380800000:{" + hexUser + "}",
		},
		{
			"budget in currency, month", string(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "token-budget-team", Unit: "USD", Window: time.Hour, Month: true}, time.UnixMilli(1788220800000), user)),
			"rz:tb:token-budget-team:USD:month:1788220800000:{" + hexUser + "}",
		},
		{
			"budget escaped", string(AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: "a:b", Unit: "{c}", Window: time.Second}, time.UnixMilli(0), user)),
			"rz:tb:a%3Ab:%7Bc%7D:1s:0:{" + hexUser + "}",
		},
		{
			"reservation", string(AppendReservation(nil, statestore.ReservationID{0xab, 15: 0x01}, user)),
			"rz:tr:ab000000000000000000000000000001:{" + hexUser + "}",
		},
		{"empty digest", string(AppendHex(nil, statestore.DigestOf(""))), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
	}
	ck := statestore.CacheKey{URI: statestore.DigestOf("u"), Partition: statestore.DigestOf("p")}
	hu, hp := string(AppendHex(nil, ck.URI)), string(AppendHex(nil, ck.Partition))
	if got, want := string(AppendCacheGeneration(nil, ck.URI)), "rz:rc:{"+hu+"}:gen"; got != want {
		t.Errorf("generation = %q, want %q", got, want)
	}
	if got, want := string(AppendCachePartition(nil, ck)), "rz:rc:{"+hu+":"+hp+"}"; got != want {
		t.Errorf("partition = %q, want %q", got, want)
	}
	if got, want := string(AppendCacheLease(nil, ck)), "rz:rc:{"+hu+":"+hp+"}:lease"; got != want {
		t.Errorf("lease = %q, want %q", got, want)
	}
	if n := len(AppendReservation(nil, statestore.ReservationID{}, user)); n != ReservationLen {
		t.Errorf("reservation length %d, want ReservationLen %d", n, ReservationLen)
	}
	if n := len(AppendCacheGeneration(nil, ck.URI)); n != CacheGenerationLen {
		t.Errorf("generation length %d, want CacheGenerationLen %d", n, CacheGenerationLen)
	}
	if n := len(AppendCachePartition(nil, ck)); n != CachePartitionLen {
		t.Errorf("partition length %d, want CachePartitionLen %d", n, CachePartitionLen)
	}
	if n := len(AppendCacheLease(nil, ck)); n != CacheLeaseLen {
		t.Errorf("lease length %d, want CacheLeaseLen %d", n, CacheLeaseLen)
	}
	if n := len(AppendField(nil, FieldEntry, ck.URI)); n != FieldLen {
		t.Errorf("field length %d, want FieldLen %d", n, FieldLen)
	}
}

func TestGenerationToken(t *testing.T) {
	// A generation key holds its 128-bit token as 32 lowercase hex
	// characters, the value ParseToken reads back; anything else is not
	// a token any Node writes.
	tok := statestore.Token{0x00, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32}
	text := string(AppendToken(nil, tok))
	if text != "000123456789abcdeffedcba98765432" || len(text) != TokenLen {
		t.Fatalf("AppendToken = %q, want 32 lowercase hex characters", text)
	}
	if got, ok := ParseToken(text); !ok || got != tok {
		t.Fatalf("ParseToken(%q) = %x, %v; want %x", text, got, ok, tok)
	}
	for _, bad := range []string{
		"", "000123456789abcdeffedcba9876543", "000123456789abcdeffedcba987654321",
		"000123456789ABCDEFFEDCBA98765432", "000123456789abcdeffedcba9876543g", "1790380800000123",
		" 000123456789abcdeffedcba9876543",
	} {
		if _, ok := ParseToken(bad); ok {
			t.Errorf("ParseToken(%q) accepted a value no Node writes", bad)
		}
	}
	var buf [TokenLen]byte
	if n := testing.AllocsPerRun(100, func() { _ = AppendToken(buf[:0], tok) }); n != 0 {
		t.Errorf("AppendToken allocates %v times with room", n)
	}
}

func TestPrefixes(t *testing.T) {
	// The built-in prefixes plus rzplg:, reserved for Plugin state.
	want := []string{"rz:rl:", "rz:qt:", "rz:tb:", "rz:tr:", "rz:rc:", "rz:sc:", "rzplg:"}
	got := Prefixes()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Prefixes() = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if Prefixes()[0] != "rz:rl:" {
		t.Fatal("Prefixes returns shared state")
	}
	for _, c := range []struct {
		key  string
		want bool
	}{
		{"rzplg:prod:7:policy:x", true},
		{"rz:rl:p:1/1s:{x}", false},
		{"rz:qt:q:1h0m0s:0:{x}", false},
		{"rz:tb:p:tokens:1h0m0s:0:{x}", false},
		{"rz:tr:00:{x}", false},
		{"rz:rc:{x}:gen", false},
		{"rz:sc:{x}:l", false},
		{"rzplg", false},
	} {
		if got := Reserved(c.key); got != c.want {
			t.Errorf("Reserved(%q) = %v, want %v", c.key, got, c.want)
		}
	}
	// Built-in builders never produce a reserved key.
	for _, kv := range goldenKeys() {
		if Reserved(kv[1]) {
			t.Errorf("%s: builder produced reserved key %q", kv[0], kv[1])
		}
	}
}

func TestEscape(t *testing.T) {
	// Every byte outside [A-Za-z0-9._-] becomes %XX.
	cases := []struct{ in, want string }{
		{"", ""},
		{"monthly-requests", "monthly-requests"},
		{"A.Z_09-", "A.Z_09-"},
		{"a{b}", "a%7Bb%7D"},
		{"a:b", "a%3Ab"},
		{"%", "%25"},
		{"é", "%C3%A9"},
		{" /\x00\xff", "%20%2F%00%FF"},
	}
	for _, c := range cases {
		got := string(AppendEscaped(nil, c.in))
		if got != c.want {
			t.Errorf("AppendEscaped(%q) = %q, want %q", c.in, got, c.want)
		}
		back, ok := Unescape(got)
		if !ok || back != c.in {
			t.Errorf("Unescape(%q) = %q, %v; want %q", got, back, ok, c.in)
		}
	}
	for _, bad := range []string{"{", "a:b", "%", "%2", "%2g", "%7b", "%41", "%zz", "é"} {
		if _, ok := Unescape(bad); ok {
			t.Errorf("Unescape(%q) accepted text AppendEscaped never produces", bad)
		}
	}
}

func TestAppendDuration(t *testing.T) {
	// <window> is the canonical Go duration string.
	for _, d := range []time.Duration{
		0, 1, 999, time.Microsecond, 1500, time.Millisecond, 1500 * time.Microsecond,
		100 * time.Millisecond, time.Second, 1500 * time.Millisecond, time.Minute,
		90 * time.Second, time.Hour, 24 * time.Hour, 720 * time.Hour, -time.Second,
		-1, 1<<63 - 1, -1 << 63, 3*time.Hour + 2*time.Second + 1,
	} {
		if got, want := string(AppendDuration(nil, d)), d.String(); got != want {
			t.Errorf("AppendDuration(%d) = %q, want %q", int64(d), got, want)
		}
	}
	if got := string(AppendDuration([]byte("x="), time.Minute)); got != "x=1m0s" {
		t.Fatalf("AppendDuration does not append: %q", got)
	}
}

func FuzzAppendDuration(f *testing.F) {
	for _, d := range []int64{0, 1, 1000, 1500000, 1e9, 60e9, 86400e9, -1, 1<<63 - 1, -1 << 63} {
		f.Add(d)
	}
	f.Fuzz(func(t *testing.T, n int64) {
		d := time.Duration(n)
		if got, want := string(AppendDuration(nil, d)), d.String(); got != want {
			t.Fatalf("AppendDuration(%d) = %q, want %q", n, got, want)
		}
	})
}

func FuzzEscape(f *testing.F) {
	// Key escaping is injective and never emits '{', '}' or ':'.
	for _, s := range []string{"", "monthly-requests", "a{b}", "a:b", "%", "é", "%25", "\x00\xff"} {
		f.Add(s, s+"x")
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		ea := string(AppendEscaped(nil, a))
		if strings.ContainsAny(ea, "{}:") {
			t.Fatalf("AppendEscaped(%q) = %q contains a reserved byte", a, ea)
		}
		if !utf8.ValidString(ea) {
			t.Fatalf("AppendEscaped(%q) = %q is not ASCII", a, ea)
		}
		back, ok := Unescape(ea)
		if !ok || back != a {
			t.Fatalf("Unescape(AppendEscaped(%q)) = %q, %v", a, back, ok)
		}
		if eb := string(AppendEscaped(nil, b)); a != b && ea == eb {
			t.Fatalf("AppendEscaped not injective: %q and %q both give %q", a, b, ea)
		}
		// Keys built from distinct names differ too.
		d := statestore.DigestOf("k")
		ka := AppendQuota(nil, a, time.Hour, time.UnixMilli(0), d)
		kb := AppendQuota(nil, b, time.Hour, time.UnixMilli(0), d)
		if a != b && bytes.Equal(ka, kb) {
			t.Fatalf("quota keys collide for %q and %q", a, b)
		}
		if tag := HashTag(string(ka)); tag != string(AppendHex(nil, d)) {
			t.Fatalf("quota key %q hashes %q, not its digest tag", ka, tag)
		}
		// A budget counter's Policy and unit never run into each other.
		ta := AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: a, Unit: b, Window: time.Hour}, time.UnixMilli(0), d)
		tb := AppendBudgetCounter(nil, statestore.BudgetCounter{Policy: b, Unit: a, Window: time.Hour}, time.UnixMilli(0), d)
		if a != b && bytes.Equal(ta, tb) {
			t.Fatalf("budget keys collide for %q/%q and %q/%q", a, b, b, a)
		}
		if tag := HashTag(string(ta)); tag != string(AppendHex(nil, d)) {
			t.Fatalf("budget key %q hashes %q, not its digest tag", ta, tag)
		}
	})
}

func TestBuildersDoNotAllocate(t *testing.T) {
	// Key builders never allocate when dst has capacity.
	d := statestore.DigestOf("user-42")
	ck := statestore.CacheKey{URI: d, Partition: d}
	l := statestore.GCRALimit{Requests: 5000, Window: time.Minute}
	start := time.UnixMilli(1757376000000)
	ix := statestore.SemanticIndexID{1}
	unit := make([]byte, 4*1536)
	buf := make([]byte, 0, 256)
	cases := map[string]func(){
		"AppendRateLimit":    func() { buf = AppendRateLimit(buf[:0], "ratelimit-gold", l, d) },
		"AppendQuota":        func() { buf = AppendQuota(buf[:0], "monthly-requests", 720*time.Hour, start, d) },
		"AppendQuotaMonth":   func() { buf = AppendQuotaMonth(buf[:0], "monthly-requests", start, d) },
		"AppendQuotaCounter": func() { buf = AppendQuotaCounter(buf[:0], "monthly-requests", 0, true, start, d) },
		"AppendBudgetCounter": func() {
			buf = AppendBudgetCounter(buf[:0], statestore.BudgetCounter{Policy: "token-budget-team", Unit: "tokens", Window: 24 * time.Hour}, start, d)
		},
		"AppendReservation":     func() { buf = AppendReservation(buf[:0], statestore.ReservationID{1}, d) },
		"AppendCacheGeneration": func() { buf = AppendCacheGeneration(buf[:0], d) },
		"AppendCachePartition":  func() { buf = AppendCachePartition(buf[:0], ck) },
		"AppendCacheLease":      func() { buf = AppendCacheLease(buf[:0], ck) },
		"AppendField":           func() { buf = AppendField(buf[:0], FieldEntry, d) },
		"AppendDuration":        func() { buf = AppendDuration(buf[:0], 1500*time.Millisecond) },
		"AppendEscaped":         func() { buf = AppendEscaped(buf[:0], "a{b}:é") },
		"AppendSemanticEntry": func() {
			buf = AppendSemanticEntry(buf[:0], ix, d, d, EntryIDOf(unit))
		},
		"AppendSemanticOrder":      func() { buf = AppendSemanticOrder(buf[:0], ix, d, d) },
		"AppendSemanticLedger":     func() { buf = AppendSemanticLedger(buf[:0], d) },
		"AppendSemanticPartitions": func() { buf = AppendSemanticPartitions(buf[:0], d) },
		"AppendSemanticField":      func() { buf = AppendSemanticField(buf[:0], ix, d) },
		"AppendSemanticTag":        func() { buf = AppendSemanticTag(buf[:0], d, d) },
	}
	for name, fn := range cases {
		if n := testing.AllocsPerRun(100, fn); n != 0 {
			t.Errorf("%s allocates %v times per call", name, n)
		}
	}
}

// TestAppendPlugin pins the rzplg: key layout: the Environment name, the
// length-prefixed Policy name and the guest key, so Policies whose names
// prefix each other never share keys.
func TestAppendPlugin(t *testing.T) {
	cases := []struct {
		env, policy, key, want string
	}{
		{"prod", "geo-block-default", "AQ", "rzplg:prod:17:geo-block-defaultAQ"},
		{"prod", "a", "bc", "rzplg:prod:1:abc"},
		{"prod", "ab", "c", "rzplg:prod:2:abc"},
		{"", "p", "", "rzplg::1:p"},
		{"staging", "p", "{tag}:k", "rzplg:staging:1:p{tag}:k"},
	}
	seen := map[string]string{}
	for _, tc := range cases {
		got := string(AppendPlugin(nil, tc.env, tc.policy, tc.key))
		if got != tc.want {
			t.Errorf("AppendPlugin(%q, %q, %q) = %q, want %q", tc.env, tc.policy, tc.key, got, tc.want)
		}
		if prev, ok := seen[got]; ok {
			t.Errorf("AppendPlugin gave %q for both %s and %s/%s", got, prev, tc.policy, tc.key)
		}
		seen[got] = tc.policy + "/" + tc.key
		if !Reserved(got) {
			t.Errorf("Reserved(%q) = false, want true", got)
		}
	}
}
