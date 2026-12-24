// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// The members of the REST API's answers that the commands read
// (docs/architecture/04-control-plane-and-gitops.md "Fleet resources").
type (
	// rollout is a Rollout; what follows Held is of one Rollout only.
	rollout struct {
		ID          string          `json:"id"`
		Cluster     string          `json:"cluster"`
		Environment string          `json:"environment"`
		Digest      revision.Digest `json:"digest"`
		Previous    revision.Digest `json:"previous"`
		Promotion   string          `json:"promotion"`
		StartedBy   string          `json:"startedBy"`
		Source      source          `json:"source"`
		State       string          `json:"state"`
		Strategy    string          `json:"strategy"`
		At          time.Time       `json:"at"`
		UpdatedAt   time.Time       `json:"updatedAt"`
		Nodes       int             `json:"nodes"`
		Batches     int             `json:"batches"`
		Dispatched  int             `json:"dispatched"`
		PausedFrom  string          `json:"pausedFrom"`
		PausedBy    string          `json:"pausedBy"`
		Code        string          `json:"code"`
		Reason      string          `json:"reason"`
		Revert      *struct {
			At time.Time `json:"at"`
			By string    `json:"by"`
		} `json:"revert"`
		Held *struct {
			Reasons   []string   `json:"reasons"`
			Needs     int        `json:"needs"`
			Approvals []approval `json:"approvals"`
		} `json:"held"`

		Plan     []batch `json:"plan"`
		Gates    []gate  `json:"gates"`
		WaitsFor *struct {
			Code     string  `json:"code"`
			Reason   string  `json:"reason"`
			External []value `json:"external"`
		} `json:"waitsFor"`
		Impact           *impact  `json:"impact"`
		Outstanding      []member `json:"outstanding"`
		OutstandingCount int      `json:"outstandingCount"`
	}

	// source is the change a Revision comes from.
	source struct {
		Kind    string   `json:"kind"`
		Name    string   `json:"name"`
		Path    string   `json:"path"`
		Ref     string   `json:"ref"`
		Subject string   `json:"subject"`
		Authors []author `json:"authors"`
	}

	author struct {
		User     string `json:"user"`
		Name     string `json:"name"`
		Email    string `json:"email"`
		Verified bool   `json:"verified"`
	}

	approval struct {
		User string `json:"user"`
	}

	batch struct {
		Nodes        int       `json:"nodes"`
		Dispatched   bool      `json:"dispatched"`
		Acked        int       `json:"acked"`
		Waiting      int       `json:"waiting"`
		Lagging      int       `json:"lagging"`
		Requests     uint64    `json:"requests"`
		ServerErrors uint64    `json:"serverErrors"`
		GateEndsAt   time.Time `json:"gateEndsAt"`
	}

	gate struct {
		Batch    int     `json:"batch"`
		Outcome  string  `json:"outcome"`
		Reason   string  `json:"reason"`
		External []value `json:"external"`
	}

	// value is the last value of an external gate.
	value struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Holds bool   `json:"holds"`
		Error string `json:"error"`
	}

	impact struct {
		Impacts          []string `json:"impacts"`
		GrantsCapability bool     `json:"grantsCapability"`
		Unknown          bool     `json:"unknown"`
	}

	// member is a Node that keeps a Rollout from going on.
	member struct {
		NodeID     string    `json:"nodeId"`
		Batch      int       `json:"batch"`
		Late       bool      `json:"late"`
		State      string    `json:"state"`
		Quarantine string    `json:"quarantine"`
		Code       string    `json:"code"`
		Detail     string    `json:"detail"`
		At         time.Time `json:"at"`
	}

	// promotion is a promotion, with Impact while it awaits approval.
	promotion struct {
		ID          string          `json:"id"`
		Kind        string          `json:"kind"`
		Environment string          `json:"environment"`
		Digest      revision.Digest `json:"digest"`
		Source      source          `json:"source"`
		State       string          `json:"state"`
		Reason      string          `json:"reason"`
		Needs       int             `json:"needs"`
		Approvals   []approval      `json:"approvals"`
		RequestedBy string          `json:"requestedBy"`
		Impact      []struct {
			Cluster string          `json:"cluster"`
			From    revision.Digest `json:"from"`
			impact
		} `json:"impact"`
	}
)

