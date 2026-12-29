// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// tagged is a line of a kubelet's log file: text of the stream name with tag
// before it.
func tagged(name, tag, text string) string {
	return "2026-12-26T12:00:00.123456789Z " + name + " " + tag + " " + text + "\n"
}

// inParts is text as a container runtime writes it that splits lines after
// every size bytes.
func inParts(name, text string, size int) []string {
	var lines []string
	for ; len(text) > size; text = text[size:] {
		lines = append(lines, tagged(name, "P", text[:size]))
	}
	return append(lines, tagged(name, "F", text))
}

// alternate are the lines of a and b in turn, up to the end of the longer.
func alternate(a, b []string) string {
	var s strings.Builder
	for i := range max(len(a), len(b)) {
		for _, lines := range [][]string{a, b} {
			if i < len(lines) {
				s.WriteString(lines[i])
			}
		}
	}
	return s.String()
}

// TestReadKubelet: a record is read from a kubelet's log file, whole or in
// parts, with the same content as from its own line, whatever comes between
// the parts.
func TestReadKubelet(t *testing.T) {
	line := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	records, _ := readAll(t, strings.NewReader(line))
	want := records[0]
	head, tail, third := line[:100], line[100:], len(line)/3
	batch := otlpBatch(otlpRecord(t, line, eventName), otlpRecord(t, processLine, ""), otlpRecord(t, line, ""))
	for _, tt := range []struct {
		name, log string
		records   int
		skipped   int64
	}{
		{"a whole line", tagged("stdout", "F", line), 1, 0},
		{"a whole line of standard error", tagged("stderr", "F", line), 1, 0},
		{"two parts", tagged("stdout", "P", head) + tagged("stdout", "F", tail), 1, 0},
		{"three parts", tagged("stdout", "P", line[:third]) + tagged("stdout", "P", line[third:2*third]) + tagged("stdout", "F", line[2*third:]), 1, 0},
		{"many parts", strings.Join(inParts("stdout", line, 7), ""), 1, 0},
		{"a part per byte", strings.Join(inParts("stdout", line, 1), ""), 1, 0},
		{"an empty first part", tagged("stdout", "P", "") + tagged("stdout", "F", line), 1, 0},
		{"an empty part within", tagged("stdout", "P", head) + tagged("stdout", "P", "") + tagged("stdout", "F", tail), 1, 0},
		{"an empty last part", tagged("stdout", "P", line) + tagged("stdout", "F", ""), 1, 0},
		{"an empty last part without a space", tagged("stdout", "P", line) + strings.TrimSuffix(tagged("stdout", "F", ""), " \n") + "\n", 1, 0},
		{"records one after another", strings.Repeat(tagged("stdout", "P", head)+tagged("stdout", "F", tail)+tagged("stdout", "F", line), 3), 6, 0},
		{"the parts of both streams in turn", alternate(inParts("stdout", line, 10), inParts("stderr", line, 25)), 2, 0},
		{"a line of the other stream within", tagged("stdout", "P", head) + tagged("stderr", "F", line) + tagged("stdout", "F", tail), 2, 0},
		{"a line in parts within one of the other stream", tagged("stdout", "P", head) + strings.Join(inParts("stderr", processLine, 50), "") + tagged("stdout", "F", tail), 1, 1},
		{"plain lines within", tagged("stdout", "P", head) + line + "\n" + processLine + "\n\n" + tagged("stdout", "F", tail), 2, 1},
		{"plain lines around", line + "\n" + strings.Join(inParts("stdout", line, 300), "") + line, 3, 0},
		{"other tags", tagged("stdout", "P:a", head) + tagged("stdout", "P:b:c", tail[:9]) + tagged("stdout", "F:a", tail[9:]), 1, 0},
		{"other forms of the time", strings.NewReplacer("12:00:00.123456789Z stdout P", "12:00:00+02:00 stdout P", "12:00:00.123456789Z stdout F", "12:00:00.12-11:30 stdout F").
			Replace(tagged("stdout", "P", head) + tagged("stdout", "F", tail)), 1, 0},
		{"Windows line endings", strings.ReplaceAll(strings.Join(inParts("stdout", line, 40), "")+tagged("stdout", "F", ""), "\n", "\r\n"), 1, 0},
		{"no newline at the end", strings.TrimSuffix(tagged("stdout", "P", head)+tagged("stdout", "F", tail), "\n"), 1, 0},
		{"a byte order mark", "\ufeff" + tagged("stdout", "P", head) + tagged("stdout", "F", tail), 1, 0},
		{"white space around the record", tagged("stdout", "F", " \t"+line+" \t"), 1, 0},
		{"empty lines of the container", tagged("stdout", "F", "") + tagged("stderr", "F", " ") + tagged("stdout", "F", line), 1, 0},
		{"a process log", tagged("stdout", "F", processLine) + strings.Join(inParts("stdout", processLine, 20), "") + tagged("stderr", "F", "panic: text"), 0, 3},
		{"an OTLP batch in parts", strings.Join(inParts("stdout", batch, 100), ""), 2, 1},
		{"a last part that is missing", tagged("stdout", "P", head) + tagged("stdout", "P", tail), 1, 0},
		{"last parts of both streams that are missing", tagged("stdout", "P", line) + tagged("stderr", "P", line), 2, 0},
		{"a first part that is missing", tagged("stdout", "F", tail) + tagged("stdout", "F", line), 1, 1},
		{"first parts that are missing", tagged("stdout", "P", tail[:9]) + tagged("stdout", "F", tail[9:]) + tagged("stdout", "F", line), 1, 1},
		// These are no lines of a kubelet, so nothing of them is passed over.
		{"another stream", tagged("stdin", "F", line), 0, 1},
		{"another first tag", tagged("stdout", "T", line) + tagged("stdout", "f", line) + tagged("stdout", "", line) + tagged("stdout", "PF", line) + tagged("stdout", ":F", line), 0, 5},
		{"no tag", "2026-12-26T12:00:00.123456789Z stdout " + line + "\n", 0, 1},
		{"no stream", "2026-12-26T12:00:00.123456789Z F " + line + "\n", 0, 1},
		{"a time and nothing else", "2026-12-26T12:00:00.123456789Z\n2026-12-26T12:00:00.123456789Z " + line + "\n", 0, 2},
		{"another time", "2026-13-26T12:00:00Z stdout F " + line + "\n1798286400 stdout F " + line + "\n2026-12-26 12:00:00 stdout F " + line + "\n", 0, 3},
		{"other white space", strings.ReplaceAll(tagged("stdout", "F", ""), " ", "\t") + "2026-12-26T12:00:00Z  stdout F " + line + "\n", 0, 2},
		{"tags beyond any that there are", tagged("stdout", "F:"+strings.Repeat("a", 100), line), 0, 1},
	} {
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

// TestReadKubeletDamaged: a record in parts that cannot be read counts once,
// at the line of its first part, and the records around it are read. That is
// so too for one whose last part is missing at the end of the log, or missing
// before a record that no longer goes on with it.
func TestReadKubeletDamaged(t *testing.T) {
	good := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	broken := strings.Replace(good, `"status":200`, `"status":0200`, 1)
	head, _, _ := strings.Cut(good, "claude")
	const invalid = "it is not valid JSON"
	for _, tt := range []struct {
		name, log        string
		records          int
		damaged, skipped int64
		want             string
	}{
		{"a whole line", tagged("stdout", "F", good) + tagged("stdout", "F", broken) + tagged("stdout", "F", good), 2, 1, 0, "access.log:2: " + invalid},
		{"many parts", tagged("stdout", "F", good) + strings.Join(inParts("stdout", broken, 30), "") + tagged("stdout", "F", good), 2, 1, 0, "access.log:2: " + invalid},
		{"parts behind an empty one", tagged("stdout", "P", "") + strings.Join(inParts("stdout", broken, 100), ""), 0, 1, 0, "access.log:2: " + invalid},
		{"parts of both streams", tagged("stdout", "P", broken[:500]) + tagged("stderr", "P", good[:500]) + tagged("stdout", "F", broken[500:]) + tagged("stderr", "F", good[500:]), 1, 1, 0, "access.log:1: " + invalid},
		{"a Consumer that is no string", strings.Join(inParts("stdout", strings.Replace(good, `"acme"`, `7`, 1), 100), ""), 0, 1, 0, "access.log:1: consumer: it is not a string"},
		{"two records in one", tagged("stdout", "P", good) + tagged("stdout", "F", good), 0, 1, 0, "access.log:1: " + invalid},
		{"no last part", tagged("stdout", "F", good) + tagged("stdout", "P", head[:200]) + tagged("stdout", "P", head[200:]), 1, 1, 0, "access.log:2: " + invalid},
		{"no last parts of both streams", tagged("stderr", "P", head) + tagged("stdout", "P", head), 0, 2, 0, "access.log:2: " + invalid},
		{"no end of the last part", strings.TrimSuffix(tagged("stdout", "P", head[:200])+tagged("stdout", "F", head[200:]), "\n"), 0, 1, 0, "access.log:1: " + invalid},
		{"no end of the last prefix", tagged("stdout", "P", head) + "2026-12-26T12:00:00.12", 0, 1, 1, "access.log:1: " + invalid},
		{"no last part of another kind", tagged("stdout", "F", good) + tagged("stdout", "P", processLine[:50]), 1, 0, 1, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for how, src := range map[string]io.Reader{"at once": strings.NewReader(tt.log), "byte by byte": iotest.OneByteReader(strings.NewReader(tt.log))} {
				records, log := readAll(t, src)
				if len(records) != tt.records || log.damaged != tt.damaged || log.skipped != tt.skipped {
					t.Errorf("%s, read %d access records, %d damaged and %d skipped, want %d, %d and %d", how, len(records), log.damaged, log.skipped, tt.records, tt.damaged, tt.skipped)
				}
				if tt.want != "" && (log.first == nil || log.first.Error() != tt.want) || tt.want == "" && log.first != nil {
					t.Errorf("%s, the first damaged record is reported as\n%v\nwant\n%s", how, log.first, tt.want)
				}
			}
		})
	}
}

// TestReadKubeletWindow: the window that reads the log may cut the lines of a
// kubelet's file at any byte, of the prefix, the text and the line's end.
func TestReadKubeletWindow(t *testing.T) {
	line := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	records, _ := readAll(t, strings.NewReader(line))
	log := tagged("stderr", "F", line) + tagged("stdout", "P", line[:300]) + tagged("stderr", "P", line[:20]) + tagged("stdout", "F", line[300:]) + tagged("stderr", "F", line[20:])
	log = strings.ReplaceAll(log, "\n", "\r\n")
	for cut := range len(log) + 1 {
		before := strings.Repeat("x", windowBytes-cut-1) + "\n"
		got, l := readAll(t, strings.NewReader(before+log))
		if len(got) != 3 || !reflect.DeepEqual(got, slices.Repeat(records, 3)) || l.damaged != 0 || l.skipped != 1 {
			t.Fatalf("lines that the window cuts at byte %d are %+v, want three times %+v (%d damaged, %v)", cut, got, records[0], l.damaged, l.first)
		}
	}
}

// TestReadKubeletMemory: parts are read as they come. A line of 64 MiB in
// parts takes no more memory than a short one, on both streams at once.
func TestReadKubeletMemory(t *testing.T) {
	const partBytes, rounds = 16 << 10, 1 << 11
	line := consumerLine("acme", call(t, 2000, 512, "0.01368"))
	// Each round adds the same record to the batch of each stream, behind
	// members that the command does not read.
	record := otlpRecord(t, line, eventName)
	record = `{"other":"` + strings.Repeat("a", partBytes-len(record)-len(`{"other":"",`)) + `",` + record[1:] + `,`
	if len(record) != partBytes {
		t.Fatalf("a part has %d bytes, want %d", len(record), partBytes)
	}
	open, shut, _ := strings.Cut(otlpBatch("{}"), "{}")
	var peak uint64
	probes := 0
	parts := &again{part: tagged("stdout", "P", record) + tagged("stderr", "P", record), n: rounds, probe: func() {
		if probes++; probes%(rounds/8) == 0 {
			peak = max(peak, heapInUse())
		}
	}}
	src := io.MultiReader(strings.NewReader(tagged("stdout", "P", open)+tagged("stderr", "P", open)), parts,
		strings.NewReader(tagged("stdout", "F", "{}"+shut)+tagged("stderr", "F", "{}"+shut)))
	before := heapInUse()
	log, totals := &accessLog{}, newTotals("consumer")
	if err := log.read(t.Context(), "0.log", src, totals.add); err != nil {
		t.Fatal(err)
	}
	if totals.requests != 2*rounds || log.damaged != 0 || log.skipped != 2 {
		t.Errorf("read %d requests, skipped %d records and found %d damaged (%v), want %d, 2 and none", totals.requests, log.skipped, log.damaged, log.first, 2*rounds)
	}
	if probes != rounds || peak > before+2<<20 {
		t.Errorf("reading two lines of %d MiB in parts takes %d KiB where %d KiB were in use before it; want at most 2 MiB more",
			partBytes*rounds>>20, peak>>10, before>>10)
	}
}

// TestCostKubeletEnds: a file that ends within a record, as one does while
// the container runs, is read up to there, and the command still exits 0. A
// record that a rotation cut over two files is whole when standard input
// gives them as one.
func TestCostKubeletEnds(t *testing.T) {
	var lines []string
	for line := range strings.Lines(costLog(t)) {
		lines = append(lines, inParts("stdout", strings.TrimSuffix(line, "\n"), 200)...)
	}
	good := strings.Join(lines, "")
	cut := consumerLine("acme", call(t, 1, 1, "7"))
	path := writeFile(t, "0.log", good+tagged("stdout", "P", cut[:200])+tagged("stdout", "P", cut[200:400]))
	run(t, nil, "ai", "cost", path).want(t, "a file that ends within a record", command.ExitOK, costTable,
		fmt.Sprintf("warning: left out 1 damaged line or record, the first at %s:%d: it is not valid JSON\n", path, len(lines)+1))

	// The first lines are two whole records and the first parts of the third.
	at := 0
	for whole := 0; whole < 2; at++ {
		if strings.Contains(lines[at], " F ") {
			whole++
		}
	}
	at++
	older, newer := strings.Join(lines[:at], ""), strings.Join(lines[at:], "")
	paths := []string{writeFile(t, "0.log.20261226-120000.gz", gzipped(t, older)), writeFile(t, "0.log", newer)}
	r := run(t, nil, append([]string{"ai", "cost"}, paths...)...)
	if want := fmt.Sprintf("warning: left out 1 damaged line or record, the first at %s:%d: it is not valid JSON\nskipped 1 line or record of another kind\n", paths[0], at); r.code != command.ExitOK || r.stderr != want {
		t.Errorf("two files that share a record = exit %d, stderr %q, want exit 0 and %q", r.code, r.stderr, want)
	}
	runWith(t, Options{Stdin: strings.NewReader(older + newer)}, nil, "ai", "cost").want(t, "both files as one", command.ExitOK, costTable, "")
}

// TestKubeletDocument reads the line of a kubelet's file that the CLI
// reference shows: an access record, so none of another kind.
func TestKubeletDocument(t *testing.T) {
	found := false
	for _, line := range names(section(t, referenceDoc, "Plugin, AI and development verbs")) {
		if !strings.Contains(line, " stdout F ") {
			continue
		}
		found = true
		if _, log := readAll(t, strings.NewReader(line)); log.skipped != 0 || log.damaged != 0 {
			t.Errorf("the command does not read %s, the line of %s: %d skipped, %d damaged", line, referenceDoc, log.skipped, log.damaged)
		}
	}
	if !found {
		t.Errorf("%s shows no line of a kubelet's file", referenceDoc)
	}
}

// FuzzReadParts: a line that comes in parts, wherever they are cut and
// whatever the other stream writes between them, is read as the same line in
// one piece.
func FuzzReadParts(f *testing.F) {
	line := consumerLine("acme", call(f, 2000, 512, "0.01368"))
	for _, s := range []string{line, processLine, otlpBatch(otlpRecord(f, line, eventName), otlpRecord(f, processLine, "")), line[:100], `{"msg":"access","ai":[]}`, "", " ", "\x00"} {
		f.Add(s, []byte{40, 0, 3, 200})
		f.Add(s, []byte{1})
	}
	f.Fuzz(func(t *testing.T, line string, sizes []byte) {
		line, _, _ = strings.Cut(line, "\n")
		// A \r before the end of a part belongs to the line's end.
		if strings.Contains(line, "\r") {
			t.Skip("a carriage return")
		}
		type result struct {
			records          []accessRecord
			skipped, damaged int64
			first            string
		}
		read := func(log string) result {
			records, l := readAll(t, strings.NewReader(log))
			return result{records, l.skipped, l.damaged, fmt.Sprint(l.first)}
		}
		// The first bytes of a log tell what kind of file it is, so they are
		// not those of the line.
		before := strings.Repeat("\n", headBytes)
		want := read(before + line)
		var log strings.Builder
		log.WriteString(before)
		rest := line
		for i, size := range sizes {
			n := min(int(size), len(rest))
			log.WriteString(tagged("stdout", "P", rest[:n]))
			rest = rest[n:]
			log.WriteString(tagged("stderr", []string{"P", "F"}[i%2], " "))
		}
		log.WriteString(tagged("stdout", "F", rest))
		got := read(log.String())
		// The line of the first part that is not empty stands for the record.
		first := headBytes + 1
		got.first = strings.Replace(got.first, fmt.Sprintf("access.log:%d: ", first+2*leading(sizes)), fmt.Sprintf("access.log:%d: ", first), 1)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("in parts the line %q gives\n%+v\nwant\n%+v", line, got, want)
		}
	})
}

// leading is how many of the first sizes are 0.
func leading(sizes []byte) int {
	for i, n := range sizes {
		if n > 0 {
			return i
		}
	}
	return len(sizes)
}
