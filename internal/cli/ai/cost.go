// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// outputCSV is the --output format of ruralz ai cost for a spreadsheet.
const outputCSV = "csv"

// stdinName is the FILE that stands for standard input, and standardInput
// what an error or a warning calls it.
const (
	stdinName     = "-"
	standardInput = "standard input"
)

// costHelp is the text of ruralz ai cost --help.
const costHelp = `Adds up the usage that AI providers reported for each request, and what it
cost, from the access logs of Nodes. Each line of a FILE is one access log
record as a Node writes it to standard output, or a batch of OTLP JSON as the
Collector's file exporter writes it. Both logs hold every request of a Node, so
read only one of them. The log file that a kubelet keeps of a Node is read too:
each of its lines starts with a time and a stream, and a long record takes
several lines. A log may be compressed with gzip, whatever its name is. Without
a FILE, and for -, standard input is read.

Prints one table per currency, whose amounts are exact and never converted, and
last the usage of models that have no price. A row counts requests, and the
attempts among them whose final usage was lost, so that they may have cost more.
INPUT is the input that no Prompt Cache read or wrote. APPROXIMATE marks a cost
that lacks a price of its own for some of the usage. --output json and csv add
reasoning tokens and the calls of server tools.

Standard error says how many lines and records of another kind were skipped, and
which access records could not be read. Exits 2 when a FILE cannot be read.`

// CostSpec returns the ruralz ai cost command.
func CostSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"ai", "cost"},
		Summary: "Cost attribution from provider-reported usage",
		Help:    costHelp,
		Args: []command.Arg{{
			Name: "FILE", Usage: "Access log, as JSON lines or OTLP JSON, or - for standard input (default -)",
			Optional: true, Repeat: true, Complete: command.CompleteFile,
		}},
		Planned: planned(),
		New:     func() command.Command { return &costCommand{opts: o} },
	}
}

// costCommand is one run of ruralz ai cost.
type costCommand struct {
	opts    Options
	groupBy string
	output  string
}

// Flags binds --group-by and --output text, json or csv.
func (c *costCommand) Flags(f *command.Flags) {
	var values []string
	for _, g := range groupings() {
		values = append(values, g.value)
	}
	f.Enum(&c.groupBy, "group-by", "", values, "What a row stands for, in place of a whole currency")
	f.Output(&c.output, outputText, outputText, outputJSON, outputCSV)
}

// Run adds up the access logs that args names, or that of standard input,
// and prints the totals.
func (c *costCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	t := newTotals(c.groupBy)
	log := &accessLog{}
	if err := c.read(ctx, log, args, t.add); err != nil {
		return err
	}
	reportLog(sio.Stderr, log, t)
	var out bytes.Buffer
	var err error
	switch c.output {
	case outputJSON:
		err = command.WriteJSON(&out, t.rows())
	case outputCSV:
		err = writeCostCSV(&out, t)
	default:
		err = writeCostTables(&out, t)
	}
	if err == nil {
		_, err = sio.Stdout.Write(out.Bytes())
	}
	if err != nil {
		return command.NoResultf("write standard output: %w", err)
	}
	return nil
}

// read reads the logs that names lists one after another, or standard input
// without any. A name that stands for no log stops the command before it
// reads the first one.
func (c *costCommand) read(ctx context.Context, log *accessLog, names []string, record func(*accessRecord)) error {
	if len(names) == 0 {
		names = []string{stdinName}
	}
	stdin := false
	for _, name := range names {
		if name == stdinName {
			if stdin {
				return command.Usagef("only one FILE can be -, since standard input is read to its end")
			}
			stdin = true
			continue
		}
		info, err := os.Stat(name)
		if err == nil && info.IsDir() {
			err = errors.New("it is a directory")
		}
		if err != nil {
			return unreadable(name, err)
		}
	}
	for _, name := range names {
		if name == stdinName {
			if err := log.read(ctx, standardInput, c.opts.stdin(), record); err != nil {
				return unreadable(standardInput, err)
			}
			continue
		}
		if err := readLog(ctx, log, name, record); err != nil {
			return unreadable(name, err)
		}
	}
	return nil
}

