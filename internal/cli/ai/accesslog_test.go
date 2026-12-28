// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// processLine is a line of the process log, which a Node writes to the same
// standard output.
const processLine = `{"time":"2026-12-26T12:00:00.000001Z","level":"WARN","msg":"upstream endpoint is unhealthy","component":"health","upstream":"orders"}`

// accessLine is the access record of a request that holds who sent it and
// the member ai, both as JSON members with a comma before each.
func accessLine(who, calls string) string {
	return `{"time":"2026-12-26T12:00:00.123456Z","level":"INFO","msg":"access","trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","span_id":"00f067aa0ba902b7",` +
		`"sampled":true,"node_id":"01J9Z8Q4W6X3V5T7R2N0M1K8H4","revision":"rev-4f2a9c01b7de","listener":"public","protocol":"http2","route":"chat",` +
		`"method":"POST","host":"api.example.com","path":"/v1/chat/completions","status":200,"duration":1.250000,"request_bytes":812,"response_bytes":2048,` +
		`"gateway_duration":0.000143,"upstream_duration":1.240000,"state_store_duration":0.000812,"client_address":"203.0.113.7","user_agent":"curl/8.9.1"` +
		who + `,"upstream":"ai","endpoint":"","attempts":1,"cache":""` + calls + `}`
}

// consumerLine is the access record of a request of the Consumer name.
func consumerLine(name string, calls ...usage.Record) string {
	return accessLine(`,"consumer":`+strconv.Quote(name)+`,"tier":"gold","auth_method":"jwt"`, aiMember(calls...))
}

// aiMember is the member ai of an access record.
func aiMember(calls ...usage.Record) string { return `,"ai":` + string(usage.Append(nil, calls)) }

// cost reads a cost that a test writes as text.
func cost(t testing.TB, s string) price.Cost {
	t.Helper()
	c, err := price.ParseCost(s)
	if err != nil {
		t.Fatalf("ParseCost(%q): %v", s, err)
	}
	return c
}

// call is a model call that one attempt at the provider anthropic-prod
// answered, with input tokens in, output tokens out and the cost amount in
// USD.
func call(t testing.TB, in, out int64, amount string) usage.Record {
	t.Helper()
	return usage.Record{AIModel: "support-chat", Attempts: []usage.Attempt{{
		Candidate: "primary", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
		Usage: ai.Usage{Input: in, Output: out}, Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, amount),
	}}}
}

// otlpValue is the OTLP AnyValue in JSON of v, a tree of jsonval, as the
// Node maps the members of an access record to attributes and the Collector
// writes them.
func otlpValue(v any) string {
	quote := func(s string) string {
		b, _ := jsonval.AppendString(nil, s)
		return string(b)
	}
	switch v := v.(type) {
	case nil:
		return `{}`
	case bool:
		return fmt.Sprintf(`{"boolValue":%t}`, v)
	case string:
		return `{"stringValue":` + quote(v) + `}`
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			return `{"doubleValue":` + string(v) + `}`
		}
		return `{"intValue":"` + string(v) + `"}`
	case []any:
		parts := make([]string, len(v))
		for i := range v {
			parts[i] = otlpValue(v[i])
		}
		return `{"arrayValue":{"values":[` + strings.Join(parts, ",") + `]}}`
	case *jsonval.Object:
		return `{"kvlistValue":{"values":[` + strings.Join(otlpAttributes(v), ",") + `]}}`
	default:
		panic(fmt.Sprintf("no OTLP value for a %T", v))
	}
}

// otlpAttributes are the members of o as OTLP KeyValue objects.
func otlpAttributes(o *jsonval.Object) []string {
	var parts []string
	for name, v := range o.All() {
		parts = append(parts, `{"key":`+strconv.Quote(name)+`,"value":`+otlpValue(v)+`}`)
	}
	return parts
}

// otlpRecord is the OTLP log record of an access line, with the member event
// that carries the event name, or none.
func otlpRecord(t testing.TB, line, event string) string {
	t.Helper()
	v, _, err := jsonval.Decode([]byte(line), jsonval.Options{})
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	o := v.(*jsonval.Object)
	msg, _ := o.Get("msg")
	for _, name := range []string{"time", "level", "msg"} {
		o.Delete(name)
	}
	return `{"timeUnixNano":"1798286400123456000","observedTimeUnixNano":"1798286400123999000","severityNumber":9,"severityText":"INFO",` +
		`"body":` + otlpValue(msg) + `,"attributes":[` + strings.Join(otlpAttributes(o), ",") + `],"traceId":"4bf92f3577b34da6a3ce929d0e0e4736"` + event + `}`
}

