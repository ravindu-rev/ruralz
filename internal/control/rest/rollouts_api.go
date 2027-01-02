// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Rollouts is what the API needs of the Rollout engine, which reads and
// acts on the leader only.
type Rollouts interface {
	Progress(ctx context.Context, id string) (rollout.Progress, error)
	RolloutImpact(ctx context.Context, id string) (rollout.Impact, error)
	StartRollout(ctx context.Context, cluster string, d controlstore.Digest, by rollout.Operator) (fleet.Rollout, error)
	PauseRollout(ctx context.Context, id string, by rollout.Operator) (fleet.Rollout, error)
	ResumeRollout(ctx context.Context, id string, by rollout.Operator) (fleet.Rollout, error)
	RollbackRollout(ctx context.Context, id string, by rollout.Operator) (fleet.Rollout, error)
	ApproveRollout(ctx context.Context, id string, d controlstore.Digest, by rollout.Operator) (fleet.Rollout, error)
	RejectRollout(ctx context.Context, id string, d controlstore.Digest, reason string, by rollout.Operator) error

	PromotionImpact(ctx context.Context, id string) ([]rollout.ClusterImpact, error)
	ApprovePromotion(ctx context.Context, id string, d controlstore.Digest, by rollout.Operator) (fleet.Promotion, error)
	RejectPromotion(ctx context.Context, id string, d controlstore.Digest, reason string, by rollout.Operator) (fleet.Promotion, error)
	RetryPromotion(ctx context.Context, id string, by rollout.Operator) (fleet.Promotion, error)

	Drift(ctx context.Context) ([]rollout.Drift, error)
	RedeliverNode(ctx context.Context, id string, by rollout.Operator) error
	QuarantineNode(ctx context.Context, id, reason string, by rollout.Operator) error
}

// engine returns the Rollout engine; a server without one answers nothing
// that needs it.
func (s *Server) engine() (Rollouts, error) {
	if s.o.Rollouts == nil {
		return nil, errcode.Errorf(controlstore.CodeNoLeader, "this server runs no Rollout engine")
	}
	return s.o.Rollouts, nil
}

// operator returns who a request acts for, whom the engine records and
// audits.
func (q *request) operator() rollout.Operator {
	return rollout.Operator{User: q.principal.User, Who: q.who()}
}

// rolloutsResource is the Rollouts, the reverts ruralz rollout start
// begins, and the approval of a held one.
func rolloutsResource() resource {
	const path = "/api/v1/rollouts"
	return resource{
		operations: []Operation{
			{Name: "rollouts.list", Method: http.MethodGet, Path: path, Role: access.RoleViewer, Scoped: true},
			{Name: "rollouts.get", Method: http.MethodGet, Path: path + "/{id}", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "rollouts.start", Method: http.MethodPost, Path: path, Role: access.RoleOperator, Scoped: true, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "rollouts.pause", Method: http.MethodPost, Path: path + "/{id}/pause", Role: access.RoleOperator, Scoped: true, Placing: Leader},
			{Name: "rollouts.resume", Method: http.MethodPost, Path: path + "/{id}/resume", Role: access.RoleOperator, Scoped: true, Placing: Leader},
			{Name: "rollouts.rollback", Method: http.MethodPost, Path: path + "/{id}/rollback", Role: access.RoleOperator, Scoped: true, Placing: Leader},
			{Name: "rollouts.approve", Method: http.MethodPost, Path: path + "/{id}/approve", Role: access.RoleApprover, Scoped: true, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "rollouts.reject", Method: http.MethodPost, Path: path + "/{id}/reject", Role: access.RoleOperator, Scoped: true, Placing: Leader, MaxBody: MaxBody},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"rollouts.list": s.listRollouts, "rollouts.get": s.getRollout, "rollouts.start": s.startRollout,
				"rollouts.pause": s.operateRollout(Rollouts.PauseRollout), "rollouts.resume": s.operateRollout(Rollouts.ResumeRollout),
				"rollouts.rollback": s.operateRollout(Rollouts.RollbackRollout), "rollouts.approve": s.approveRollout, "rollouts.reject": s.rejectRollout,
			}
		},
	}
}

// rolloutPage is a page of Rollouts, newest first.
type rolloutPage struct {
	Rollouts []rolloutView `json:"rollouts"`
	Next     string        `json:"next,omitempty"`
}

