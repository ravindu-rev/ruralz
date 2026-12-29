// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// costLog is an access log of what ruralz ai cost has to tell apart: two
// Consumers and requests without one, two currencies and models without a
// price, attempts that failed or lost their usage, and calls that used
// nothing.
func costLog(t testing.TB) string {
	t.Helper()
	const acme, globex = `,"consumer":"acme","tier":"gold"`, `,"consumer":"globex","tier":"silver"`
	line := func(who, route string, calls ...usage.Record) string {
		return strings.Replace(accessLine(who, aiMember(calls...)), `"route":"chat"`, `"route":"`+route+`"`, 1)
	}
	return strings.Join([]string{
		line(acme, "chat", call(t, 2000, 512, "0.01368")),
		// The first candidate failed, and the second one was billed for more
		// than its prices cover.
		line(acme, "chat", usage.Record{AIModel: "support-chat", Cache: usage.CacheMiss, Attempts: []usage.Attempt{
			{Candidate: "backup", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementFailed},
			{
				Candidate: "primary", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
				Usage:    ai.Usage{Input: 1000, CacheRead: 5000, CacheWrite: 100, ExtendedCacheWrite: 10, Output: 300, Reasoning: 50, WebSearches: 2, WebFetches: 1},
				Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, "0.029435"), Approximate: true,
			},
		}}),
		// Two ai steps, a fallback after a lost answer, and a moderation
		// call without a price.
		line(globex, "digest",
			usage.Record{Step: "summary", AIModel: "summarizer", Attempts: []usage.Attempt{
				{
					Candidate: "eu", Provider: "mistral-eu", Model: "mistral-small-latest", Settlement: usage.SettlementInterrupted,
					Usage: ai.Usage{Input: 700}, Currency: "EUR", PricingVersion: "v3", Cost: cost(t, "0.00007"),
				},
				{
					Candidate: "us", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
					Usage: ai.Usage{Input: 700, Output: 90}, Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, "0.00345"),
				},
			}},
			call(t, 100, 10, "0.00045"),
			usage.Record{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 12}}}},
		),
		// A request without a Consumer, of a model without a price.
		line("", "chat", usage.Record{AIModel: "support-chat", Attempts: []usage.Attempt{
			{Candidate: "local", Provider: "ollama", Model: "llama3.2", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 30, Output: 5}},
		}}),
		// Requests that used nothing: a hit in the Semantic Cache, one whose
		// attempts all failed, and a call that is free of charge.
		line(acme, "chat", usage.Record{AIModel: "support-chat", Cache: usage.CacheHit}),
		line(acme, "chat", usage.Record{AIModel: "support-chat", Attempts: []usage.Attempt{{Provider: "ollama", Model: "llama3.2", Settlement: usage.SettlementFailed}}}),
		line(acme, "chat", usage.Record{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported}}}),
	}, "\n") + "\n"
}

// costTable is the table of costLog.
const costTable = `CURRENCY  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       1         700    0           0            0       1              0.00007  no

CURRENCY  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       3         3800   5000        110          912     0              0.047015  yes

CURRENCY  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         2         42     0           0            5       0              -     -
`

// costCSV is the CSV form of costLog by provider.
const costCSV = `provider,currency,cost,approximate,requests,usageMissing,inputTokens,cacheReadInputTokens,cacheWriteInputTokens,extendedCacheWriteInputTokens,outputTokens,reasoningTokens,webSearches,webFetches
mistral-eu,EUR,0.00007,false,1,1,700,0,0,0,0,0,0,0
anthropic-prod,USD,0.047015,true,3,0,3800,5000,100,10,912,50,2,1
ollama,,,false,1,0,30,0,0,0,5,0,0,0
openai-prod,,,false,1,0,12,0,0,0,0,0,0,0
`

