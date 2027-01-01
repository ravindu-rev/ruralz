// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// siteEnv is the environment of one site: the variables it declares and the
// fields it may select that not every site has
// (docs/architecture/02-configuration-model.md "Allowed places" and
// "Variables": a body is read in body Phases and composition only, and the
// code of the response in onResponse and once the exchange has ended).
type siteEnv struct {
	// place is the site's place.
	place expr.Place
	// result is the result type the site requires: the place's, or the
	// narrower one the site names (expr.Site.Result).
	result expr.Result
	// badResult is set when the site names a result its place cannot
	// narrow to: a result on a place that is not dyn, other than the
	// place's own.
	badResult bool
	// vars are the declared variables.
	vars expr.Var
	// reqBody and respBody report whether request.body and response.body
	// may be selected.
	reqBody, respBody bool
	// respCode reports whether response.code may be selected.
	respCode bool
	// composition is set for the composition places, with the mode and the
	// earlier steps in list order.
	composition bool
	mode        v1alpha1.CompositionMode
	earlier     []string
	// boundedRequest reports that expr.InputCaps bounds request: it is the
	// client request, which the Node holds to its header limit first. In an
	// upstream leg, at Upstream scope and in the Upstream fields, it is the
	// attempt's outgoing request, which upstream-scope Policies and upstream
	// authentication extend beyond those caps, and accessLog.when also judges
	// a request that was refused for its size.
	boundedRequest bool
	// boundedBody reports that expr.InputCaps bounds request.body: it is the
	// body of a message.
	boundedBody bool
}

// resolve returns the environment of site; false for an unknown place.
func resolve(site expr.Site) (siteEnv, bool) {
	p, ok := expr.LookupPlace(site.Place)
	if !ok {
		return siteEnv{}, false
	}
	se := siteEnv{place: p, result: p.Result, vars: p.Vars, respCode: readsCode(site), boundedRequest: boundedRequest(site)}
	switch r := site.Result; {
	case r == 0, r == p.Result:
	case p.Result == expr.ResultDyn && (r == expr.ResultBool || r == expr.ResultString):
		// A dyn place narrows per occurrence, as a transform set[]
		// valueExpression does by its entry's target.
		se.result = r
	default:
		se.badResult = true
	}
	switch p.ID {
	case expr.PlacePolicyWhen:
		// response exists only when the Policy's first Phase at this
		// attachment is a response Phase; the Policy reads a body only when
		// it gates that body itself, as transform.response may and
		// auth.jwt-sign always does.
		se.vars = expr.VarsBase
		if site.FirstPhase.IsResponse() {
			se.vars |= expr.VarResponse
			se.respBody = site.PolicyType == v1alpha1.PolicyTypeTransformResponse ||
				site.PolicyType == v1alpha1.PolicyTypeAuthJWTSign
		}
		// ai exists once the Node has decoded the request for the Route's
		// one ai Upstream, from onRequestBody on.
		if site.AI && site.FirstPhase >= phase.OnRequestBody {
			se.vars |= expr.VarAI
		}
		se.reqBody = site.GatesBody
	case expr.PlaceSemanticCacheKey, expr.PlaceTokenBudgetKey:
		se.vars = expr.VarsBase
		if site.AI {
			se.vars |= expr.VarAI
		}
	case expr.PlaceOperationVariables:
		// The variables are evaluated after onRequestBody, once the body is
		// complete.
		se.reqBody = true
	case expr.PlaceStepPathExpression, expr.PlaceStepWhen:
		se.reqBody = true
		se.composition = true
		se.mode = site.Mode
		se.earlier = site.EarlierSteps
	case expr.PlaceAuthzCELRule:
		// A rule that selects request.body moves the Policy to
		// onRequestBody.
		se.reqBody = true
	case expr.PlaceMessagingKey, expr.PlaceMessagingTopic, expr.PlaceMessagingHeaders, expr.PlaceMessagingID:
		// A message is written once its body is whole.
		se.reqBody = true
		se.boundedBody = true
	case expr.PlaceTransformRequestBody, expr.PlaceTransformRequestValue:
		se.vars = expr.VarsBase
		if site.Scope == phase.ScopeUpstream {
			se.vars |= expr.VarUpstream
		}
		se.reqBody = true
	case expr.PlaceTransformResponseBody, expr.PlaceTransformResponseValue:
		se.vars = expr.VarsBase | expr.VarResponse
		if site.Scope == phase.ScopeUpstream {
			se.vars |= expr.VarUpstream
		}
		se.respBody = true
	case expr.PlaceJWTSignClaims:
		// auth.jwt-sign gates the response body it writes the token into,
		// so its claims may read it.
		se.respBody = true
	default:
		// Every other place declares its whole union and reads no body.
	}
	return se, true
}

// readsCode reports whether response.code may be selected at site: where a
// Policy is evaluated in onResponse, whose response may be an answer that the
// Node has made, and in accessLog.when. The response in an upstream leg and
// that of a chunk come from an Upstream, so they have no code.
func readsCode(site expr.Site) bool {
	switch site.Place {
	case expr.PlacePolicyWhen:
		return site.FirstPhase == phase.OnResponse
	case expr.PlaceHeadersResponseValue, expr.PlaceTransformResponseBody, expr.PlaceTransformResponseValue:
		return site.Scope != phase.ScopeUpstream
	case expr.PlaceJWTSignClaims, expr.PlaceAccessLogWhen:
		return true
	default:
		return false
	}
}

// boundedRequest reports whether request at site is a client request within the
// header limit: everywhere but at Upstream scope, in a Policy.spec.when first
// evaluated in an upstream-leg Phase, and in the Upstream fields, which are
// evaluated per attempt over the outgoing request, and but in accessLog.when,
// which is evaluated for a request over that limit too.
func boundedRequest(site expr.Site) bool {
	if site.Scope == phase.ScopeUpstream {
		return false
	}
	if site.Place == expr.PlacePolicyWhen && site.FirstPhase.UpstreamLeg() && site.FirstPhase != phase.OnChunk {
		return false
	}
	switch site.Place {
	case expr.PlaceHashKey, expr.PlaceRetryOn, expr.PlaceFailureWhen,
		expr.PlaceMessagingKey, expr.PlaceMessagingTopic, expr.PlaceMessagingHeaders, expr.PlaceMessagingID,
		expr.PlaceAccessLogWhen:
		return false
	default:
		return true
	}
}

// key returns the site part of a program's identity: two sites with equal
// keys accept the same sources and compile them to the same program.
func (se siteEnv) key() siteKey {
	k := siteKey{
		place: se.place.ID, result: se.result, vars: se.vars, reqBody: se.reqBody, respBody: se.respBody,
		respCode: se.respCode, boundedRequest: se.boundedRequest, boundedBody: se.boundedBody,
	}
	if se.composition {
		k.steps = string(se.mode) + "\x00" + strings.Join(se.earlier, "\x00")
	}
	return k
}

// siteKey identifies an environment, the site checks that apply in it and
// what of the request the input caps can bound.
type siteKey struct {
	place expr.PlaceID
	// result keeps a program checked at a narrower result apart from one
	// checked at the place's own, so a source accepted at a dyn occurrence
	// is never reused at a string one without its result check.
	result            expr.Result
	vars              expr.Var
	reqBody, respBody bool
	respCode          bool
	boundedRequest    bool
	boundedBody       bool
	// steps holds the composition mode and the earlier step names.
	steps string
}