// rolloutView is a Rollout as its record has it.
type rolloutView struct {
	ID          string              `json:"id"`
	Cluster     string              `json:"cluster"`
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	// Previous is what a rollback delivers again, missing for the Cluster's
	// first Rollout.
	Previous controlstore.Digest `json:"previous,omitzero"`
	// Promotion is the promotion it belongs to, and StartedBy the operator
	// who started it as a revert; it has one of the two.
	Promotion string                   `json:"promotion,omitempty"`
	StartedBy string                   `json:"startedBy,omitempty"`
	Source    fleet.Source             `json:"source"`
	State     fleet.RolloutState       `json:"state"`
	Strategy  v1alpha1.RolloutStrategy `json:"strategy"`
	At        time.Time                `json:"at"`
	UpdatedAt time.Time                `json:"updatedAt"`
	// StartedAt is when its first batch was dispatched.
	StartedAt time.Time `json:"startedAt,omitzero"`
	// Nodes and Batches are those of its plan, and Dispatched how many
	// batches receive the Revision; zero before it has a plan.
	Nodes      int `json:"nodes"`
	Batches    int `json:"batches"`
	Dispatched int `json:"dispatched"`
	// PausedFrom is the state a paused Rollout returns to, and PausedBy the
	// operator who paused it, missing when Ruralz Control did.
	PausedFrom fleet.RolloutState `json:"pausedFrom,omitempty"`
	PausedBy   string             `json:"pausedBy,omitempty"`
	// Short reports a pause because too few of the Cluster's Nodes are
	// connected, which ends once enough returned, and AnyMembers a Rollout
	// that an operator resumed with fewer Nodes than that.
	Short      bool `json:"short,omitempty"`
	AnyMembers bool `json:"anyMembers,omitempty"`
	// Code and Reason say what paused, reverted or failed it.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Revert is the return to the previous Revision, under way or done: the
	// state stays until it ends rolled-back or failed.
	Revert *fleet.Revert `json:"revert,omitempty"`
	// Held is the approval a revert waits for (RZ-CP-006).
	Held *fleet.Held `json:"held,omitempty"`
}

// viewRollout returns the view of a Rollout's record.
func viewRollout(r fleet.Rollout) rolloutView {
	return rolloutView{
		ID: r.ID, Cluster: r.Cluster, Environment: r.Environment, Digest: r.Digest, Previous: r.Previous,
		Promotion: r.Promotion, StartedBy: r.StartedBy, Source: r.Source, State: r.State, Strategy: r.Strategy,
		At: r.At, UpdatedAt: r.UpdatedAt, StartedAt: r.StartedAt, Nodes: r.Members, Batches: r.Batches, Dispatched: r.Dispatched,
		PausedFrom: r.PausedFrom, PausedBy: r.PausedBy, Short: r.Short, AnyMembers: r.AnyMembers,
		Code: r.Code, Reason: r.Reason, Revert: r.Revert, Held: r.Held,
	}
}

// maxOutstanding bounds the Nodes a Rollout's answer names (target).
const maxOutstanding = 1000

// rolloutDetail is a Rollout with its plan, its gates and the Nodes that
// keep it from going on.
type rolloutDetail struct {
	rolloutView
	// Spec is Cluster.spec.rollout as the Rollout follows it, missing for
	// the defaults, and Baseline what its 5xx gates compare with.
	Spec     *v1alpha1.ClusterRollout `json:"spec,omitempty"`
	Baseline fleet.Baseline           `json:"baseline"`
	// Plan is what each batch amounts to, and Gates what those decided so
	// far.
	Plan  []rollout.Batch    `json:"plan"`
	Gates []fleet.GateResult `json:"gates"`
	// WaitsFor is what holds an active Rollout, missing when nothing does.
	WaitsFor *waitView `json:"waitsFor,omitempty"`
	// Impact is what a held revert changes.
	Impact *impactView `json:"impact,omitempty"`
	// Outstanding are the Nodes that refused the Revision, lag, are
	// quarantined or have not answered, in that order, at most
	// maxOutstanding, and OutstandingCount how many there are.
	Outstanding      []rollout.Member `json:"outstanding"`
	OutstandingCount int              `json:"outstandingCount"`
}