// eventName is the member of an OTLP log record that tells an access record.
const eventName = `,"eventName":"ruralz.access"`

// otlpBatch is a line of the Collector's file exporter that holds records.
func otlpBatch(records ...string) string {
	return `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"ruralzd"}}]},` +
		`"scopeLogs":[{"scope":{"name":"github.com/ravindu-rev/ruralz","version":"0.3.0"},"logRecords":[` + strings.Join(records, ",") + `]}]}]}`
}

// readAll reads the log src and returns its access records.
func readAll(t testing.TB, src io.Reader) ([]accessRecord, *accessLog) {
	t.Helper()
	log := &accessLog{}
	var records []accessRecord
	if err := log.read(t.Context(), "access.log", src, func(a *accessRecord) { records = append(records, *a) }); err != nil {
		t.Fatalf("read: %v", err)
	}
	return records, log
}

// TestReadLines: an access record is read from its line, and from an OTLP
// batch with and without its event name, with the same content.
func TestReadLines(t *testing.T) {
	calls := []usage.Record{
		call(t, 2000, 512, "0.01368"),
		{Step: "check", Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 9}}}},
	}
	want := accessRecord{consumer: "acme", tier: "gold", route: "chat", calls: calls}
	line := consumerLine("acme", calls...)
	other := accessLine("", "")
	for _, tt := range []struct {
		name, log string
		records   int
		skipped   int64
	}{
		{"one line", line + "\n", 1, 0},
		{"no newline at the end", line, 1, 0},
		{"Windows line endings", line + "\r\n" + line + "\r\n", 2, 0},
		{"a byte order mark", "\ufeff" + line + "\n", 1, 0},
		{"white space around it", " \t" + line + " \t\n\n \n", 1, 0},
		{"between lines of other kinds", processLine + "\n" + line + "\nnot JSON\n[1]\n\"access\"\n" + other + "\n" + line + "\n", 2, 4},
		{"an OTLP batch", otlpBatch(otlpRecord(t, line, eventName)) + "\n", 1, 0},
		{"an OTLP batch without event names", otlpBatch(otlpRecord(t, line, ""), otlpRecord(t, line, `,"eventName":""`)) + "\n", 2, 0},
		{"an OTLP batch of several kinds", otlpBatch(otlpRecord(t, processLine, ""), otlpRecord(t, line, eventName), otlpRecord(t, other, eventName), otlpRecord(t, line, `,"eventName":"other"`)), 1, 2},
		{"batches of other signals", `{"resourceSpans":[]}` + "\n" + `{"resourceMetrics":[{}]}` + "\n" + line, 1, 2},
		{"batches without a record", `{"resourceLogs":[]}` + "\n" + `{"resourceLogs":null}` + "\n" + `{"resourceLogs":[{}, null, {"scopeLogs":[{"scope":{}}]}]}` + "\n" + line, 1, 0},
		{"a member whose name is escaped", strings.Replace(line, `"consumer"`, `"\u0063onsumer"`, 1), 1, 0},
		{"a member whose name is too long to know", strings.Replace(line, `"consumer"`, `"`+strings.Repeat("a", 1<<20)+`":1,"consumer"`, 1), 1, 0},
		{"OTLP integers that are numbers", strings.Replace(otlpBatch(otlpRecord(t, line, eventName)), `{"intValue":"2000"}`, `{"intValue":2000}`, 1), 1, 0},
		{"OTLP lists without their values", strings.Replace(otlpBatch(otlpRecord(t, line, eventName)), `{"key":"tier"`,
			`{"key":"truncated","value":{"arrayValue":{}}},{"key":"other","value":{"kvlistValue":{}}},{"key":"tier"`, 1), 1, 0},
	} {
		// The window cuts the log at any byte.
		for how, src := range map[string]io.Reader{
			"": strings.NewReader(tt.log), ", byte by byte": iotest.OneByteReader(strings.NewReader(tt.log)),
			", with its end": iotest.DataErrReader(strings.NewReader(tt.log)),
		} {
			t.Run(tt.name+how, func(t *testing.T) {
				records, log := readAll(t, src)
				if len(records) != tt.records || log.skipped != tt.skipped || log.damaged != 0 {
					t.Fatalf("read %d access records, skipped %d and found %d damaged (%v), want %d, %d and none",
						len(records), log.skipped, log.damaged, log.first, tt.records, tt.skipped)
				}
				for i := range records {
					if !reflect.DeepEqual(records[i], want) {
						t.Errorf("record %d is\n%+v\nwant\n%+v", i, records[i], want)
					}
				}
			})
		}
	}
}

