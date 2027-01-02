// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The schema defaults of spec.retries, which stage G fills in beside the fields that a
// Bundle sets.
const (
	defaultAttempts      = 1
	defaultBackoffBase   = 25 * time.Millisecond
	defaultBackoffMax    = 250 * time.Millisecond
	defaultBudgetPercent = 20
	defaultBudgetMin     = 3
)

// retries checks spec.retries (docs/architecture/09-traffic-management-and-resilience.md
// "Retries", "Retry budget" and "Hedging"), RZ-CFG-005: a backoff, a budget or a
// hedgeDelay that could never do what it says. attempts: 0 leaves retryOn, backoff and
// budget nothing to decide, which is no finding, so that an overlay can turn the retries
// of an Upstream off with this one field.
func (u *unit) retries(up *v1alpha1.Upstream) {
	r := up.Spec.Retries
	if r == nil {
		return
	}
	if up.Spec.Protocol == v1alpha1.UpstreamProtocolKafka {
		u.repeatedByClient(r)
	} else {
		u.backoff(r.Backoff)
		u.retryBudget(r)
	}
	if r.HedgeDelay != nil {
		u.hedgeDelay(up, r)
	}
}

// repeatedByClient checks that a kafka Upstream leaves backoff and budget at their
// defaults, since its client library repeats by rules of its own
// (docs/architecture/07-multi-protocol.md "Attempts and duplicates").
func (u *unit) repeatedByClient(r *v1alpha1.Retries) {
	const hint = "retries.attempts bounds how often it does"
	if b := r.Backoff; b != nil && (timeOr(b.Base, defaultBackoffBase) != defaultBackoffBase || timeOr(b.Max, defaultBackoffMax) != defaultBackoffMax) {
		u.report(CodeSchema, retriesPath("backoff"), "retries.backoff has no use with protocol kafka, whose client knows itself when to send again", hint, nil)
	}
	if b := r.Budget; b != nil && (countOr(b.Percent, defaultBudgetPercent) != defaultBudgetPercent || countOr(b.Min, defaultBudgetMin) != defaultBudgetMin) {
		u.report(CodeSchema, retriesPath("budget"), "retries.budget has no use with protocol kafka, whose client sends again without asking the Node", hint, nil)
	}
}

// backoff checks retries.backoff: two times above zero, since any part of none is no
// wait, and a base within max, since the first wait would be cut down to max and no
// further one could be longer.
func (u *unit) backoff(b *v1alpha1.RetryBackoff) {
	if b == nil {
		return
	}
	first, longest := retriesPath("backoff", "base"), retriesPath("backoff", "max")
	base, most := timeOr(b.Base, defaultBackoffBase), timeOr(b.Max, defaultBackoffMax)
	if base <= 0 {
		u.report(CodeSchema, first, "retries.backoff.base is zero, so no retry would wait, however often the wait doubles", "", nil)
	}
	switch {
	case most <= 0:
		u.report(CodeSchema, longest, "retries.backoff.max is zero, so no retry would wait", "", nil)
	case base <= most:
	case u.authored(first):
		u.report(CodeSchema, first, "retries.backoff.base is "+base.String()+", above retries.backoff.max, which is "+most.String()+u.byDefault(longest),
			"raise max or lower base", u.setIn(longest, "max"))
	default:
		u.report(CodeSchema, longest, "retries.backoff.max is "+most.String()+", below retries.backoff.base, which is "+base.String()+" by default",
			"lower base as well", nil)
	}
}

// retryBudget checks that retries.budget leaves room for a retry where attempts ask for
// one.
func (u *unit) retryBudget(r *v1alpha1.Retries) {
	b := r.Budget
	attempts := countOr(r.Attempts, defaultAttempts)
	if b == nil || attempts == 0 || countOr(b.Percent, defaultBudgetPercent) > 0 || countOr(b.Min, defaultBudgetMin) > 0 {
		return
	}
	at := retriesPath("attempts")
	u.report(CodeSchema, retriesPath("budget"), "retries.budget has room for no retry, with percent 0 and min 0, and retries.attempts is "+
		strconv.Itoa(int(attempts))+u.byDefault(at), "set retries.attempts to 0 for no retries", u.setIn(at, "attempts"))
}