// waitView is what an active Rollout waits for.
type waitView struct {
	// Code is the RZ code of an approval or a schema level it lacks.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	// External are the last values of its external gates in the gate window
	// under way.
	External []fleet.GateValue `json:"external"`
}

// impactView is what a change of the Revision a Cluster serves amounts to.
type impactView struct {
	Impacts          []string `json:"impacts"`
	GrantsCapability bool     `json:"grantsCapability"`
	// Unknown reports a diff nobody can tell, as one of the two Revisions
	// fails today's validation.
	Unknown bool `json:"unknown"`
}

// viewImpact returns the view of an impact.
func viewImpact(i rollout.Impact) impactView {
	return impactView{Impacts: present(i.Classes.Strings()), GrantsCapability: i.CapabilityGrant, Unknown: i.Unknown}
}

// urgency ranks the states of the Nodes a Rollout's answer names, the worst
// first; zero for one that keeps nothing from going on.
func urgency(state rollout.MemberState) int {
	return 1 + slices.Index([]rollout.MemberState{rollout.MemberNack, rollout.MemberLagging, rollout.MemberQuarantined, rollout.MemberWaiting}, state)
}

// rolloutStates are the states a Rollout may be in.
func rolloutStates() []fleet.RolloutState {
	return []fleet.RolloutState{
		fleet.RolloutPending, fleet.RolloutCanary, fleet.RolloutProgressing, fleet.RolloutPaused,
		fleet.RolloutComplete, fleet.RolloutRolledBack, fleet.RolloutFailed,
	}
}

// listRollouts lists the Rollouts of the Clusters the principal's roles
// cover, newest first.
func (s *Server) listRollouts(w http.ResponseWriter, req *request) error {
	q := req.r.URL.Query()
	state, err := choice(req.r, "state", rolloutStates())
	if err != nil {
		return err
	}
	cluster, environment := q.Get("cluster"), q.Get("environment")
	under := ""
	if cluster != "" {
		under = fleet.Under(cluster)
	}
	out := rolloutPage{Rollouts: []rolloutView{}}
	if err := s.read(func(v controlstore.View) error {
		all, err := fleet.List[fleet.Rollout](v, fleet.BucketRollouts, under)
		if err != nil {
			return err
		}
		all = slices.DeleteFunc(all, func(r fleet.Rollout) bool {
			return !req.covers(r.Environment, r.Cluster) || environment != "" && r.Environment != environment || state != "" && r.State != state
		})
		slices.SortFunc(all, func(a, b fleet.Rollout) int { return strings.Compare(b.ID, a.ID) })
		page, next, err := paged(req.r, all, true, func(r fleet.Rollout) string { return r.ID })
		if err != nil {
			return err
		}
		for _, r := range page {
			out.Rollouts = append(out.Rollouts, viewRollout(r))
		}
		out.Next = next
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// rollout checks that the principal holds the operation's role for the
// Cluster of the Rollout a request's path names, and returns the engine and
// the Rollout's ID.
func (s *Server) rollout(req *request) (Rollouts, string, error) {
	engine, err := s.engine()
	if err != nil {
		return nil, "", err
	}
	id := req.r.PathValue("id")
	return engine, id, s.read(func(v controlstore.View) error {
		key := ""
		v.Records(fleet.BucketRollouts, "", func(r controlstore.Record) bool {
			if strings.HasSuffix(r.Key, "/"+id) {
				key = r.Key
			}
			return key == ""
		})
		r, _, ok, err := fleet.Get[fleet.Rollout](v, fleet.BucketRollouts, key)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: Rollout %s", access.ErrNotFound, id)
		}
		return req.allow(req.op.Role, r.Environment, r.Cluster)
	})
}

// getRollout answers where one Rollout stands.
func (s *Server) getRollout(w http.ResponseWriter, req *request) error {
	engine, id, err := s.rollout(req)
	if err != nil {
		return err
	}
	p, err := engine.Progress(req.r.Context(), id)
	if err != nil {
		return err
	}
	r := p.Rollout
	out := rolloutDetail{
		rolloutView: viewRollout(r), Spec: r.Spec, Baseline: r.Baseline,
		Plan: present(p.Batches), Gates: present(r.Gates), Outstanding: []rollout.Member{},
	}
	if p.Code != "" || p.Waiting != "" || len(p.External) > 0 {
		out.WaitsFor = &waitView{Code: p.Code, Reason: p.Waiting, External: present(p.External)}
	}
	if !r.State.Terminal() && !r.Held.Released() {
		impact, err := engine.RolloutImpact(req.r.Context(), id)
		if err != nil {
			return err
		}
		view := viewImpact(impact)
		out.Impact = &view
	}
	for _, m := range p.Members {
		if urgency(m.State) > 0 {
			out.Outstanding = append(out.Outstanding, m)
		}
	}
	slices.SortStableFunc(out.Outstanding, func(a, b rollout.Member) int { return urgency(a.State) - urgency(b.State) })
	out.OutstandingCount = len(out.Outstanding)
	out.Outstanding = out.Outstanding[:min(out.OutstandingCount, maxOutstanding)]
	return writeJSON(w, http.StatusOK, out)
}

// startRequest names the Revision a Cluster returns to.
type startRequest struct {
	Cluster string              `json:"cluster"`
	Digest  controlstore.Digest `json:"digest"`
}

// heldError is the refusal of a revert that is recorded and waits for an
// approval, RZ-CP-006, with the ID of its Rollout.
type heldError struct {
	error
	rollout string
}

// Unwrap returns the engine's error.
func (e *heldError) Unwrap() error { return e.error }

// startRollout starts the Rollout of a Revision that was complete in a
// Cluster before. One that needs an approval is recorded, held, and refused
// with its ID.
func (s *Server) startRollout(w http.ResponseWriter, req *request) error {
	engine, err := s.engine()
	if err != nil {
		return err
	}
	var in startRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.Cluster == "" || in.Digest.IsZero() {
		return errcode.Errorf(access.CodeInvalid, "a Rollout names its cluster and digest")
	}
	if err := s.allowCluster(req, in.Cluster); err != nil {
		return err
	}
	r, err := engine.StartRollout(req.r.Context(), in.Cluster, in.Digest, req.operator())
	if code, _ := errcode.CodeOf(err); code == rollout.CodeHeld && r.ID != "" {
		return &heldError{error: err, rollout: r.ID}
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, viewRollout(r))
}

// allowCluster checks that the principal holds the operation's role for a
// Cluster, whose Environment the committed definition names; one that is
// not defined is not found.
func (s *Server) allowCluster(req *request, name string) error {
	return s.read(func(v controlstore.View) error {
		c, _, ok, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, name)
		if err != nil {
			return err
		}
		if err := req.allow(req.op.Role, c.Spec.Environment, name); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: Cluster %s", access.ErrNotFound, name)
		}
		return nil
	})
}