// TestCostFormats prints a log in every output format, with and without
// --group-by: one table per currency, the usage of models without a price
// last, and as JSON and CSV one row for each with every count.
func TestCostFormats(t *testing.T) {
	path := writeFile(t, "access.log", costLog(t))
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"the default", nil, costTable},
		{"text", []string{"--output", "text"}, costTable},
		{"csv", []string{"--output", "csv"}, `currency,cost,approximate,requests,usageMissing,inputTokens,cacheReadInputTokens,cacheWriteInputTokens,extendedCacheWriteInputTokens,outputTokens,reasoningTokens,webSearches,webFetches
EUR,0.00007,false,1,1,700,0,0,0,0,0,0,0
USD,0.047015,true,3,0,3800,5000,100,10,912,50,2,1
,,false,2,0,42,0,0,0,5,0,0,0
`},
		{"csv by provider", []string{"--output=csv", "--group-by=provider"}, costCSV},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run(t, nil, append([]string{"ai", "cost", path}, tt.args...)...).want(t, tt.name, command.ExitOK, tt.want, "")
		})
	}
	for name, args := range map[string][]string{
		"cost.json":             {"--output", "json"},
		"cost-by-consumer.json": {"--output", "json", "--group-by", "consumer"},
	} {
		t.Run(name, func(t *testing.T) {
			r := run(t, nil, append([]string{"ai", "cost", path}, args...)...)
			r.want(t, name, command.ExitOK, golden(t, name, r.stdout), "")
			if !json.Valid([]byte(r.stdout)) {
				t.Errorf("the output is no JSON: %s", r.stdout)
			}
		})
	}
}

// TestCostGroupBy: every value of --group-by splits each currency by the
// name that the access record, the model call or the attempt has, counts a
// request once in every row and once in the total, and puts usage without
// the name in a row of its own.
func TestCostGroupBy(t *testing.T) {
	path := writeFile(t, "access.log", costLog(t))
	for value, want := range map[string]string{
		"consumer": `CURRENCY  CONSUMER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       globex    1         700    0           0            0       1              0.00007  no
EUR       TOTAL     1         700    0           0            0       1              0.00007  no

CURRENCY  CONSUMER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       acme      2         3000   5000        110          812     0              0.043115  yes
USD       globex    1         800    0           0            100     0              0.0039    no
USD       TOTAL     3         3800   5000        110          912     0              0.047015  yes

CURRENCY  CONSUMER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         globex    1         12     0           0            0       0              -     -
-         -         1         30     0           0            5       0              -     -
-         TOTAL     2         42     0           0            5       0              -     -
`,
		"tier": `CURRENCY  TIER    REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       silver  1         700    0           0            0       1              0.00007  no
EUR       TOTAL   1         700    0           0            0       1              0.00007  no

CURRENCY  TIER    REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       gold    2         3000   5000        110          812     0              0.043115  yes
USD       silver  1         800    0           0            100     0              0.0039    no
USD       TOTAL   3         3800   5000        110          912     0              0.047015  yes

CURRENCY  TIER    REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         silver  1         12     0           0            0       0              -     -
-         -       1         30     0           0            5       0              -     -
-         TOTAL   2         42     0           0            5       0              -     -
`,
		"route": `CURRENCY  ROUTE   REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       digest  1         700    0           0            0       1              0.00007  no
EUR       TOTAL   1         700    0           0            0       1              0.00007  no

CURRENCY  ROUTE   REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       chat    2         3000   5000        110          812     0              0.043115  yes
USD       digest  1         800    0           0            100     0              0.0039    no
USD       TOTAL   3         3800   5000        110          912     0              0.047015  yes

CURRENCY  ROUTE   REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         chat    1         30     0           0            5       0              -     -
-         digest  1         12     0           0            0       0              -     -
-         TOTAL   2         42     0           0            5       0              -     -
`,
		"aimodel": `CURRENCY  AIMODEL     REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       summarizer  1         700    0           0            0       1              0.00007  no
EUR       TOTAL       1         700    0           0            0       1              0.00007  no

CURRENCY  AIMODEL       REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       summarizer    1         700    0           0            90      0              0.00345   no
USD       support-chat  3         3100   5000        110          822     0              0.043565  yes
USD       TOTAL         3         3800   5000        110          912     0              0.047015  yes

CURRENCY  AIMODEL       REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         support-chat  1         30     0           0            5       0              -     -
-         -             1         12     0           0            0       0              -     -
-         TOTAL         2         42     0           0            5       0              -     -
`,
		"provider": `CURRENCY  PROVIDER    REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
EUR       mistral-eu  1         700    0           0            0       1              0.00007  no
EUR       TOTAL       1         700    0           0            0       1              0.00007  no

CURRENCY  PROVIDER        REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST      APPROXIMATE
USD       anthropic-prod  3         3800   5000        110          912     0              0.047015  yes
USD       TOTAL           3         3800   5000        110          912     0              0.047015  yes

CURRENCY  PROVIDER     REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         ollama       1         30     0           0            5       0              -     -
-         openai-prod  1         12     0           0            0       0              -     -
-         TOTAL        2         42     0           0            5       0              -     -
`,
	} {
		t.Run(value, func(t *testing.T) {
			run(t, nil, "ai", "cost", "--group-by", value, path).want(t, "--group-by "+value, command.ExitOK, want, "")
		})
	}
}

