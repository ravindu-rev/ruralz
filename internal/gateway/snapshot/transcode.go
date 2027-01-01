// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"context"
	"net/http"
)

// Transcoder makes the calls of a Route with HTTP criteria to grpc Upstreams out
// of its requests, by the google.api.http rules of their descriptors
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"). It is safe for concurrent use.
type Transcoder interface {
	// Transcode sets o.Transcoded to the call that the request of o.X stands for,
	// with the body that o.Body holds whole, since the snapshot compiler gates it
	// on a Route with a Transcoder (BodyNeeds.RequestGate). It reads the request
	// as the Policies before onRoute left it: the request handler calls it just
	// before that Phase, and the Node when it sends a saved request again
	// (filter.Replayer).
	//
	// The error refuses the request with its RZ code and, as an Explained, says
	// why.
	Transcode(ctx context.Context, o *Outbound) error
}

// Transcoding is one request whose legs speak another protocol than its client: a
// call made from an HTTP request, or an HTTP request made from a call. The
// Policies of the Gateway and the Route see what the client speaks, and those of an
// Upstream what the leg does. One goroutine at a time uses it, and it runs no two
// legs at once.
type Transcoding interface {
	// Request returns what a leg to the named Upstream sends in place of the
	// request of o. The Upstream layer calls it once for each leg, before the
	// first attempt. The error ends the leg, which no attempt follows, with its RZ
	// code, and as an Explained says why.
	Request(ctx context.Context, o *Outbound, upstream string) (*Sent, error)
	// Sent returns what the last Request did, nil before the first one.
	Sent() *Sent
	// Response turns u, what the leg of the last Request returned, into the
	// response of the request, and may change u for that. It reads u.Body whole. A
	// reply that has no form in the client's protocol keeps the status and the
	// header section of u, so that the request knows what the leg said, and has a
	// Body whose first Read fails with the RZ code of the answer in its place.
	Response(ctx context.Context, u *UpstreamResponse) *UpstreamResponse
}

// Sent is what the attempts of a leg send whose request was transcoded.
type Sent struct {
	Method, Path, RawQuery string
	// Header holds the fields of the request, which the Upstream layer copies as
	// it does the client's.
	Header http.Header
	// Body is whole (RequestBody.Buffered).
	Body RequestBody
	// Idempotency says whether the Upstream may get the request twice, for a hedge and
	// for the default retryOn. The method that is called decides it on both sides: for
	// a request made of a call it is set here, while the descriptors of a grpc Upstream
	// say it of a call that a request became.
	Idempotency Idempotency
	// Unary tells that the leg is a unary call. Forms are then those of its
	// messages, without Text, for the Policies of the Upstream and for CEL.
	Unary bool
	Forms Forms
}