// States and kinds the commands act on.
const (
	statePending    = "pending"
	statePaused     = "paused"
	stateComplete   = "complete"
	stateRolledBack = "rolled-back"
	stateFailed     = "failed"
	stateRejected   = "rejected"

	promotionAwaiting = "awaiting-approval"
	promotionQueued   = "queued"

	kindRevision = "revision"
)

// ended reports whether no Rollout leaves the state.
func (r *rollout) ended() bool {
	return r.State == stateComplete || r.State == stateRolledBack || r.State == stateFailed
}

// awaits reports a revert that waits for an approval.
func (r *rollout) awaits() bool {
	return r.State == statePending && r.Held != nil && len(r.Held.Approvals) < r.Held.Needs
}

// returning reports a Rollout under way back to the previous Revision, whose
// state stays what it was until that ends.
func (r *rollout) returning() bool { return r.Revert != nil && !r.ended() }

// standing is the state in a few words, with why it is so.
func (r *rollout) standing() string {
	var b strings.Builder
	b.WriteString(r.State)
	switch {
	case r.returning():
		b.WriteString(", returning to " + revisionName(r.Previous))
		if r.Revert.By != "" {
			b.WriteString(" for " + r.Revert.By)
		}
	case r.State == statePaused:
		if r.PausedFrom != "" {
			b.WriteString(" from " + r.PausedFrom)
		}
		if r.PausedBy != "" {
			b.WriteString(" by " + r.PausedBy)
		}
	}
	b.WriteString(because(r.Code, r.Reason))
	return b.String()
}

// waiting says what keeps an active Rollout where it is, empty for nothing.
func (r *rollout) waiting() string {
	switch {
	case r.ended():
		return ""
	case r.awaits():
		return "an approver decides, " + approvals(r.Held.Approvals, r.Held.Needs) + ", as it is held for " + strings.Join(r.Held.Reasons, ", ")
	case r.WaitsFor == nil:
		return ""
	default:
		return strings.TrimPrefix(because(r.WaitsFor.Code, r.WaitsFor.Reason), ": ")
	}
}

// acked returns how many Nodes acknowledged the Revision.
func (r *rollout) acked() (n int) {
	for _, b := range r.Plan {
		n += b.Acked
	}
	return n
}

// line is where the Rollout stands on one line, which status --wait prints
// whenever it changes.
func (r *rollout) line() string {
	text := "rollout " + r.ID + " " + r.standing()
	if r.Batches > 0 {
		text += fmt.Sprintf("; %d of %s dispatched, %d of %s acknowledged", r.Dispatched, count(r.Batches, "batch", "batches"), r.acked(), count(r.Nodes, "Node", "Nodes"))
	}
	if r.OutstandingCount > 0 {
		text += fmt.Sprintf(", %s", states(r.Outstanding, r.OutstandingCount))
	}
	if w := r.waiting(); w != "" {
		text += "; waiting: " + w
	}
	return command.Printable(text)
}