// TestReadLongLines: a line may be longer than the window that reads it, as
// a batch of the Collector is, whatever part of it the window cuts.
func TestReadLongLines(t *testing.T) {
	line := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	records, log := readAll(t, strings.NewReader(otlpBatch(slices.Repeat([]string{otlpRecord(t, line, eventName)}, 500)...)))
	if len(records) != 500 || log.damaged != 0 {
		t.Errorf("read %d records of a batch of 500, %d damaged", len(records), log.damaged)
	}
	want := records[0]
	if records, log := readAll(t, strings.NewReader(strings.Repeat(" ", 2*windowBytes)+line+"\n")); len(records) != 1 || !reflect.DeepEqual(records[0], want) {
		t.Errorf("a record after more white space than the window holds is %+v, want %+v (%v)", records, want, log.first)
	}
	// A line before the record moves it across the window, a byte at a time
	// around every place where a member begins or ends.
	for cut := range len(line) {
		before := strings.Repeat("x", windowBytes-cut-1) + "\n"
		if records, log := readAll(t, strings.NewReader(before+line+"\n")); len(records) != 1 || !reflect.DeepEqual(records[0], want) {
			t.Fatalf("a record that the window cuts at byte %d is %+v, want %+v (%v)", cut, records, want, log.first)
		}
	}
}