// TestCostSources reads any number of files, and standard input without
// one or by its name -, each with the lines of a Node's output, of a
// kubelet's log file, of the Collector's file exporter or of several of them,
// compressed with gzip or not, which its content tells and not its name.
func TestCostSources(t *testing.T) {
	log := costLog(t)
	lines := strings.SplitAfter(log, "\n")
	first, rest := writeFile(t, "first.log", strings.Join(lines[:2], "")), strings.Join(lines[2:], "")
	var records []string
	for line := range strings.Lines(rest) {
		records = append(records, otlpRecord(t, line, eventName))
	}
	exported := otlpBatch(records[:2]...) + "\n" + otlpBatch(records[2:]...) + "\n"
	// The first two records are whole in the kubelet's file, and the others in
	// parts.
	kept := tagged("stdout", "F", strings.TrimSuffix(lines[0], "\n")) + tagged("stdout", "F", strings.TrimSuffix(lines[1], "\n"))
	for line := range strings.Lines(rest) {
		kept += strings.Join(inParts("stdout", strings.TrimSuffix(line, "\n"), 300), "")
	}
	for _, tt := range []struct {
		name, stdin string
		args        []string
	}{
		{"one file", "not read", []string{writeFile(t, "access.log", log)}},
		{"two files", "not read", []string{first, writeFile(t, "rest.log", rest)}},
		{"standard input", log, nil},
		{"a batch per line", "not read", []string{writeFile(t, "otlp.json", exported), first}},
		{"both on standard input", strings.Join(lines[:2], "") + exported, nil},
		{"standard input by its name", log, []string{"-"}},
		{"standard input after a file", rest, []string{first, "-"}},
		{"standard input before a file", rest, []string{"-", first}},
		{"a compressed file", "not read", []string{writeFile(t, "access.log.gz", gzipped(t, log))}},
		{"a compressed file with another name", "not read", []string{writeFile(t, "access.log", gzipped(t, log))}},
		{"a plain file with the name of a compressed one", "not read", []string{writeFile(t, "access.log.gz", log)}},
		{"a compressed file and a plain one", "not read", []string{writeFile(t, "rest.log.1.gz", gzipped(t, rest)), first}},
		{"compressed files joined into one", "not read", []string{writeFile(t, "access.log.gz", gzipped(t, log[:1000])+gzipped(t, "")+gzipped(t, log[1000:]))}},
		{"a compressed file with a byte order mark", "not read", []string{writeFile(t, "access.log.gz", gzipped(t, "\ufeff"+log))}},
		{"a compressed batch per line", "not read", []string{first, writeFile(t, "otlp.json.gz", gzipped(t, exported))}},
		{"compressed standard input", gzipped(t, log), nil},
		{"compressed standard input by its name", gzipped(t, rest), []string{"-", first}},
		{"a kubelet's file", "not read", []string{writeFile(t, "0.log", kept)}},
		{"a compressed kubelet's file", "not read", []string{writeFile(t, "0.log.20261226-120000.gz", gzipped(t, kept))}},
		{"a kubelet's file on standard input", kept, nil},
		{"a compressed kubelet's file on standard input", gzipped(t, kept), []string{"-"}},
		{"a kubelet's file that ends in plain lines", tagged("stdout", "F", strings.TrimSuffix(lines[0], "\n")) + strings.Join(lines[1:], ""), nil},
		{"a kubelet's file and a plain one", "not read", []string{writeFile(t, "0.log", kept[:strings.Index(kept, "\n")+1]), writeFile(t, "rest.log", strings.Join(lines[1:], ""))}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := runWith(t, Options{Stdin: strings.NewReader(tt.stdin)}, nil, append([]string{"ai", "cost"}, tt.args...)...)
			r.want(t, tt.name, command.ExitOK, costTable, "")
		})
	}
}