// states counts the Nodes that keep a Rollout from going on by state, of
// which the answer names the first ones.
func states(members []member, all int) string {
	var order []string
	n := map[string]int{}
	for _, m := range members {
		if n[m.State]++; n[m.State] == 1 {
			order = append(order, m.State)
		}
	}
	for i, s := range order {
		order[i] = strconv.Itoa(n[s]) + " " + s
	}
	text := strings.Join(order, ", ")
	if more := all - len(members); more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// write prints the Rollout: what it delivers and where it stands, its
// batches with their gates, and the Nodes that keep it from going on.
func (r *rollout) write(w io.Writer) error {
	started := r.StartedBy
	if r.Promotion != "" {
		started = "promotion " + r.Promotion
	}
	was := ", the Cluster's first"
	if !r.Previous.IsZero() {
		was = ", replacing " + revisionName(r.Previous)
	}
	nodes := "no plan yet"
	if r.Batches > 0 {
		nodes = fmt.Sprintf("%d in %s, %d dispatched", r.Nodes, count(r.Batches, "batch", "batches"), r.Dispatched)
	}
	rows := [][2]string{
		{"rollout", r.ID},
		{"cluster", r.Cluster + " of Environment " + r.Environment},
		{"revision", revisionName(r.Digest) + was},
		{"digest", r.Digest.String()},
		{"source", r.Source.String()},
		{"authors", r.Source.authors()},
		{"state", r.standing()},
		{"waiting", r.waiting()},
		{"strategy", r.Strategy},
		{"nodes", nodes},
		{"started", command.FormatTime(r.At) + " by " + started},
		{"updated", command.FormatTime(r.UpdatedAt)},
	}
	if r.Impact != nil {
		rows = append(rows, [2]string{"changes", r.Impact.String()})
	}
	if r.WaitsFor != nil && !r.ended() {
		rows = append(rows, [2]string{"gate values", externals(r.WaitsFor.External)})
	}
	writeRows(w, rows)
	if len(r.Plan) > 0 {
		_, _ = io.WriteString(w, "\n")
		if err := r.writeBatches(w); err != nil {
			return err
		}
	}
	if len(r.Outstanding) > 0 {
		_, _ = io.WriteString(w, "\n")
		if err := r.writeNodes(w); err != nil {
			return err
		}
	}
	return nil
}

// writeBatches prints one line per batch.
func (r *rollout) writeBatches(w io.Writer) error {
	tw := newTable(w)
	writeCells(tw, "BATCH", "NODES", "ACK", "WAITING", "LAGGING", "REQUESTS", "5XX", "GATE")
	for i, b := range r.Plan {
		decided := "not dispatched"
		if j := slices.IndexFunc(r.Gates, func(g gate) bool { return g.Batch == i }); j >= 0 {
			decided = r.Gates[j].String()
		} else if !b.GateEndsAt.IsZero() {
			decided = "until " + command.FormatTime(b.GateEndsAt)
		} else if b.Dispatched {
			decided = "open"
		}
		writeCells(tw, strconv.Itoa(i+1), strconv.Itoa(b.Nodes), strconv.Itoa(b.Acked), strconv.Itoa(b.Waiting), strconv.Itoa(b.Lagging),
			strconv.FormatUint(b.Requests, 10), strconv.FormatUint(b.ServerErrors, 10), decided)
	}
	return tw.Flush()
}

// writeNodes prints one line per Node that keeps the Rollout from going on,
// and how many more there are.
func (r *rollout) writeNodes(w io.Writer) error {
	tw := newTable(w)
	writeCells(tw, "NODE", "BATCH", "STATE", "SINCE", "REASON")
	for _, m := range r.Outstanding {
		at, since := strconv.Itoa(m.Batch+1), "-"
		if m.Late {
			at = "late"
		}
		if !m.At.IsZero() {
			since = command.FormatTime(m.At)
		}
		reason := strings.TrimPrefix(because(m.Code, m.Detail), ": ")
		if m.Quarantine != "" {
			reason = strings.TrimSuffix(m.Quarantine+": "+reason, ": ")
		}
		writeCells(tw, m.NodeID, at, m.State, since, cmp.Or(reason, "-"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if more := r.OutstandingCount - len(r.Outstanding); more > 0 {
		_, _ = fmt.Fprintf(w, "and %s more\n", count(more, "Node", "Nodes"))
	}
	return nil
}

// String is a gate's result: its outcome, why, and the external values that
// did not hold.
func (g gate) String() string {
	text := g.Outcome
	if g.Reason != "" {
		text += ": " + g.Reason
	}
	if missed := slices.DeleteFunc(slices.Clone(g.External), func(v value) bool { return v.Holds }); len(missed) > 0 {
		text += " (" + externals(missed) + ")"
	}
	return text
}

// externals lists the last values of external gates.
func externals(vs []value) string {
	parts := make([]string, 0, len(vs))
	for _, v := range vs {
		switch {
		case v.Error != "":
			parts = append(parts, v.Name+" has no value: "+v.Error)
		case v.Value == "":
			parts = append(parts, v.Name+" has no value yet")
		case v.Holds:
			parts = append(parts, v.Name+" is "+v.Value+", which holds")
		default:
			parts = append(parts, v.Name+" is "+v.Value+", which does not hold")
		}
	}
	return strings.Join(parts, "; ")
}

// String names the change: a commit by its ID's first 12 digits, title and
// repository, a push by who sent it and a CRD change by its namespace.
func (s source) String() string {
	ref := s.Ref
	if d, err := revision.Parse(ref); err == nil {
		ref = d.Hex()
	}
	ref = ref[:min(len(ref), 12)]
	switch s.Kind {
	case "git":
		text := "commit " + ref
		if s.Subject != "" {
			text += " " + strconv.Quote(s.Subject)
		}
		text += " of " + s.Name
		if s.Path != "" {
			text += ", directory " + s.Path
		}
		return text
	case "push":
		return "push " + ref + " by " + s.Name
	case "crd":
		return "namespace " + s.Name + " at " + ref
	default:
		return strings.TrimSpace(s.Kind + " " + s.Name + " " + ref)
	}
}

// authors lists who authored the change: a Ruralz Console user by name, and
// anyone the source does not tie to one as it calls them.
func (s source) authors() string {
	parts := make([]string, 0, len(s.Authors))
	for _, a := range s.Authors {
		who := a.User
		if who == "" {
			who = a.Name
			if a.Email != "" {
				who = strings.TrimSpace(who + " <" + a.Email + ">")
			}
		}
		if who = cmp.Or(who, "unknown"); !a.Verified {
			who += ", not verified"
		}
		parts = append(parts, who)
	}
	return strings.Join(parts, "; ")
}

// String is what a change of Revision amounts to.
func (i impact) String() string {
	if i.Unknown {
		return "unknown impact: one of the two Revisions fails today's validation"
	}
	text := "impact " + strings.Join(i.Impacts, ", ")
	if len(i.Impacts) == 0 {
		text = "no impact"
	}
	if i.GrantsCapability {
		text += ", grants a Capability"
	}
	return text
}

// because words why, with its RZ code: ": reason (RZ-CP-005)".
func because(code, reason string) string {
	reason = strings.TrimPrefix(reason, code+": ")
	switch {
	case code == "" && reason == "":
		return ""
	case reason == "":
		return ": " + code
	case code == "":
		return ": " + reason
	default:
		return ": " + reason + " (" + code + ")"
	}
}

// approvals counts the approvals given, "1 of 2 approvals, by ana".
func approvals(given []approval, needs int) string {
	text := fmt.Sprintf("%d of %s", len(given), count(needs, "approval", "approvals"))
	users := make([]string, 0, len(given))
	for _, a := range given {
		users = append(users, a.User)
	}
	if len(users) > 0 {
		text += ", by " + strings.Join(users, ", ")
	}
	return text
}

// count names n things.
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// revisionName is the human form of a Revision, "none" for none.
func revisionName(d revision.Digest) string {
	if d.IsZero() {
		return "none"
	}
	return d.Short()
}

// writeRows prints named values, leaving out those without one.
func writeRows(w io.Writer, rows [][2]string) {
	for _, r := range rows {
		if r[1] != "" {
			_, _ = fmt.Fprintf(w, "%-14s%s\n", r[0], command.Printable(r[1]))
		}
	}
}

// newTable returns a table whose columns are padded to their widest cell
// plus two spaces.
func newTable(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 8, 2, ' ', 0) }

// writeCells writes one line of a table.
func writeCells(tw *tabwriter.Writer, cells ...string) {
	for i, c := range cells {
		cells[i] = command.Printable(c)
	}
	_, _ = io.WriteString(tw, strings.Join(cells, "\t")+"\n")
}
