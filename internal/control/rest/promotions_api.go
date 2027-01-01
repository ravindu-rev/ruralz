// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// promotionsResource is the changes on their way to an Environment, and the
// definition changes that relax a gate, with their approvals.
func promotionsResource() resource {
	const path = "/api/v1/promotions"
	return resource{
		operations: []Operation{
			{Name: "promotions.list", Method: http.MethodGet, Path: path, Role: access.RoleViewer, Scoped: true},
			{Name: "promotions.get", Method: http.MethodGet, Path: path + "/{id}", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "promotions.approve", Method: http.MethodPost, Path: path + "/{id}/approve", Role: access.RoleApprover, Scoped: true, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "promotions.reject", Method: http.MethodPost, Path: path + "/{id}/reject", Role: access.RoleApprover, Scoped: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "promotions.retry", Method: http.MethodPost, Path: path + "/{id}/retry", Role: access.RoleOperator, Scoped: true, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"promotions.list": s.listPromotions, "promotions.get": s.getPromotion, "promotions.approve": s.approvePromotion,
				"promotions.reject": s.rejectPromotion, "promotions.retry": s.retryPromotion,
			}
		},
	}
}

// promotionPage is a page of promotions, newest first.
type promotionPage struct {
	Promotions []promotionView `json:"promotions"`
	Next       string          `json:"next,omitempty"`
}

// promotionView is a promotion: a Revision for an Environment, or
// definition changes that wait for an approval.
type promotionView struct {
	ID   string              `json:"id"`
	Kind fleet.PromotionKind `json:"kind"`
	// Environment and Digest are the target and the Revision of one that
	// promotes a Revision, and Changes what one of definitions applies.
	Environment string               `json:"environment,omitempty"`
	Digest      controlstore.Digest  `json:"digest,omitzero"`
	Changes     []changeView         `json:"changes,omitempty"`
	Source      fleet.Source         `json:"source"`
	State       fleet.PromotionState `json:"state"`
	// Reason says why it is not complete.
	Reason string `json:"reason,omitempty"`
	// Needs is how many distinct approvers it needs, zero for none.
	Needs     int              `json:"needs"`
	Approvals []fleet.Approval `json:"approvals"`
	// RequestedBy is the operator who retried it last, who may not approve
	// it.
	RequestedBy string    `json:"requestedBy,omitempty"`
	At          time.Time `json:"at"`
	UpdatedAt   time.Time `json:"updatedAt"`
	StartedAt   time.Time `json:"startedAt,omitzero"`
}

// changeView is one change to an Environment or a Cluster: its new spec, or
// its deletion.
type changeView struct {
	Kind        v1alpha1.Kind             `json:"kind"`
	Name        string                    `json:"name"`
	Environment *v1alpha1.EnvironmentSpec `json:"environment,omitempty"`
	Cluster     *v1alpha1.ClusterSpec     `json:"cluster,omitempty"`
	Deleted     bool                      `json:"deleted,omitempty"`
	// Relaxes are the gates it relaxes, by field, such as
	// spec.promotion.requireApproval.
	Relaxes []string `json:"relaxes"`
}

// promotionDetail is a promotion with what its Revision changes in each
// Cluster while it waits for an approval.
type promotionDetail struct {
	promotionView
	Impact []clusterImpactView `json:"impact,omitempty"`
}

// clusterImpactView is what a promotion changes in one Cluster, from the
// Revision the Cluster completed last, missing for its first.
type clusterImpactView struct {
	Cluster string              `json:"cluster"`
	From    controlstore.Digest `json:"from,omitzero"`
	impactView
}

// viewPromotion returns the view of a promotion's record.
func viewPromotion(p fleet.Promotion) promotionView {
	out := promotionView{
		ID: p.ID, Kind: p.Kind, Environment: p.Environment, Digest: p.Digest, Source: p.Source, State: p.State, Reason: p.Reason,
		Needs: p.Needs, Approvals: present(p.Approvals), RequestedBy: p.RequestedBy, At: p.At, UpdatedAt: p.UpdatedAt, StartedAt: p.StartedAt,
	}
	for _, c := range p.Changes {
		out.Changes = append(out.Changes, changeView{
			Kind: c.Kind, Name: c.Name, Environment: c.Environment, Cluster: c.Cluster,
			Deleted: c.Environment == nil && c.Cluster == nil, Relaxes: present(c.Relaxes),
		})
	}
	return out
}

// place is an Environment, or a Cluster of one.
type place struct{ environment, cluster string }

// places returns what a promotion acts on: the Environment of a Revision's,
// and every Environment and Cluster that one of definitions changes, a
// Cluster both where it is, as clusters name its Environment, and where it
// moves. A role for a definitions promotion is held for all of them, as one
// decision applies them all.
func places(p fleet.Promotion, clusters map[string]string) []place {
	if p.Kind != fleet.PromotionDefinitions {
		return []place{{environment: p.Environment}}
	}
	var out []place
	for _, c := range p.Changes {
		if c.Kind == v1alpha1.KindEnvironment {
			out = append(out, place{environment: c.Name})
			continue
		}
		if at, ok := clusters[c.Name]; ok || c.Cluster == nil {
			out = append(out, place{environment: at, cluster: c.Name})
		}
		if c.Cluster != nil {
			out = append(out, place{environment: c.Cluster.Environment, cluster: c.Name})
		}
	}
	return out
}

// clusterEnvironments returns the Environment of every Cluster in force.
func clusterEnvironments(v controlstore.View) (map[string]string, error) {
	all, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
	out := make(map[string]string, len(all))
	for _, c := range all {
		out[c.Name] = c.Spec.Environment
	}
	return out, err
}