// TestCostNone prints a header alone, or an empty array, for a log in which
// no request used a provider, and says on standard error why that may be.
func TestCostNone(t *testing.T) {
	const table = "CURRENCY  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE\n"
	const grouped = "CURRENCY  TIER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE\n"
	columns, _, _ := strings.Cut(costCSV, "\n")
	for _, tt := range []struct {
		name, log, stderr string
	}{
		{"an empty log", "", ""},
		{"requests without usage", accessLine("", "") + "\n" + accessLine("", `,"ai":[]`) + "\n", ""},
		{"a compressed log without a line", gzipped(t, ""), ""},
		{"a line of another kind", processLine + "\n", "skipped 1 line or record of another kind\n"},
		{"lines of another kind", processLine + "\ntext\n", "skipped 2 lines or records of another kind\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, "access.log", tt.log)
			run(t, nil, "ai", "cost", path).want(t, "text", command.ExitOK, table, tt.stderr)
			run(t, nil, "ai", "cost", path, "--group-by", "tier").want(t, "text by tier", command.ExitOK, grouped, tt.stderr)
			run(t, nil, "ai", "cost", path, "--output", "json").want(t, "json", command.ExitOK, "[]\n", tt.stderr)
			run(t, nil, "ai", "cost", path, "--output", "csv", "--group-by", "provider").want(t, "csv", command.ExitOK, columns+"\n", tt.stderr)
		})
	}
}

// TestCostDamaged leaves out what cannot be read, adds up the rest, names
// the first damaged record by its file and line, and still exits 0.
func TestCostDamaged(t *testing.T) {
	good := costLog(t)
	damaged := strings.Replace(consumerLine("acme", call(t, 1, 1, "7")), `"cost":"7"`, `"cost":"hunter2"`, 1)
	first, second := writeFile(t, "first.log", good), writeFile(t, "second.log", processLine+"\n"+damaged+"\n")
	run(t, nil, "ai", "cost", first, second).want(t, "one damaged record", command.ExitOK, costTable,
		"warning: left out 1 damaged line or record, the first at "+second+":2: ai[0].attempts[0].cost: it is not a decimal number\n"+
			"skipped 1 line or record of another kind\n")
	r := runWith(t, Options{Stdin: strings.NewReader(good + good[:strings.Index(good, "\n")-9] + "\n" + damaged)}, nil, "ai", "cost")
	r.want(t, "two damaged records", command.ExitOK, costTable,
		"warning: left out 2 damaged lines or records, the first at standard input:8: it is not valid JSON\n")
}

