# Shared Resource Leases

## Scope and lifetime

Six QA agents can share two emulators by claiming the same resource name with a capacity of two. The first two owners get different slots. Their scripts map each slot to a distinct emulator. The other four can wait in order. The same mechanism can limit concurrent test runs without identifying any physical device.

- Kent must coordinate arbitrary nonempty resource IDs across all Projects, worktrees and Sessions served by one running server.
- Kent must treat each ID as an opaque name, not a device, file, process, workspace path or configuration key.
- Claims must be advisory. Kent must neither provision nor control the underlying resource. A caller that ignores the convention can still use it.
- One server-wide authority must decide ownership, capacity, queue order and lifetime in memory.
- Kent must clear **all** leases, queues, capacities and grant counters when the server exits.
- Kent must not persist lease state in a database, a file or any other store. It must not reconstruct claims from saved Sessions, shell logs, reminders or conversation history.
- A server restart must leave every resource unclaimed. A historical grant or reminder must not establish current ownership.

## Registration and slots

- The first successful claim must register the resource without setup or configuration. The first claimant must choose a positive capacity with `--max N` or accept the default of one.
- Kent must allow at most 1,000 simultaneously registered resource IDs. At the limit it must reject creation of another ID without preventing claims on existing IDs or cleanup.
- While a resource is registered, Kent must ignore later explicit capacity arguments and warn the caller of the effective capacity. It must not resize the pool.
- A handoff to a queued claimant must preserve capacity. When no owner or waiter is left, Kent must discard the registration so the next claimant can choose a new capacity.
- Each successful new claim must grant one distinct, stable, one-based slot and a short positive numeric grant ID. Grant IDs must be unique within the server lifetime.
- Repeating a claim for the same resource and owner must succeed as a no-op. Kent must return the same grant and slot with `acquired: false`. It must not add a hold, require another release or create another queue position.
- Capacity must count Sessions, not shell processes. Scripts within the same Session can use the same grant.
- Releasing a slot must not renumber other live slots. A later acquisition of a freed slot must have a different grant ID.

## Who owns a claim

- A command in an agent shell must use the Session identified by `KENT_SESSION_ID`. Scripts that the agent launches must act for that same Session.
- Only the calling Session may own a grant or pending claim. Kent must reject a mutation without that Session identity. An agent must not use `--force` to impersonate another Session or release its lease.

## Agent discovery

- The built-in Kent dogfooding skill must make shared resource coordination discoverable from its model-visible description and explain it in the skill body.
- The skill must tell agents to find the Project's shared resource convention in its instructions, prefer the shared command if provided, and otherwise use the same resource name and slot mapping across worktrees. It must tell agents how to inspect the pool and contact holders by numeric Session ID.

## CLI and scripted use

```text
kent resource claim android --max 2 --wait 90m
kent resource release android
```

The first command requests a device slot for up to 90 minutes of waiting. That duration does not limit use of the device. The second command releases the calling Session's slot.