// promotionStates are the states a promotion may be in.
func promotionStates() []fleet.PromotionState {
	return []fleet.PromotionState{
		fleet.PromotionAwaitingApproval, fleet.PromotionQueued, fleet.PromotionRunning, fleet.PromotionComplete,
		fleet.PromotionStopped, fleet.PromotionRejected, fleet.PromotionReplaced,
	}
}

// listPromotions lists the promotions the principal's roles cover, newest
// first.
func (s *Server) listPromotions(w http.ResponseWriter, req *request) error {
	state, err := choice(req.r, "state", promotionStates())
	if err != nil {
		return err
	}
	environment := req.r.URL.Query().Get("environment")
	out := promotionPage{Promotions: []promotionView{}}
	if err := s.read(func(v controlstore.View) error {
		clusters, err := clusterEnvironments(v)
		if err != nil {
			return err
		}
		all, err := fleet.Promotions(v, func(p fleet.Promotion) bool {
			at := places(p, clusters)
			return !slices.ContainsFunc(at, func(a place) bool { return !req.covers(a.environment, a.cluster) }) &&
				(environment == "" || slices.ContainsFunc(at, func(a place) bool { return a.environment == environment })) &&
				(state == "" || p.State == state)
		})
		if err != nil {
			return err
		}
		slices.SortFunc(all, func(a, b fleet.Promotion) int { return strings.Compare(b.ID, a.ID) })
		page, next, err := paged(req.r, all, true, func(p fleet.Promotion) string { return p.ID })
		if err != nil {
			return err
		}
		for _, p := range page {
			out.Promotions = append(out.Promotions, viewPromotion(p))
		}
		out.Next = next
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// promotion returns the promotion a request's path names once the principal
// holds the operation's role for everything it acts on.
func (s *Server) promotion(req *request) (fleet.Promotion, error) {
	id := req.r.PathValue("id")
	var out fleet.Promotion
	err := s.read(func(v controlstore.View) error {
		p, _, ok, err := fleet.Get[fleet.Promotion](v, fleet.BucketPromotions, id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: promotion %s", access.ErrNotFound, id)
		}
		clusters, err := clusterEnvironments(v)
		if err != nil {
			return err
		}
		for _, a := range places(p, clusters) {
			if err := req.allow(req.op.Role, a.environment, a.cluster); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	return out, err
}

// getPromotion answers one promotion.
func (s *Server) getPromotion(w http.ResponseWriter, req *request) error {
	p, err := s.promotion(req)
	if err != nil {
		return err
	}
	out := promotionDetail{promotionView: viewPromotion(p)}
	if p.State == fleet.PromotionAwaitingApproval && p.Kind == fleet.PromotionRevision {
		engine, err := s.engine()
		if err != nil {
			return err
		}
		impacts, err := engine.PromotionImpact(req.r.Context(), p.ID)
		if err != nil {
			return err
		}
		for _, i := range impacts {
			out.Impact = append(out.Impact, clusterImpactView{Cluster: i.Cluster, From: i.From, impactView: viewImpact(i.Impact)})
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

// decide checks a decision on a promotion: one of a Revision names the
// digest the principal was shown, one of definitions none.
func decide(p fleet.Promotion, d controlstore.Digest) error {
	if p.Kind == fleet.PromotionDefinitions && !d.IsZero() {
		return errcode.Errorf(access.CodeInvalid, "promotion %s changes definitions and has no digest", p.ID)
	}
	if p.Kind != fleet.PromotionDefinitions && d.IsZero() {
		return errcode.Wrap(access.CodeInvalid, errNoDigest)
	}
	return nil
}

// approvePromotion approves a promotion once for every Cluster of its
// Environment, or for the definition changes it holds.
func (s *Server) approvePromotion(w http.ResponseWriter, req *request) error {
	var in approvalRequest
	return s.decidePromotion(w, req, &in, func(ctx context.Context, e Rollouts, p fleet.Promotion) (fleet.Promotion, error) {
		if err := decide(p, in.Digest); err != nil {
			return p, err
		}
		return e.ApprovePromotion(ctx, p.ID, in.Digest, req.operator())
	})
}

// rejectPromotion turns down a promotion that did not start.
func (s *Server) rejectPromotion(w http.ResponseWriter, req *request) error {
	var in rejectRequest
	return s.decidePromotion(w, req, &in, func(ctx context.Context, e Rollouts, p fleet.Promotion) (fleet.Promotion, error) {
		if err := decide(p, in.Digest); err != nil {
			return p, err
		}
		return e.RejectPromotion(ctx, p.ID, in.Digest, in.Reason, req.operator())
	})
}

// retryPromotion runs a stopped promotion again.
func (s *Server) retryPromotion(w http.ResponseWriter, req *request) error {
	return s.decidePromotion(w, req, nil, func(ctx context.Context, e Rollouts, p fleet.Promotion) (fleet.Promotion, error) {
		return e.RetryPromotion(ctx, p.ID, req.operator())
	})
}

// decidePromotion runs an action on the promotion a request names, with the
// request's body decoded into in unless that is nil, and answers the
// promotion as the action left it.
func (s *Server) decidePromotion(w http.ResponseWriter, req *request, in any, act func(context.Context, Rollouts, fleet.Promotion) (fleet.Promotion, error)) error {
	engine, err := s.engine()
	if err != nil {
		return err
	}
	p, err := s.promotion(req)
	if err != nil {
		return err
	}
	if in != nil {
		if err := decode(req.r, in); err != nil {
			return err
		}
	}
	if p, err = act(req.r.Context(), engine, p); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, viewPromotion(p))
}
