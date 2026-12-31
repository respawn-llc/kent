package runtimecontrol

import (
	"context"
	"errors"

	"core/server/leases"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/protoapi"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Service) cycleFailure(ctx context.Context, cycle []leases.Dependency) error {
	var ids []runtimeids.SessionID
	for _, edge := range cycle {
		ids = append(ids, edge.From)
	}
	identities, err := s.metadata.SessionIdentities(ctx, ids)
	if err != nil {
		return err
	}
	chain := &resourcepb.Cycle{}
	for _, edge := range cycle {
		chain.Edges = append(chain.Edges, &resourcepb.Dependency{From: resourceIdentity(identities[edge.From]), To: resourceIdentity(identities[edge.To]), Resource: edge.Resource})
	}
	return &serverapi.ResourceError{Details: &resourcepb.Failure{Kind: resourcepb.FailureKind_FAILURE_KIND_POSSIBLE_DEADLOCK, Cycle: chain}}
}

func resourceFailure(kind resourcepb.FailureKind, pool *resourcepb.Pool) error {
	return &serverapi.ResourceError{Details: &resourcepb.Failure{Kind: kind, Pool: pool}}
}

func (s *Service) ClaimResource(ctx context.Context, req *resourcepb.ClaimRequest) (*resourcepb.ClaimSuccess, error) {
	options := leases.Options{Max: req.Max, Force: req.Force}
	if req.Wait != nil {
		options.Wait = new(req.Wait.AsDuration())
	}
	id := runtimeids.SessionIDFromProto(req.CallerSessionId)
	claim, err := s.authority.ClaimResource(ctx, s.metadata, id, req.Name, options)
	if errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, sessionruntime.ErrSessionStartsBlocked) {
		return nil, resourceFailure(resourcepb.FailureKind_FAILURE_KIND_CALLER_UNAVAILABLE, nil)
	}
	if err != nil {
		return nil, err
	}
	r, err := claim.Await(ctx)
	if err != nil {
		return nil, err
	}
	failure := func(kind resourcepb.FailureKind, pool *resourcepb.Pool) error {
		detail := &resourcepb.Failure{Kind: kind, Pool: pool}
		if r.IgnoredMax {
			detail.IgnoredMaxCapacity = r.Capacity
		}
		return &serverapi.ResourceError{Details: detail}
	}
	switch {
	case r.Cycle != nil:
		err := s.cycleFailure(ctx, r.Cycle)
		if e, ok := err.(*serverapi.ResourceError); ok && r.IgnoredMax {
			e.Details.IgnoredMaxCapacity = r.Capacity
		}
		return nil, err
	case r.Limited:
		return nil, failure(resourcepb.FailureKind_FAILURE_KIND_LIMIT_REACHED, nil)
	case r.Expired:
		return nil, failure(resourcepb.FailureKind_FAILURE_KIND_WAIT_EXPIRED, nil)
	case r.Canceled:
		return nil, failure(resourcepb.FailureKind_FAILURE_KIND_WAIT_CANCELED, nil)
	case r.Grant == nil:
		kind := resourcepb.FailureKind_FAILURE_KIND_UNAVAILABLE
		if r.AlreadyPending {
			kind = resourcepb.FailureKind_FAILURE_KIND_ALREADY_PENDING
		}
		return nil, failure(kind, resourcePool(r.Pool))
	}
	out := &resourcepb.ClaimSuccess{Name: req.Name, Capacity: *r.Capacity, Grant: resourceGrant(*r.Grant), Acquired: r.Acquired}
	if r.IgnoredMax {
		out.Warnings = append(out.Warnings, resourcepb.Warning_WARNING_CAPACITY_IGNORED)
	}
	if r.Overflow {
		out.Warnings = append(out.Warnings, resourcepb.Warning_WARNING_OVERFLOW)
	}
	return out, nil
}

func (s *Service) ReleaseResource(_ context.Context, req *resourcepb.ReleaseRequest) (*resourcepb.ReleaseSuccess, error) {
	return &resourcepb.ReleaseSuccess{Released: s.authority.Leases().Release(runtimeids.SessionIDFromProto(req.CallerSessionId), req.Name, req.GrantId)}, nil
}
func (s *Service) CancelResourceClaim(_ context.Context, req *resourcepb.CancelRequest) (*resourcepb.CancelSuccess, error) {
	return &resourcepb.CancelSuccess{Canceled: s.authority.Leases().Cancel(runtimeids.SessionIDFromProto(req.CallerSessionId), req.Name)}, nil
}
func (s *Service) ListResources(_ context.Context, _ *emptypb.Empty) (*resourcepb.ListSuccess, error) {
	out := &resourcepb.ListSuccess{}
	for _, v := range s.authority.Leases().List() {
		out.Resources = append(out.Resources, resourcePool(v))
	}
	return out, nil
}
func (s *Service) InspectResource(_ context.Context, req *resourcepb.InspectRequest) (*resourcepb.InspectSuccess, error) {
	v := s.authority.Leases().Inspect(req.Name)
	if v == nil {
		return nil, resourceFailure(resourcepb.FailureKind_FAILURE_KIND_NOT_FOUND, nil)
	}
	return &resourcepb.InspectSuccess{Pool: resourcePool(v)}, nil
}
func resourceIdentity(i runtimeids.SessionIdentity) *sharedpb.SessionIdentity {
	return &sharedpb.SessionIdentity{SessionId: i.ID.String(), ShortId: protoapi.SessionShortIDToProto(i.ShortID)}
}
func resourceGrant(g leases.Grant) *resourcepb.Grant {
	return &resourcepb.Grant{Owner: resourceIdentity(g.Session), GrantId: g.ID, Slot: g.Slot, Since: timestamppb.New(g.Since)}
}
func resourcePool(v *leases.View) *resourcepb.Pool {
	pool := &resourcepb.Pool{Name: v.Name, Capacity: v.Capacity}
	for _, g := range v.Holders {
		pool.Holders = append(pool.Holders, resourceGrant(g))
	}
	for _, q := range v.Queue {
		waiter := &resourcepb.Waiter{Owner: resourceIdentity(q.Session), Deadline: timestamppb.New(q.Deadline)}
		for identity := range v.Blockers(q.Session.ID) {
			waiter.Blockers = append(waiter.Blockers, resourceIdentity(identity))
		}
		pool.Queue = append(pool.Queue, waiter)
	}
	return pool
}