- The CLI must support claiming, listing, inspecting ownership and queues, releasing a lease and cancelling a pending claim. Callers must be able to inspect resources without acquiring them.
- Claim results must distinguish a new acquisition from reuse and identify the resource, effective capacity, owner, slot and grant ID.
- On a new acquisition, the CLI must explain that the lease belongs to the Session, has no expiry, and survives the claiming shell exiting. The explanation must not alter machine-readable stdout.
- Inspection must show holders, lease age, waiting order and blockers. It must identify Sessions by their [ordinary CLI selectors](cli-commands.md#session-selectors-and-presentation).
- The CLI must support both human output and machine-readable results for scripts. Warnings and progress must not contaminate machine-readable stdout.
- `kent resource release <id>` must release the Session's current lease by resource name.
- Scripts must be able to release a specific grant conditionally. Within one server lifetime, a delayed cleanup for a previous grant must not release its replacement. An exact grant ID must not be treated as a cleanup reference across server lifetimes.
- A script must be able to distinguish an acquisition it should clean up from one held by its caller. Reuse must not transfer cleanup responsibility.
- By default, an unavailable claim must fail immediately without joining the queue. Its output must identify the current holders by short ID so agents can contact them.

## Waiting and overrides

- `kent resource claim <id> --wait <duration>` must require a finite total wait duration. The CLI must block until grant, timeout, cancellation or failure.
- Kent must grant each free slot to the first waiting claimant in first-in, first-out order. A later ordinary claim must not take a slot ahead of an earlier waiter.
- While waiting, the CLI must report progress to stderr every 15 minutes. Agents must be able to check the same running shell at that interval without a new claim, a new deadline or a change of queue position.
- The deadline must end only the outstanding wait. It must not expire an acquired lease. An owner must be able to cancel its wait explicitly.
- Disconnecting the CLI, cancelling a subscription or ending observation must not cancel a pending claim or release a grant. The server must grant the slot to the owner in turn even when the original CLI is gone.
- A repeated wait from the same Session must not create a new claim or change the original request.
- An ordinary CLI wait must use normal foreground and background shell behavior. It must not by itself suspend a running Workflow agent or free its agent capacity.
- An immediate `claim --force` must allow an agent to exceed capacity with a warning and a distinct overflow slot when necessary. It must not evict an owner, change the configured capacity or reuse an occupied slot.
- With `--wait`, `--force` must override only the possible-cycle rejection below. It must preserve queue order, capacity and the requested deadline.

## Possible deadlocks

- Kent must reject the new wait that would close a possible dependency cycle before accepting it. Earlier claims and waits must stay intact.
- Kent must consider Session owners, holders of requested slots, earlier FIFO waiters and explicit `kent run wait` and `kent run watch` operations.
- The check must work in either order. If A holds the device and B waits for it, A must not silently start waiting for B. If A already waits for B, Kent must check B's later wait for the device.
- Kent must reject a possible cycle even if another owner in a multi-slot pool could independently free a slot.
- A rejection must explain that the cycle is possible, identify the chain with resource names and short IDs, and explain the deliberate `--force` override where permitted.
- `kent run wait` and `kent run watch` must accept `--force` for this check. A forced wait must warn the caller. It must not bypass an existing self-wait prohibition or ownership check.
- A wait must stop contributing dependencies when it ends. Ending an observation removes that observation's dependency, not an independent server-owned claim.
- Kent must not infer a wait from arbitrary shell code or from launching a subagent. These checks do not guarantee progress for work outside Kent's view.

## Session completion and interruption

- Before voluntary Goal or Agent Node completion, Kent must reject completion if the Session holds a lease or has a pending claim.
- A resource rejection must identify each blocker, tell the agent how to release it or cancel its wait if no longer needed, and advise checking work that may still use the resource.
- On the first attempt to finish a headless Run with live claims, Kent must refuse the finish and keep the same Run open for work or cleanup. The attempt must not count as a finished turn or produce a successful final result.
- The refusal must warn that the next attempt to finish the Run will release any remaining leases and cancel any remaining waits without stopping independent background work.
- After that refusal, Kent must accept the next actual Run finish. Kent must use its nonblank final answer as the Run result, or use the most recent prior nonblank final from the same Run if the answer is empty.
- On that finish, Kent must immediately release the Session's remaining leases and cancel its remaining waits. Run, Wait, and Watch must show a warning separate from the answer that identifies only the leases Kent released and the waits Kent cancelled. If nothing was cleared, Kent must omit the cleanup warning.
- The same check must cover every [Agent Node completion mode](workflow-orchestration.md#node-completion), including `kent task complete`. It must apply to the completing Session, not unrelated branches.
- Finishing a headless run must not delete the Session.
- Ordinary interactive turn end, client detachment and idle Runtime retirement must not release leases. A background shell may still be using the resource.
- Stopping active execution, interruption, execution failure, Session archive or deletion must automatically release that Session's leases and cancel its pending claims. Cleanup must not depend on a human command. An idle `kent run stop` remains a no-op.
- Releasing a lease must not stop an independent background shell. On the next authorized model work after interruption, Kent must tell the agent which resources it lost. It must never restart a stopped agent just to clean up.
- Kent must deliver lost-resource details through ordinary developer context. Pending details must survive Runtime replacement within the same server lifetime. A server restart discards undelivered details.

## Developer reminders

- When an ordinary interactive agent ends its turn still holding newly acquired leases, Kent must preserve its answer and immediately give it one developer follow-up about those holdings.
- The reminder must let the agent use or release the lease, or deliberately stay idle by ending with an empty answer. Keeping the same lease must not trigger another follow-up.
- Kent must not wake the agent periodically, repeat the reminder just because another message arrived or schedule reminders by model step count.
- Kent must report changes to grants and pending claims during authorized model work. After compaction, it must provide a fresh developer reminder like the [running-shell reminder](core-runtime-tools.md#compaction). It must list current grants with their slots, grant IDs and release commands, and separately list outstanding waits with their resource names, deadlines, holder [Session selectors](cli-commands.md#session-selectors-and-presentation) and inspection and cancellation commands.
- Kent must show pending claims even when the Session has no grants or the original CLI disconnected. After promotion, cancellation or timeout, subsequent reminders must reflect the current state. The reason for the work belongs in ordinary agent handoff context, not a required claim purpose.
- Kent must omit an empty current-claims snapshot. It must deliver reminders through the ordinary developer context and steering rules without rewriting previous messages.