// hedgeDelay checks retries.hedgeDelay: a hedge is for the protocols whose requests a
// Node may send to two Endpoints at the same time, it is one of the retries, and it goes
// out while the first attempt still waits for its answer.
func (u *unit) hedgeDelay(up *v1alpha1.Upstream, r *v1alpha1.Retries) {
	at := retriesPath("hedgeDelay")
	sp := &up.Spec
	switch sp.Protocol {
	case v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolGraphQL:
	case v1alpha1.UpstreamProtocolGRPC:
		u.hedgedCalls(up)
	default:
		u.report(CodeSchema, at, "retries.hedgeDelay applies to protocol http, graphql or grpc only, and this Upstream has protocol "+string(sp.Protocol), "", nil)
		return
	}
	delay, attempts := timeOr(r.HedgeDelay, 0), countOr(r.Attempts, defaultAttempts)
	if delay <= 0 {
		u.report(CodeSchema, at, "retries.hedgeDelay is zero, which leaves the first attempt no time to answer", "remove hedgeDelay for no hedge", nil)
	}
	if attempts == 0 {
		allowed := retriesPath("attempts")
		u.report(CodeSchema, at, "a hedge is one of the retries that retries.attempts allows, which is 0", "raise attempts or remove hedgeDelay", u.setIn(allowed, "attempts"))
		return
	}
	if most, by := firstAttempt(sp, attempts); most > 0 && delay >= most {
		u.report(CodeSchema, at, "retries.hedgeDelay is "+delay.String()+", and "+by+" ends the first attempt after "+most.String()+", so no hedge would go out",
			"set a hedgeDelay below "+most.String(), nil)
	}
}

// hedgedCalls checks that a grpc Upstream has calls to hedge: those of the unary methods
// whose descriptors declare an idempotency level. A set that is not at hand proves
// nothing: that of an image is there at the online stage and at a Node's activation.
func (u *unit) hedgedCalls(up *v1alpha1.Upstream) {
	const hint = "give the methods that a server may get twice at the same time an idempotency_level of NO_SIDE_EFFECTS or IDEMPOTENT"
	at := retriesPath("hedgeDelay")
	if up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
		u.report(CodeSchema, at, "the descriptors of a grpc Upstream say which calls may be hedged, and this Upstream pins none",
			"pin a FileDescriptorSet of the services as grpc.descriptors", nil)
		return
	}
	pinned := Descriptors(u.ix.bundle, up)
	if pinned == nil {
		return
	}
	for m := range pinned.Set().Methods() {
		u.w.charge(1)
		if m.Repeatable() {
			return
		}
	}
	u.report(CodeSchema, at, "no unary method in the descriptors declares an idempotency_level, so no call would be hedged", hint,
		[]diag.Related{{Location: u.f.path(specPath(diag.Field("grpc"), diag.Field("descriptors"))), Message: "descriptors pinned in"}})
}

// firstAttempt returns how long the first attempt to an Upstream lasts at most, and the
// fields that say so: perTryTimeout, within the timeout of the leg, or without it an
// equal part of that timeout for each attempt
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines"). It is 0 where
// the Upstream sets neither, since the leg then has the time of its Route.
func firstAttempt(sp *v1alpha1.UpstreamSpec, attempts int32) (most time.Duration, by string) {
	leg, try := timeOr(sp.Timeout, 0), timeOr(sp.Retries.PerTryTimeout, 0)
	switch {
	case try > 0 && (leg <= 0 || try <= leg):
		return try, "retries.perTryTimeout"
	case try > 0:
		return leg, "timeout"
	case leg > 0:
		n := time.Duration(attempts) + 1
		return leg / n, "timeout, " + leg.String() + " for " + strconv.Itoa(int(n)) + " attempts,"
	default:
		return 0, ""
	}
}

// retriesPath returns the path of a field of spec.retries.
func retriesPath(fields ...string) diag.Path {
	p := specPath(diag.Field("retries"))
	for _, f := range fields {
		p = append(p, diag.Field(f))
	}
	return p
}

// authored reports whether the Bundle writes the field at p, which no default filled in.
func (u *unit) authored(p diag.Path) bool {
	n := u.f.node(p)
	return n != nil && n.Style != tree.StyleDefaulted
}

// byDefault returns what a message says behind the value of the field at p where the
// Bundle does not write it.
func (u *unit) byDefault(p diag.Path) string {
	if u.authored(p) {
		return ""
	}
	return " by default"
}

// setIn returns the related location of the field name at p, none for a default.
func (u *unit) setIn(p diag.Path, name string) []diag.Related {
	if !u.authored(p) {
		return nil
	}
	return []diag.Related{{Location: u.f.path(p), Message: name + " set in"}}
}

// timeOr returns the time that d holds, or def for an absent field.
func timeOr(d *v1alpha1.Duration, def time.Duration) time.Duration {
	if d == nil {
		return def
	}
	return time.Duration(*d)
}

// countOr returns the number that n holds, or def for an absent field.
func countOr(n *int32, def int32) int32 {
	if n == nil {
		return def
	}
	return *n
}
