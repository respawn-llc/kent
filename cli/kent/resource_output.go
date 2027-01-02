package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"core/shared/config"
	"core/shared/protoapi"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/serverapi"
)

type resourceCommandOutput struct {
	stdout, stderr io.Writer
	json           bool
}

func writeResourceCompletionBlockers(stderr io.Writer, err error) bool {
	var blockers *serverapi.ResourceBlockers
	if !errors.As(err, &blockers) {
		return false
	}
	fmt.Fprintln(stderr, "Completion blocked. Check which work still needs these resources. Once finished, run in the owning Session:")
	for _, name := range blockers.Held {
		fmt.Fprintf(stderr, "  Release: %s\n", serverapi.ShellCommand(config.Command, "resource", "release", "--", name))
	}
	for _, name := range blockers.Pending {
		fmt.Fprintf(stderr, "  Cancel pending claim: %s\n", serverapi.ShellCommand(config.Command, "resource", "cancel", "--", name))
	}
	fmt.Fprintln(stderr, "Then retry completion.")
	return true
}

type resourceGrantJSON struct {
	Owner   string    `json:"owner"`
	Slot    uint64    `json:"slot"`
	GrantID uint64    `json:"grant_id"`
	Since   time.Time `json:"since"`
}

func resourceGrantResult(grant *resourcepb.Grant) resourceGrantJSON {
	return resourceGrantJSON{
		Owner: grant.Owner.SessionId, Slot: grant.Slot, GrantID: grant.GrantId, Since: grant.Since.AsTime(),
	}
}

func (out resourceCommandOutput) claim(response *resourcepb.ClaimSuccess) int {
	const guidance = "This Session owns the grant across shell exits. It has no expiry. Release it when all work using the slot finishes."
	for _, warning := range response.Warnings {
		switch warning {
		case resourcepb.Warning_WARNING_CAPACITY_IGNORED:
			writeResourceCapacityWarning(out.stderr, response.Name, response.Capacity)
		case resourcepb.Warning_WARNING_OVERFLOW:
			fmt.Fprintf(out.stderr, "Warning: %q is at capacity; granted overflow slot %d\n", response.Name, response.Grant.Slot)
		default:
			fmt.Fprintf(out.stderr, "Warning: unexpected resource warning %s\n", warning)
		}
	}
	if out.json {
		if response.Acquired {
			fmt.Fprintln(out.stderr, guidance)
		}
		return writeCommandJSON(out.stdout, out.stderr, struct {
			Name     string `json:"name"`
			Capacity uint64 `json:"capacity"`
			Acquired bool   `json:"acquired"`
			resourceGrantJSON
		}{response.Name, response.Capacity, response.Acquired, resourceGrantResult(response.Grant)})
	}
	action := "Already holding"
	if response.Acquired {
		action = "Claimed"
	}
	fmt.Fprintf(out.stdout, "%s %q: session %s, slot %d, grant %d, capacity %d\n", action, response.Name,
		resourceSessionSelector(response.Grant.Owner), response.Grant.Slot, response.Grant.GrantId, response.Capacity)
	if response.Acquired {
		fmt.Fprintln(out.stdout, guidance)
	}
	return 0
}

func writeResourceCapacityWarning(stderr io.Writer, name string, capacity uint64) {
	fmt.Fprintf(stderr, "Warning: --max was ignored for %q; registered capacity is %d\n", name, capacity)
}

func (out resourceCommandOutput) change(field string, changed bool, name, success, noop string) int {
	if out.json {
		return writeCommandJSON(out.stdout, out.stderr, map[string]any{field: changed, "name": name})
	}
	if changed {
		fmt.Fprintf(out.stdout, "%s %q\n", success, name)
	} else {
		fmt.Fprintf(out.stdout, "%s %q\n", noop, name)
	}
	return 0
}

type resourcePoolJSON struct {
	Name     string               `json:"name"`
	Capacity uint64               `json:"capacity"`
	Holders  []resourceHolderJSON `json:"holders"`
	Queue    []resourceWaiterJSON `json:"queue"`
}

type resourceHolderJSON struct {
	resourceGrantJSON
	OwnerShortID *int64 `json:"owner_short_id,omitempty"`
}

type resourceWaiterJSON struct {
	Owner    string    `json:"owner"`
	Deadline time.Time `json:"deadline"`
	Blockers []string  `json:"blockers"`
}