// readLog reads the log file name.
func readLog(ctx context.Context, log *accessLog, name string, record func(*accessRecord)) error {
	f, err := os.Open(name) //nolint:gosec // G304: an access log the user names on the command line.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return log.read(ctx, name, f, record)
}

// unreadable is the error of a file that cannot be read, without the name
// that the operating system's error repeats.
func unreadable(name string, err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		err = pe.Err
	}
	return command.NoResultf("cannot read %s: %w", name, err)
}

// reportLog says on w what the totals t leave out of log, and what they
// hold without the name it is grouped by.
func reportLog(w io.Writer, log *accessLog, t *totals) {
	if log.damaged > 0 {
		_, _ = fmt.Fprintf(w, "warning: left out %s, the first at %s\n",
			plural(log.damaged, "damaged line or record", "damaged lines or records"), command.Printable(log.first.Error()))
	}
	if t.unnamed > 0 {
		_, _ = fmt.Fprintf(w, "warning: a Node cut the %s out of %s for length; that usage is in the row without one\n",
			t.by.what, plural(t.unnamed, "access record", "access records"))
	}
	if log.skipped > 0 {
		_, _ = fmt.Fprintf(w, "skipped %s of another kind\n", plural(log.skipped, "line or record", "lines or records"))
	}
}

// plural returns n and what it counts, one or more of it.
func plural(n int64, one, more string) string {
	if n != 1 {
		one = more
	}
	return strconv.FormatInt(n, 10) + " " + one
}