// operateRollout returns the handler of an operator's action on a Rollout
// that takes nothing but its ID.
func (s *Server) operateRollout(act func(Rollouts, context.Context, string, rollout.Operator) (fleet.Rollout, error)) handler {
	return func(w http.ResponseWriter, req *request) error {
		engine, id, err := s.rollout(req)
		if err != nil {
			return err
		}
		r, err := act(engine, req.r.Context(), id, req.operator())
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, viewRollout(r))
	}
}

// approvalRequest names the Revision an approver was shown, so an approval
// never releases another one.
type approvalRequest struct {
	Digest controlstore.Digest `json:"digest"`
}

// rejectRequest names the Revision that is turned down, and why.
type rejectRequest struct {
	Digest controlstore.Digest `json:"digest"`
	Reason string              `json:"reason"`
}

// errNoDigest refuses a decision that does not say on which Revision.
var errNoDigest = errors.New("the request names no digest")

// approveRollout releases a held revert.
func (s *Server) approveRollout(w http.ResponseWriter, req *request) error {
	engine, id, err := s.rollout(req)
	if err != nil {
		return err
	}
	var in approvalRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.Digest.IsZero() {
		return errcode.Wrap(access.CodeInvalid, errNoDigest)
	}
	r, err := engine.ApproveRollout(req.r.Context(), id, in.Digest, req.operator())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, viewRollout(r))
}

// rejectRollout discards a pending revert.
func (s *Server) rejectRollout(w http.ResponseWriter, req *request) error {
	engine, id, err := s.rollout(req)
	if err != nil {
		return err
	}
	var in rejectRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.Digest.IsZero() {
		return errcode.Wrap(access.CodeInvalid, errNoDigest)
	}
	if err := engine.RejectRollout(req.r.Context(), id, in.Digest, in.Reason, req.operator()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