// TestCostCut: usage whose name a Node cut out of a long record, or which it
// added up over several AIProviders, is in the row without a name, and a
// warning says so. The start of a name is never taken for the name.
func TestCostCut(t *testing.T) {
	cut := func(members string) string {
		return strings.Replace(consumerLine("acme", call(t, 10, 1, "0.5")), `,"status"`, `,"truncated":[`+members+`],"status"`, 1)
	}
	model := call(t, 10, 1, "0.5")
	model.AIModel = strings.Repeat("m", 200)
	// The first two attempts of this call do not fit.
	long := call(t, 10, 1, "0.5")
	long.Attempts = slices.Repeat(long.Attempts, 2)
	long.Attempts[0].Model = strings.Repeat("m", 2000)
	whole := consumerLine("acme", call(t, 10, 1, "0.5"))
	const without = `USD       -         1         10     0           0            1       0              0.5   no`
	for _, tt := range []struct {
		name, by, line, what string
	}{
		{"the Consumer", "consumer", cut(`"path","consumer"`), "Consumer"},
		{"the Tier", "tier", cut(`"tier"`), "Tier"},
		{"the Route", "route", cut(`"route"`), "Route"},
		{"the AIModel", "aimodel", consumerLine("acme", model), "AIModel"},
		{"the AIProvider of a sum", "provider", consumerLine("acme", long), "AIProvider"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := run(t, nil, "ai", "cost", "--group-by", tt.by, writeFile(t, "access.log", whole+"\n"+tt.line+"\n"))
			warning := "warning: a Node cut the " + tt.what + " out of 1 access record for length; that usage is in the row without one\n"
			found := false
			for line := range strings.Lines(r.stdout) {
				found = found || slices.Equal(strings.Fields(line), strings.Fields(without))
			}
			if r.code != command.ExitOK || r.stderr != warning || !found {
				t.Errorf("exit %d\n%s\nstderr %q, want a row without a name and %q", r.code, r.stdout, r.stderr, warning)
			}
		})
	}
	// Another member may be cut without a word.
	r := run(t, nil, "ai", "cost", "--group-by", "tier", writeFile(t, "access.log", cut(`"path","consumer"`)))
	if r.code != command.ExitOK || r.stderr != "" || !strings.Contains(r.stdout, "gold") {
		t.Errorf("a record with a cut path = exit %d\n%s\nstderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestCostUnreadable exits 2 for a log that cannot be read, without totals,
// and before it reads any log when a name stands for none.
func TestCostUnreadable(t *testing.T) {
	good, dir := writeFile(t, "access.log", costLog(t)), t.TempDir()
	missing := filepath.Join(dir, "missing.log")
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"a missing file", []string{good, missing}, "cannot read " + missing + ": "},
		{"a directory", []string{good, dir}, "cannot read " + dir + ": it is a directory\n"},
		{"gzip of gzip", []string{good, writeFile(t, "a.gz", gzipped(t, gzipped(t, costLog(t))))}, ": it is compressed with gzip twice: decompress it first\n"},
		{"zstd", []string{writeFile(t, "a.zst", "\x28\xb5\x2f\xfd\x04\x00")}, ": it is compressed with zstd: decompress it first\n"},
		{"gzip of zstd", []string{writeFile(t, "a.gz", gzipped(t, "\x28\xb5\x2f\xfd\x04\x00"))}, ": it is compressed with zstd: decompress it first\n"},
		{"zstd of the Collector", []string{writeFile(t, "a.json", "\x00\x00\x01\x7f\x28\xb5\x2f\xfd\x04\x00")}, ": it is compressed with zstd: decompress it first\n"},
		{"UTF-16, little-endian", []string{writeFile(t, "a.log", "\xff\xfe{\x00")}, ": it is UTF-16 text: convert it to UTF-8 first\n"},
		{"UTF-16, big-endian", []string{writeFile(t, "a.log", "\xfe\xff\x00{")}, ": it is UTF-16 text: convert it to UTF-8 first\n"},
		{"UTF-16, compressed", []string{writeFile(t, "a.gz", gzipped(t, "\xff\xfe{\x00"))}, ": it is UTF-16 text: convert it to UTF-8 first\n"},
		{"OTLP as protobuf", []string{writeFile(t, "a.pb", "\x00\x00\x01\x7f\x0a\x05\x12\x03\x01")}, ": it is binary, not lines of JSON\n"},
		{"OTLP as protobuf, compressed", []string{writeFile(t, "a.gz", gzipped(t, "\x00\x00\x01\x7f\x0a\x05\x12\x03\x01"))}, ": it is binary, not lines of JSON\n"},
		{"a tar archive", []string{writeFile(t, "a.tar", archived(t, "access.log", costLog(t)))}, ": it is a tar archive: unpack it first\n"},
		{"a tar archive of a short name", []string{writeFile(t, "a.tar", archived(t, "a", costLog(t)))}, ": it is a tar archive: unpack it first\n"},
		{"a compressed tar archive", []string{good, writeFile(t, "a.tar.gz", gzipped(t, archived(t, "access.log", costLog(t))))}, ": it is a tar archive: unpack it first\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := run(t, nil, append([]string{"ai", "cost"}, tt.args...)...)
			if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz ai cost: cannot read ") || !strings.Contains(r.stderr, tt.want) || strings.Count(r.stderr, "\n") != 1 {
				t.Errorf("exit %d, stdout %q, stderr %q, want exit 2 and %q", r.code, r.stdout, r.stderr, tt.want)
			}
		})
	}
	broken := iotest.TimeoutReader(iotest.HalfReader(strings.NewReader(strings.Repeat(costLog(t), 100))))
	runWith(t, Options{Stdin: broken}, nil, "ai", "cost").want(t, "a read that fails", command.ExitNoResult, "",
		"ruralz ai cost: cannot read standard input: timeout\n")
	runWith(t, Options{Stdin: iotest.ErrReader(errFull)}, nil, "ai", "cost").want(t, "a first read that fails", command.ExitNoResult, "",
		"ruralz ai cost: cannot read standard input: no space left on device\n")
}