// TestReadDamaged: an access record that cannot be read, and the end of a
// batch that breaks off, count as damaged. The first of them is named by its
// line, and by its number in a batch, with a reason that never quotes it.
func TestReadDamaged(t *testing.T) {
	good := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	goodRecord := otlpRecord(t, good, eventName)
	replace := func(old, with string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("the access line has no %s", old)
		}
		return strings.Replace(good, old, with, 1)
	}
	replaceOTLP := func(old, with string) string {
		if !strings.Contains(goodRecord, old) {
			t.Fatalf("the OTLP record has no %s", old)
		}
		return otlpBatch(goodRecord, strings.Replace(goodRecord, old, with, 1), goodRecord)
	}
	const broken = "it is not valid JSON"
	head, _, _ := strings.Cut(good, "claude")
	for _, tt := range []struct {
		name, line string
		// records is how many access records of the line are read.
		records int
		damaged int64
		want    string
	}{
		{"a line that breaks off", good[:len(good)-30], 0, 1, broken},
		{"a line that breaks off in a string", head + "clau", 0, 1, broken},
		{"a line that breaks off in an escape", head + `\`, 0, 1, broken},
		{"two objects on one line", good + good, 0, 1, broken},
		{"text behind the object", good + " x", 0, 1, broken},
		{"a member without a value", replace(`"tier":"gold"`, `"tier":`), 0, 1, broken},
		{"a member without a colon", replace(`"tier":"gold"`, `"tier" "gold"`), 0, 1, broken},
		{"a member without a name", replace(`"tier":"gold"`, `tier:"gold"`), 0, 1, broken},
		{"a comma before the end", good[:len(good)-1] + ",}", 0, 1, broken},
		{"an unknown object without a name", replace(`"attempts":1`, `"attempts":{a:1}`), 0, 1, broken},
		{"an unknown object with a broken name", replace(`"attempts":1`, `"attempts":{"\x":1}`), 0, 1, broken},
		{"an unknown object without a colon", replace(`"attempts":1`, `"attempts":{"a" 1}`), 0, 1, broken},
		{"an unknown object without a value", replace(`"attempts":1`, `"attempts":{"a":}`), 0, 1, broken},
		{"an unknown list with a broken value", replace(`"attempts":1`, `"attempts":[1,nul]`), 0, 1, broken},
		{"a broken name", replace(`"tier"`, `"ti\er"`), 0, 1, broken},
		{"no comma between two members", replace(`,"tier"`, ` "tier"`), 0, 1, broken},
		{"a number that is none", replace(`"status":200`, `"status":0200`), 0, 1, broken},
		{"a number without an end", replace(`"status":200`, `"status":`+strings.Repeat("1", 1025)), 0, 1, broken},
		{"a literal that is none", replace(`"sampled":true`, `"sampled":True`), 0, 1, broken},
		{"an unknown escape", replace("curl/8.9.1", `\x41`), 0, 1, broken},
		{"a control character in a string", replace("curl/8.9.1", "a\tb"), 0, 1, broken},
		{"a value too deep", replace(`"attempts":1`, `"attempts":`+strings.Repeat("[", 10_001)+strings.Repeat("]", 10_001)), 0, 1, broken},
		{"invalid UTF-8 in the Consumer", replace("acme", "ac\xffme"), 0, 1, "consumer: " + broken + ": invalid UTF-8"},
		{"a Consumer that is no string", replace(`"acme"`, `7`), 0, 1, "consumer: it is not a string"},
		{"a Consumer beyond the limit", replace("acme", strings.Repeat("a", 1<<20)), 0, 1, "consumer: it is longer than 1048576 bytes"},
		{"a list of cut members that is none", replace(`"tier"`, `"truncated":"tier","tier"`), 0, 1, "truncated: it is not a list of strings"},
		{"a cut member that is no string", replace(`"tier"`, `"truncated":["path",1],"tier"`), 0, 1, "truncated: it is not a list of strings"},
		{"a member that is there twice", replace(`"tier"`, `"consumer":"globex","tier"`), 0, 1, "consumer: it is there twice"},
		{"usage records that are no list", replace(`"ai":[`, `"ai":null,"other":[`), 0, 1, "ai: it is not a list"},
		{"a usage record that is damaged", replace(`"cost":"0.01368"`, `"cost":"hunter2"`), 0, 1, "ai[0].attempts[0].cost: it is not a decimal number"},
		{"usage records with a member twice", replace(`"input":2000`, `"input":2000,"input":1`), 0, 1, "ai: " + broken + ": duplicate object member name"},
		{"an OTLP record that is damaged", replaceOTLP(`"stringValue":"0.01368"`, `"stringValue":"hunter2"`), 2, 1, "log record 2: ai[0].attempts[0].cost: it is not a decimal number"},
		{"an OTLP value of two kinds", replaceOTLP(`{"stringValue":"acme"}`, `{"stringValue":"acme","boolValue":true}`), 2, 1, "log record 2: consumer: it is not an OTLP value"},
		{"an OTLP value of an unknown kind", replaceOTLP(`{"stringValue":"acme"}`, `{"bytesValue":"YWNtZQ=="}`), 2, 1, "log record 2: consumer: it is not an OTLP value"},
		{"an OTLP string that is none", replaceOTLP(`{"stringValue":"acme"}`, `{"stringValue":7}`), 2, 1, "log record 2: consumer: it is not an OTLP value"},
		{"an OTLP integer that is none", replaceOTLP(`{"intValue":"2000"}`, `{"intValue":"2e3"}`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP number that is none", replaceOTLP(`{"stringValue":"acme"}`, `{"doubleValue":"NaN"}`), 2, 1, "log record 2: consumer: it is not an OTLP value"},
		{"a Consumer that is an OTLP number", replaceOTLP(`{"stringValue":"acme"}`, `{"doubleValue":1.5}`), 2, 1, "log record 2: consumer: it is not a string"},
		{"a Consumer that is an OTLP boolean", replaceOTLP(`{"stringValue":"acme"}`, `{"boolValue":true}`), 2, 1, "log record 2: consumer: it is not a string"},
		{"an OTLP boolean that is none", replaceOTLP(`{"stringValue":"acme"}`, `{"boolValue":"true"}`), 2, 1, "log record 2: consumer: it is not an OTLP value"},
		{"an OTLP integer that is a boolean", replaceOTLP(`{"intValue":"2000"}`, `{"intValue":true}`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP list that is none", replaceOTLP(`{"arrayValue":{"values":[`, `{"arrayValue":{"values":7,"other":[`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP list that holds what is no value", replaceOTLP(`{"arrayValue":{"values":[`, `{"arrayValue":{"values":[7,`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP object that is none", replaceOTLP(`{"kvlistValue":{"values":[{"key":"aimodel"`, `{"kvlistValue":7,"other":{"values":[{"key":"aimodel"`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP object that holds no object", replaceOTLP(`{"kvlistValue":{"values":[{"key":"aimodel"`, `{"kvlistValue":{"values":[7,{"key":"aimodel"`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP list without values", replaceOTLP(`"arrayValue":{"values":[`, `"arrayValue":7,"other":{"values":[`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP object with a key twice", replaceOTLP(`{"key":"output"`, `{"key":"input"`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an OTLP object without a key", replaceOTLP(`{"key":"output"`, `{"name":"output"`), 2, 1, "log record 2: ai: it is not an OTLP value"},
		{"an attribute that is there twice", replaceOTLP(`{"key":"tier"`, `{"key":"consumer"`), 2, 1, "log record 2: consumer: it is there twice"},
		{"attributes that are no list", replaceOTLP(`"attributes":[`, `"attributes":{},"other":[`), 2, 1, "log record 2: attributes: it is not an OTLP value"},
		{"attributes with invalid UTF-8", replaceOTLP(`"acme"`, "\"ac\xffme\""), 2, 1, "log record 2: attributes: " + broken + ": invalid UTF-8"},
		{"attributes that are there twice", replaceOTLP(`"traceId"`, `"attributes":[],"traceId"`), 1, 1, "log record 2: attributes: it is there twice"},
		{"a batch that breaks off in a record", otlpBatch(goodRecord, goodRecord, goodRecord)[:2*len(goodRecord)], 1, 1, "log record 2: " + broken},
		{"a batch that breaks off behind its records", strings.TrimSuffix(otlpBatch(goodRecord, goodRecord), "]}]}]}"), 2, 1, broken},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for how, src := range map[string]io.Reader{"at once": strings.NewReader(good + "\n" + tt.line + "\n" + good), "byte by byte": iotest.OneByteReader(strings.NewReader(good + "\n" + tt.line + "\n" + good))} {
				records, log := readAll(t, src)
				if len(records) != 2+tt.records || log.damaged != tt.damaged || log.skipped != 0 {
					t.Errorf("%s, read %d access records, %d damaged and %d skipped, want %d, %d and none", how, len(records), log.damaged, log.skipped, 2+tt.records, tt.damaged)
				}
				if want := "access.log:2: " + tt.want; log.first == nil || log.first.Error() != want {
					t.Errorf("%s, the first damaged record is reported as\n%v\nwant\n%s", how, log.first, want)
				}
			}
		})
	}
}

// TestReadUnknown: a line whose kind is not known before it breaks off, and
// a record of an OTLP batch whose name and body are damaged, are no access
// records.
func TestReadUnknown(t *testing.T) {
	good := consumerLine("acme", call(t, 1, 1, "1"))
	record := otlpRecord(t, good, "")
	for name, line := range map[string]string{
		"a line that breaks off before its message": good[:60],
		"a message that is no string":               strings.Replace(good, `"msg":"access"`, `"msg":["access"]`, 1),
		"a message beyond the limit":                strings.Replace(good, `"msg":"access"`, `"msg":"`+strings.Repeat("a", 1<<20)+`"`, 1),
		"a body that is no string":                  otlpBatch(strings.Replace(record, `"body":{"stringValue":"access"}`, `"body":{"intValue":"1"}`, 1)),
		"a body that is no value":                   otlpBatch(strings.Replace(record, `"body":{"stringValue":"access"}`, `"body":"access"`, 1)),
		"a body with invalid UTF-8":                 otlpBatch(strings.Replace(record, `"body":{"stringValue":"access"}`, "\"body\":{\"stringValue\":\"\xff\"}", 1)),
		"no body and no event name":                 otlpBatch(`{"severityText":"INFO"}`),
	} {
		t.Run(name, func(t *testing.T) {
			records, log := readAll(t, strings.NewReader(line+"\n"))
			if len(records) != 0 || log.skipped != 1 || log.damaged != 0 {
				t.Errorf("read %d access records, skipped %d and found %d damaged (%v), want one skipped", len(records), log.skipped, log.damaged, log.first)
			}
		})
	}
}

// millionLines is a log of a million lines, made as it is read. Of every ten
// lines two are access records with usage records, those of a thousand
// Consumers in turn, three are access records without any and five belong to
// the process log. A line holds little that the command does not read: the
// race detector and the counters of a coverage profile make each of its
// members take many times as long.
type millionLines struct {
	lines  [10]string
	next   int
	rest   string
	peak   uint64
	probes int
}

// Read returns the next part of the log. It measures the memory in use at
// every tenth of it.
func (m *millionLines) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if m.rest == "" {
			if m.next == 1_000_000 {
				if n == 0 {
					return 0, io.EOF
				}
				break
			}
			m.rest = strings.Replace(m.lines[m.next%10], "consumer-000", fmt.Sprintf("consumer-%03d", m.next/10%1000), 1)
			m.next++
			if m.next%100_000 == 0 {
				m.peak = max(m.peak, heapInUse())
				m.probes++
			}
		}
		c := copy(p[n:], m.rest)
		n, m.rest = n+c, m.rest[c:]
	}
	return n, nil
}

// heapInUse returns how much memory is reachable.
func heapInUse() uint64 {
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return s.HeapAlloc
}

// TestReadMillionLines: the memory of a run is bounded by its rows and not
// by its log.
func TestReadMillionLines(t *testing.T) {
	const access = `{"msg":"access","status":200,"consumer":"consumer-000"`
	src := &millionLines{}
	for i := range src.lines {
		switch {
		case i < 2:
			src.lines[i] = access + aiMember(call(t, 2000, 512, "0.01368")) + "}\n"
		case i < 5:
			src.lines[i] = access + "}\n"
		default:
			src.lines[i] = `{"msg":"upstream endpoint is unhealthy"}` + "\n"
		}
	}
	before := heapInUse()
	log, totals := &accessLog{}, newTotals("consumer")
	if err := log.read(t.Context(), "access.log", src, totals.add); err != nil {
		t.Fatal(err)
	}
	if totals.requests != 200_000 || log.skipped != 500_000 || log.damaged != 0 || len(totals.rows()) != 1000 {
		t.Errorf("read %d requests of %d Consumers, skipped %d lines and found %d damaged", totals.requests, len(totals.rows()), log.skipped, log.damaged)
	}
	if got, want := totals.currency("USD").Cost, "2736"; got != want {
		t.Errorf("200,000 requests at 0.01368 cost %s, want %s", got, want)
	}
	if src.probes != 10 || src.peak > before+2<<20 {
		t.Errorf("reading a million lines takes %d KiB where %d KiB were in use before it, at one of %d probes; want at most 2 MiB more",
			src.peak>>10, before>>10, src.probes)
	}
}

// FuzzReadLine: a line that is valid JSON is never damaged for its syntax,
// and reading any line at once and byte by byte is the same.
func FuzzReadLine(f *testing.F) {
	line := consumerLine("acme", call(f, 2000, 512, "0.01368"))
	for _, s := range []string{
		line, processLine, otlpBatch(otlpRecord(f, line, eventName), otlpRecord(f, processLine, "")), line[:100], `{}`, `{"msg":"access","ai":[]}`,
		`{"msg":"access","a":[1,-2.5e+3,true,false,null,{"b":"\u00e9\\\/"}]}`, `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{}]}]}]}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, line string) {
		line, _, _ = strings.Cut(line, "\n")
		log := &accessLog{}
		if err := log.read(t.Context(), "f", strings.NewReader(line), func(*accessRecord) {}); err != nil {
			t.Skip("no text")
		}
		if log.damaged > 0 && log.first.Error() == "f:1: "+errBroken.Error() && json.Valid([]byte(strings.TrimPrefix(line, "\ufeff"))) {
			t.Errorf("a valid line is damaged: %s", line)
		}
		slow := &accessLog{}
		if err := slow.read(t.Context(), "f", iotest.OneByteReader(strings.NewReader(line)), func(*accessRecord) {}); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(slow.skipped, slow.damaged, slow.first) != fmt.Sprint(log.skipped, log.damaged, log.first) {
			t.Errorf("read byte by byte the line gives %d, %d, %v, at once %d, %d, %v", slow.skipped, slow.damaged, slow.first, log.skipped, log.damaged, log.first)
		}
	})
}