func resourcePoolResult(pool *resourcepb.Pool) resourcePoolJSON {
	result := resourcePoolJSON{
		Name: pool.Name, Capacity: pool.Capacity,
		Holders: make([]resourceHolderJSON, 0, len(pool.Holders)),
		Queue:   make([]resourceWaiterJSON, 0, len(pool.Queue)),
	}
	for _, grant := range pool.Holders {
		result.Holders = append(result.Holders, resourceHolderJSON{
			resourceGrantJSON: resourceGrantResult(grant),
			OwnerShortID:      grant.Owner.ShortId,
		})
	}
	for _, waiter := range pool.Queue {
		item := resourceWaiterJSON{
			Owner: waiter.Owner.SessionId, Deadline: waiter.Deadline.AsTime(),
			Blockers: make([]string, 0, len(waiter.Blockers)),
		}
		for _, blocker := range waiter.Blockers {
			item.Blockers = append(item.Blockers, blocker.SessionId)
		}
		result.Queue = append(result.Queue, item)
	}
	return result
}

func (out resourceCommandOutput) list(pools []*resourcepb.Pool) int {
	if out.json {
		results := make([]resourcePoolJSON, 0, len(pools))
		for _, pool := range pools {
			results = append(results, resourcePoolResult(pool))
		}
		return writeCommandJSON(out.stdout, out.stderr, struct {
			Resources []resourcePoolJSON `json:"resources"`
		}{Resources: results})
	}
	if len(pools) == 0 {
		fmt.Fprintln(out.stdout, "No resources registered")
	}
	for _, pool := range pools {
		writeResourcePoolSummary(out.stdout, pool)
	}
	return 0
}

func (out resourceCommandOutput) inspect(pool *resourcepb.Pool) int {
	if out.json {
		return writeCommandJSON(out.stdout, out.stderr, resourcePoolResult(pool))
	}
	writeResourcePoolSummary(out.stdout, pool)
	now := time.Now()
	for _, grant := range pool.Holders {
		age := max(0, now.Sub(grant.Since.AsTime())).Truncate(time.Second)
		fmt.Fprintf(out.stdout, "  Slot %d: session %s, grant %d, held for %s\n",
			grant.Slot, resourceSessionSelector(grant.Owner), grant.GrantId, age)
	}
	for i, waiter := range pool.Queue {
		fmt.Fprintf(out.stdout, "  Queue %d: session %s, deadline %s", i+1,
			resourceSessionSelector(waiter.Owner), waiter.Deadline.AsTime().Format(time.RFC3339))
		if len(waiter.Blockers) > 0 {
			fmt.Fprintf(out.stdout, ", blocked by %s", resourceSessionSelectors(waiter.Blockers))
		}
		fmt.Fprintln(out.stdout)
	}
	return 0
}

func writeResourcePoolSummary(w io.Writer, pool *resourcepb.Pool) {
	fmt.Fprintf(w, "%q: %d held, capacity %d, %d waiting\n", pool.Name, len(pool.Holders), pool.Capacity, len(pool.Queue))
}

func resourceSessionSelector(owner *sharedpb.SessionIdentity) string {
	return protoapi.SessionIdentityFromProto(owner.SessionId, owner.ShortId).String()
}

func resourceSessionSelectors(sessions []*sharedpb.SessionIdentity) string {
	selectors := make([]string, 0, len(sessions))
	for _, session := range sessions {
		selectors = append(selectors, resourceSessionSelector(session))
	}
	return strings.Join(selectors, ", ")
}

type resourceFailureJSON struct {
	Code    string                   `json:"code"`
	Message string                   `json:"message"`
	Pool    *resourcePoolJSON        `json:"pool,omitempty"`
	Cycle   []resourceDependencyJSON `json:"cycle,omitempty"`
}

type resourceDependencyJSON struct {
	From        string  `json:"from"`
	FromShortID *int64  `json:"from_short_id,omitempty"`
	To          string  `json:"to"`
	ToShortID   *int64  `json:"to_short_id,omitempty"`
	Resource    *string `json:"resource,omitempty"`
}