// TestCostUnwritten exits 2 when the totals cannot be written.
func TestCostUnwritten(t *testing.T) {
	path := writeFile(t, "access.log", costLog(t))
	for _, format := range []string{"text", "json", "csv"} {
		runTo(t, Options{}, full{}, nil, "ai", "cost", "--output", format, path).want(t, format, command.ExitNoResult, "",
			"ruralz ai cost: write standard output: no space left on device\n")
	}
}

// TestCostEnds stops reading once the command is interrupted, and prints no
// totals of half a log.
func TestCostEnds(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	log := strings.NewReader(strings.Repeat(costLog(t), 1000))
	reads := 0
	src := readerFunc(func(p []byte) (int, error) {
		if reads++; reads == 2 {
			cancel(command.Interrupted{Signal: os.Interrupt})
		}
		return log.Read(p)
	})
	var out, errOut strings.Builder
	specs := command.Serve(Specs(Options{Stdin: src}), milestone.Preview())
	code := command.Execute(ctx, command.NewIO(&out, &errOut, nil, epoch, "linux"), "ruralz", specs, []string{"ai", "cost"})
	if code != command.ExitInterrupted || out.String() != "" || reads != 2 {
		t.Errorf("an interrupted run = exit %d after %d reads, stdout %q, stderr %q", code, reads, out.String(), errOut.String())
	}
}

// TestCostUsage refuses what is no log and values the flags do not have.
func TestCostUsage(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"standard input twice", []string{"-", "-"}, "only one FILE can be -, since standard input is read to its end"},
		{"another group", []string{"--group-by", "model"}, `unsupported --group-by "model" (want consumer, tier, route, aimodel or provider)`},
		{"an empty group", []string{"--group-by="}, `unsupported --group-by "" (want consumer, tier, route, aimodel or provider)`},
		{"another output format", []string{"--output", "yaml"}, `unsupported --output "yaml" (want text, json or csv)`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runWith(t, Options{Stdin: iotest.ErrReader(errFull)}, nil, append([]string{"ai", "cost"}, tt.args...)...).want(t, tt.name, command.ExitNoResult, "",
				"ruralz ai cost: "+tt.want+"\nRun 'ruralz ai cost --help' for usage.\n")
		})
	}
}