// costRow is a row of ruralz ai cost, an object of --output json.
type costRow struct {
	// One of these names what the row stands for, by --group-by. None is
	// there without the flag, and for the usage that has no such name.
	Consumer string `json:"consumer,omitempty"`
	Tier     string `json:"tier,omitempty"`
	Route    string `json:"route,omitempty"`
	AIModel  string `json:"aiModel,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Currency is that of Cost, an exact decimal number. Both are absent for
	// the usage of models without a price.
	Currency string `json:"currency,omitempty"`
	Cost     string `json:"cost,omitempty"`
	// Approximate says that the pricing had no price of its own for some of
	// the usage.
	Approximate bool `json:"approximate"`
	// Requests counts the requests, each once, and UsageMissing the attempts
	// among them that ended without their final usage.
	Requests     tally `json:"requests"`
	UsageMissing tally `json:"usageMissing"`
	// The tokens: InputTokens without those the Prompt Cache read or wrote,
	// and OutputTokens with ReasoningTokens.
	InputTokens                   tally `json:"inputTokens"`
	CacheReadInputTokens          tally `json:"cacheReadInputTokens"`
	CacheWriteInputTokens         tally `json:"cacheWriteInputTokens"`
	ExtendedCacheWriteInputTokens tally `json:"extendedCacheWriteInputTokens"`
	OutputTokens                  tally `json:"outputTokens"`
	ReasoningTokens               tally `json:"reasoningTokens"`
	// WebSearches and WebFetches count the calls of the providers' server
	// tools.
	WebSearches tally `json:"webSearches"`
	WebFetches  tally `json:"webFetches"`
}

// group returns the name of what r stands for, "" when it has none.
func (r *costRow) group() string {
	return cmp.Or(r.Consumer, r.Tier, r.Route, r.AIModel, r.Provider)
}

// writeCostCSV writes the rows of t as CSV (RFC 4180) under a header of the
// names that the JSON members have. Only the name of a row is free text: the
// other cells are numbers, booleans and currencies, which usage.Decode holds
// to three capital letters.
func writeCostCSV(w io.Writer, t *totals) error {
	var text strings.Builder
	line := func(group string, cells ...string) {
		if t.by.grouped() {
			cells = slices.Insert(cells, 0, group)
		}
		text.WriteString(strings.Join(cells, ",") + "\n")
	}
	line(t.by.member, "currency", "cost", "approximate", "requests", "usageMissing",
		"inputTokens", "cacheReadInputTokens", "cacheWriteInputTokens", "extendedCacheWriteInputTokens",
		"outputTokens", "reasoningTokens", "webSearches", "webFetches")
	for _, r := range t.rows() {
		line(csvName(r.group()), r.Currency, r.Cost, strconv.FormatBool(r.Approximate), r.Requests.String(), r.UsageMissing.String(),
			r.InputTokens.String(), r.CacheReadInputTokens.String(), r.CacheWriteInputTokens.String(), r.ExtendedCacheWriteInputTokens.String(),
			r.OutputTokens.String(), r.ReasoningTokens.String(), r.WebSearches.String(), r.WebFetches.String())
	}
	_, err := io.WriteString(w, text.String())
	return err
}

// formulaStarts are the characters that make a spreadsheet take a cell for a
// formula, white space before them or not, and their full-width forms.
const formulaStarts = "=+-@\uff1d\uff0b\uff0d\uff20"

// csvName returns the name of a row as its cell. A caller may have chosen it,
// since a Consumer and a Tier can come from a claim of a token, and a
// spreadsheet would evaluate a formula in it when an operator opens the file.
// So a single quote before a name that starts like one makes it text, and a
// name of more than letters, digits and -_. is enclosed in quotes: many
// spreadsheets split a row at semicolons too, and the rest of the name would
// start a cell. Printable comes first, which leaves no tab or line break to
// skip or to split at.
func csvName(name string) string {
	name = command.Printable(name)
	if strings.IndexAny(strings.TrimLeftFunc(name, unicode.IsSpace), formulaStarts) == 0 {
		name = "'" + name
	}
	if strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_.", r)
	}) {
		name = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	return name
}

// writeCostTables writes the rows of t as one table for each currency, and
// one for the usage without a price, with an empty line between two. Without
// any usage it writes the header alone.
func writeCostTables(w io.Writer, t *totals) error {
	rows := t.rows()
	if len(rows) == 0 {
		return writeCostTable(w, t, nil)
	}
	for {
		n := slices.IndexFunc(rows, func(r costRow) bool { return r.Currency != rows[0].Currency })
		if n < 0 {
			return writeCostTable(w, t, rows)
		}
		if err := writeCostTable(w, t, rows[:n]); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
		rows = rows[n:]
	}
}

// writeCostTable writes rows, all of one currency, as a table that ends with
// their total when --group-by splits it. A cell without a value holds "-".
func writeCostTable(w io.Writer, t *totals, rows []costRow) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	line := func(currency, group string, cells ...string) {
		if t.by.grouped() {
			cells = slices.Insert(cells, 0, group)
		}
		_, _ = io.WriteString(tw, strings.Join(slices.Insert(cells, 0, currency), "\t")+"\n")
	}
	line("CURRENCY", strings.ToUpper(t.by.value), "REQUESTS", "INPUT", "CACHE READ", "CACHE WRITE", "OUTPUT", "USAGE MISSING", "COST", "APPROXIMATE")
	one := func(r *costRow, group string) {
		approximate := "-"
		switch {
		case r.Approximate:
			approximate = "yes"
		case r.Currency != "":
			approximate = "no"
		}
		line(cell(r.Currency), group, r.Requests.String(), r.InputTokens.String(), r.CacheReadInputTokens.String(),
			r.CacheWriteInputTokens.plus(r.ExtendedCacheWriteInputTokens).String(), r.OutputTokens.String(), r.UsageMissing.String(),
			cell(r.Cost), approximate)
	}
	for i := range rows {
		one(&rows[i], cell(rows[i].group()))
	}
	if t.by.grouped() && len(rows) > 0 {
		all := t.currency(rows[0].Currency)
		one(&all, "TOTAL")
	}
	return tw.Flush()
}