func (out resourceCommandOutput) requestFailure(ctx context.Context, name string, err error) int {
	detail := serverapi.ResourceFailureDetails(err)
	if detail == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return out.failure(130, "interrupted", err)
		}
		return out.failure(1, "request_failed", err)
	}
	if detail.IgnoredMaxCapacity != nil {
		writeResourceCapacityWarning(out.stderr, name, *detail.IgnoredMaxCapacity)
	}
	code, message := resourceFailureMessage(detail, name)
	if !out.json {
		fmt.Fprintln(out.stderr, message)
		if detail.Kind == resourcepb.FailureKind_FAILURE_KIND_UNAVAILABLE && len(detail.GetPool().GetHolders()) > 0 {
			holders := make([]*sharedpb.SessionIdentity, 0, len(detail.Pool.Holders))
			for _, holder := range detail.Pool.Holders {
				holders = append(holders, holder.Owner)
			}
			fmt.Fprintf(out.stderr, "Current holders: %s\n", resourceSessionSelectors(holders))
		}
		if detail.Cycle != nil {
			writeResourceCycle(out.stderr, detail.Cycle)
		}
		return 1
	}
	result := resourceFailureJSON{Code: code, Message: message}
	if detail.Pool != nil {
		pool := resourcePoolResult(detail.Pool)
		result.Pool = &pool
	}
	result.Cycle = resourceCycleResult(detail.Cycle)
	return out.failureJSON(1, result)
}

const unavailableResourceCallerMessage = "The invoking Session is unavailable"

func resourceFailureMessage(detail *resourcepb.Failure, name string) (string, string) {
	switch detail.Kind {
	case resourcepb.FailureKind_FAILURE_KIND_UNAVAILABLE:
		return "unavailable", fmt.Sprintf("No slot available on %q", name)
	case resourcepb.FailureKind_FAILURE_KIND_ALREADY_PENDING:
		return "already_pending", fmt.Sprintf("This Session is already waiting for %q", name)
	case resourcepb.FailureKind_FAILURE_KIND_WAIT_EXPIRED:
		return "wait_expired", fmt.Sprintf("Timed out waiting for a slot on %q", name)
	case resourcepb.FailureKind_FAILURE_KIND_WAIT_CANCELED:
		return "wait_canceled", fmt.Sprintf("The pending claim for %q was canceled", name)
	case resourcepb.FailureKind_FAILURE_KIND_LIMIT_REACHED:
		return "limit_reached", fmt.Sprintf("The server has reached its registered resource limit; could not register %q", name)
	case resourcepb.FailureKind_FAILURE_KIND_NOT_FOUND:
		return "not_found", fmt.Sprintf("Resource %q is not registered", name)
	case resourcepb.FailureKind_FAILURE_KIND_POSSIBLE_DEADLOCK:
		return "possible_deadlock", fmt.Sprintf("Waiting for %q would create a possible deadlock. Use --force to wait anyway.", name)
	case resourcepb.FailureKind_FAILURE_KIND_CALLER_UNAVAILABLE:
		return "caller_unavailable", unavailableResourceCallerMessage
	default:
		return "request_failed", fmt.Sprintf("Unexpected resource failure: %s", detail.Kind)
	}
}

func resourceCycleResult(cycle *resourcepb.Cycle) []resourceDependencyJSON {
	var result []resourceDependencyJSON
	for _, edge := range cycle.GetEdges() {
		result = append(result, resourceDependencyJSON{
			From: edge.From.SessionId, FromShortID: edge.From.ShortId,
			To: edge.To.SessionId, ToShortID: edge.To.ShortId,
			Resource: edge.Resource,
		})
	}
	return result
}

func writeResourceCycle(stderr io.Writer, cycle *resourcepb.Cycle) {
	for _, edge := range cycle.GetEdges() {
		reason := "Run observation"
		if edge.Resource != nil {
			reason = fmt.Sprintf("resource %q", *edge.Resource)
		}
		fmt.Fprintf(stderr, "  Session %s waits for session %s (%s)\n",
			resourceSessionSelector(edge.From), resourceSessionSelector(edge.To), reason)
	}
}

func (out resourceCommandOutput) failure(exitCode int, code string, err error) int {
	if !out.json {
		fmt.Fprintln(out.stderr, err)
		return exitCode
	}
	return out.failureJSON(exitCode, resourceFailureJSON{Code: code, Message: err.Error()})
}

func (out resourceCommandOutput) failureJSON(exitCode int, failure resourceFailureJSON) int {
	if code := writeCommandJSON(out.stdout, out.stderr, map[string]resourceFailureJSON{"error": failure}); code != 0 {
		return code
	}
	return exitCode
}