// TestCostNames: a name of the log keeps a table and a CSV row on one line
// and drives no terminal, and JSON carries it as the log has it.
func TestCostNames(t *testing.T) {
	const name = "a\tb, \"c\"\x1b[31m\u202e"
	line := accessLine(`,"tier":"a\tb, \"c\"\u001b[31m\u202e"`, aiMember(call(t, 10, 1, "0.5")))
	path := writeFile(t, "access.log", line)
	r := run(t, nil, "ai", "cost", "--group-by", "tier", path)
	if want := "\nUSD       a b, \"c\"\ufffd[31m\ufffd  1 "; r.code != command.ExitOK || !strings.Contains(r.stdout, want) {
		t.Errorf("text = exit %d\n%q\nwant %q in it", r.code, r.stdout, want)
	}
	r = run(t, nil, "ai", "cost", "--group-by", "tier", "--output", "csv", path)
	if want := "\n\"a\ufffdb, \"\"c\"\"\ufffd[31m\ufffd\",USD,0.5,"; r.code != command.ExitOK || !strings.Contains(r.stdout, want) {
		t.Errorf("csv = exit %d\n%q\nwant %q in it", r.code, r.stdout, want)
	}
	r = run(t, nil, "ai", "cost", "--group-by", "tier", "--output", "json", path)
	var rows []struct{ Tier string }
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 || rows[0].Tier != name {
		t.Errorf("json holds %+v, %v, want the name %q", rows, err, name)
	}
}

// TestCostCSVNames: whoever chose a name of the log, as the claim of a token
// that gives a Tier, puts no formula into the spreadsheet of the operator who
// opens the CSV file, and starts no cell. JSON and the table have the name as
// the log has it.
func TestCostCSVNames(t *testing.T) {
	for _, tt := range []struct{ name, tier, cell string }{
		{"an equals sign", "=1+1", `"'=1+1"`},
		{"a plus sign", "+1", `"'+1"`},
		{"a hyphen", "-1", `"'-1"`},
		{"an at sign", "@SUM(1)", `"'@SUM(1)"`},
		{"a space before an equals sign", " =1+1", `"' =1+1"`},
		{"other white space before an at sign", "\u00a0\u3000@SUM(1)", "\"'\u00a0\u3000@SUM(1)\""},
		{"a full-width equals sign", "\uff1d1", "\"'\uff1d1\""},
		{"a full-width plus sign", "\uff0b1", "\"'\uff0b1\""},
		{"a full-width hyphen", "\uff0d1", "\"'\uff0d1\""},
		{"a full-width at sign", "\uff20SUM(1)", "\"'\uff20SUM(1)\""},
		{"a formula with quotes and a comma", `=HYPERLINK("https://a.example","open")`, `"'=HYPERLINK(""https://a.example"",""open"")"`},
		{"a tab before an equals sign", "\t=1+1", "\"\ufffd=1+1\""},
		{"a quote, a comma and a line break", "a \"b\", c\r\n=1+1", "\"a \"\"b\"\", c\ufffd\ufffd=1+1\""},
		{"a semicolon", "a;=1+1", `"a;=1+1"`},
		{"an equals sign within", "a=b", `"a=b"`},
		{"a hyphen within", "eu-gold_2.1", "eu-gold_2.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tier, err := json.Marshal(tt.tier)
			if err != nil {
				t.Fatal(err)
			}
			path := writeFile(t, "access.log", accessLine(`,"tier":`+string(tier), aiMember(call(t, 10, 1, "0.5"))))
			r := run(t, nil, "ai", "cost", "--group-by", "tier", "--output", "csv", path)
			if want := "\n" + tt.cell + ",USD,0.5,false,1,0,10,0,0,0,1,0,0,0\n"; r.code != command.ExitOK || !strings.HasSuffix(r.stdout, want) {
				t.Errorf("csv = exit %d\n%q\nwant %q at its end", r.code, r.stdout, want)
			}
			if rows, err := csv.NewReader(strings.NewReader(r.stdout)).ReadAll(); err != nil || len(rows) != 2 {
				t.Errorf("a reader of CSV gets %q, %v, want the header and one row", rows, err)
			}
			r = run(t, nil, "ai", "cost", "--group-by", "tier", "--output", "json", path)
			var rows []struct{ Tier string }
			if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 || rows[0].Tier != tt.tier {
				t.Errorf("json holds %+v, %v, want the name %q", rows, err, tt.tier)
			}
			r = run(t, nil, "ai", "cost", "--group-by", "tier", path)
			if want := "\nUSD       " + cell(tt.tier) + "  "; r.code != command.ExitOK || !strings.Contains(r.stdout, want) {
				t.Errorf("text = exit %d\n%q\nwant %q in it", r.code, r.stdout, want)
			}
		})
	}
	// Every name that a row can have goes the same way.
	formula := call(t, 10, 1, "0.5")
	formula.AIModel, formula.Attempts[0].Provider = "=1+1", "=1+1"
	line := strings.Replace(consumerLine("=1+1", formula), `"tier":"gold"`, `"tier":"=1+1"`, 1)
	path := writeFile(t, "access.log", strings.Replace(line, `"route":"chat"`, `"route":"=1+1"`, 1))
	for _, g := range groupings() {
		r := run(t, nil, "ai", "cost", "--group-by", g.value, "--output", "csv", path)
		if want := "\n\"'=1+1\",USD,0.5,"; r.code != command.ExitOK || !strings.Contains(r.stdout, want) {
			t.Errorf("by %s = exit %d\n%q\nwant %q in it", g.value, r.code, r.stdout, want)
		}
	}
}

// TestCostExact: amounts add up without rounding, whatever decimals they
// have, and no count is too large.
func TestCostExact(t *testing.T) {
	const most = jsonval.MaxSafeInteger
	var log strings.Builder
	for range 1025 {
		log.WriteString(consumerLine("acme", call(t, most, 1, "0.1")) + "\n")
	}
	log.WriteString(consumerLine("acme", call(t, 1, 1, "0.000000000000000000000000000001")) + "\n")
	log.WriteString(consumerLine("acme", call(t, 1, 1, "123456789012345678901234567890")) + "\n")
	r := runWith(t, Options{Stdin: strings.NewReader(log.String())}, nil, "ai", "cost", "--output", "csv")
	// 1025 x (2^53 - 1) + 2 passes 2^63.
	if want := "\nUSD,123456789012345678901234567992.500000000000000000000000000001,false,1027,0,9232379236109515777,0,"; !strings.Contains(r.stdout, want) {
		t.Errorf("the totals are\n%s\nwant %q in them", r.stdout, want)
	}
}

// TestCostMilestone: the release does not serve ruralz ai cost before the AI
// gateway track exits, and a build that serves it lists it in the help of
// its noun.
func TestCostMilestone(t *testing.T) {
	var out, errOut strings.Builder
	specs := command.Serve(Specs(Options{}), milestone.Serving{Release: 2})
	code := command.Execute(t.Context(), command.NewIO(&out, &errOut, nil, epoch, "linux"), "ruralz", specs, []string{"ai", "cost"})
	if code != command.ExitNoResult || out.String() != "" || errOut.String() != "ruralz ai cost is Planned (M3: AI gateway) and not in this build\n" {
		t.Errorf("before the track exits = exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if r := run(t, nil, "ai", "--help"); r.code != command.ExitOK || !strings.Contains(r.stdout, "  cost       Cost attribution from provider-reported usage\n") {
		t.Errorf("ruralz ai --help = exit %d, %q", r.code, r.stdout)
	}
}
