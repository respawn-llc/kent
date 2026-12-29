# Shared Resource Leases

## Scope and lifetime

Six QA agents can share two emulators by claiming the same resource name with a capacity of two. The first two owners get different slots. Their scripts map each slot to a distinct emulator. The other four can wait in order. The same mechanism can limit concurrent test runs without identifying any physical device.

- Kent must coordinate arbitrary nonempty resource IDs across all Projects, worktrees, Tasks and Sessions served by one running server.
- Kent must treat each ID as an opaque name, not a device, file, process, workspace path or configuration key.
- Claims must be advisory. Kent must neither provision nor control the underlying resource. A caller that ignores the convention can still use it.
- One server-wide authority must decide ownership, capacity, queue order and lifetime in memory.
- Kent must clear **all** leases, queues, capacities, grant counters and intentions to reclaim resources when the server exits.
- Kent must not persist lease state in a database, a file or any other store. It must not reconstruct claims from saved Tasks, Sessions, shell logs, reminders or conversation history.
- A server restart must leave every resource unclaimed, including resources previously held by interrupted Tasks. A historical grant or reminder must not establish current ownership.

## Registration and slots

- The first successful claim must register the resource without setup or configuration. The first claimant must choose a positive capacity with `--max N` or accept the default of one.
- Kent must allow at most 1,000 simultaneously registered resource IDs. At the limit it must reject creation of another ID without preventing claims on existing IDs or cleanup.
- While a resource is registered, Kent must ignore later explicit capacity arguments and warn the caller of the effective capacity. It must not resize the pool.
- A handoff to a queued claimant must preserve capacity. When no owner or waiter is left, Kent must discard the registration so the next claimant can choose a new capacity.
- Each successful new claim must grant one distinct, stable, one-based slot and a short positive numeric grant ID. Grant IDs must be unique within the server lifetime.
- Repeating a claim for the same resource and owner must succeed as a no-op. Kent must return the same grant and slot with `acquired: false`. It must not add a hold, require another release or create another queue position.
- Capacity must count owners, not shell processes. Scripts within the same Session can use the same grant. Parallel Sessions sharing a Task grant do not exclude one another.
- Releasing a slot must not renumber other live slots. A later acquisition of a freed slot must have a different grant ID.

## Who owns a claim

- A command in an agent shell must use the Session identified by `KENT_SESSION_ID`. Scripts that the agent launches must act for that same Session.
- The server must resolve the Session's associated Task when applicable. Task membership alone must not give a Session control over another Session's private lease.
- A plain claim must reuse the current Task's lease for that ID if one exists. It must report the Task as owner and `acquired: false`. Otherwise it must claim for the Session.
- `--task` must select the caller's current Task. A standalone [Script Node](workflow-orchestration.md#script-nodes) must use its existing `KENT_WORKFLOW_TASK_ID` to claim for the Task without a Session.
- A Script Node must be able to acquire a Task lease before the first Agent Node starts. Kent must not create an agent Session or reserve a slot for a future Session to do so.
- Kent must reject a mutation without the applicable owner identity. An agent must not use `--force` to impersonate another owner or release its lease.
- The current Task's grants and changes must be visible to all its active agent Sessions. A new assignment must receive the current Task holdings before using them.

## CLI and scripted use

```text
kent resource claim android --max 2 --wait 90m
kent resource claim android --task
kent resource release android --task
```

The first command requests a device slot for up to 90 minutes of waiting. That duration does not limit use of the device. The second and third commands illustrate Task ownership independently of the first.

- The CLI must support claiming, listing, inspecting ownership and queues, releasing a lease and cancelling a pending claim. Callers must be able to inspect resources without acquiring them.
- Claim results must distinguish a new acquisition from reuse and identify the resource, effective capacity, owner, slot and grant ID.
- Inspection must show holders, lease age, waiting order and blockers. It must identify Sessions by Session Short ID and Tasks by Task Short ID where applicable, including the associated Task of a Session owner.
- The CLI must support both human output and machine-readable results for scripts. Warnings and progress must not contaminate machine-readable stdout.
- `kent resource release <id>` must release the Session's current lease by resource name. Releasing a Task lease must require an explicit `--task`, including when a plain claim reused that lease.
- Scripts must be able to release a specific grant conditionally. A delayed cleanup for a previous grant must not release its replacement.
- A script must be able to distinguish an acquisition it should clean up from one held by its caller. Reuse must not transfer cleanup responsibility.
- By default, an unavailable claim must fail immediately without joining the queue. Its output must identify the current holders by short ID so agents can contact them.

## Waiting and overrides

- `kent resource claim <id> --wait <duration>` must require a finite total wait duration. The CLI must block until grant, timeout, cancellation or failure.
- Kent must grant each free slot to the first waiting claimant in first-in, first-out order. A later ordinary claim must not take a slot ahead of an earlier waiter.
- While waiting, the CLI must report progress to stderr every 15 minutes. Agents must be able to check the same running shell at that interval without a new claim, a new deadline or a change of queue position.
- The deadline must end only the outstanding wait. It must not expire an acquired lease. An owner must be able to cancel its wait explicitly.
- Disconnecting the CLI, cancelling a subscription or ending observation must not cancel a pending claim or release a grant. The server must grant the slot to the owner in turn even when the original CLI is gone.
- An ordinary CLI wait must use normal foreground and background shell behavior. It must not by itself suspend a running Workflow agent or free its agent capacity.
- An immediate `claim --force` must allow an agent to exceed capacity with a warning and a distinct overflow slot when necessary. It must not evict an owner, change the configured capacity or reuse an occupied slot.
- With `--wait`, `--force` must override only the possible-cycle rejection below. It must preserve queue order, capacity and the requested deadline.

## Possible deadlocks

- Kent must reject the new wait that would close a possible dependency cycle before accepting it. Earlier claims and waits must stay intact.
- Kent must consider Session and Task owners, holders of requested slots, earlier FIFO waiters, Task reacquisition and explicit `kent run wait`, `kent run watch`, `kent task wait` and `kent task watch` operations.
- The check must work in either order. If A holds the device and B waits for it, A must not silently start waiting for B. If A already waits for B, Kent must check B's later wait for the device.
- Kent must reject a possible cycle even if another owner in a multi-slot pool could independently free a slot.
- A rejection must explain that the cycle is possible, identify the chain with resource names and short IDs, and explain the deliberate `--force` override where permitted.
- The four explicit wait and watch commands must accept `--force` for this check. A forced wait must warn the caller. It must not bypass an existing self-wait prohibition or ownership check.
- A wait must stop contributing dependencies when it ends. Ending an observation removes that observation's dependency, not an independent server-owned claim.
- Kent must not infer a wait from arbitrary shell code or from launching a subagent. These checks do not guarantee progress for work outside Kent's view.

## Session completion and interruption

- Before voluntary Goal completion, Agent Node completion or the end of a headless run, Kent must reject completion if the Session still holds a lease or has a pending claim.
- The rejection must identify each blocker and tell the agent how to release it or cancel its wait. The agent must be able to act on the rejection before trying to finish again.
- The same check must cover every [Agent Node completion mode](workflow-orchestration.md#node-completion), including `kent task complete`. It must apply to the completing Session, not unrelated branches.
- Task-owned leases must not block Goal or Node completion. Finishing a headless run must not delete the Session.
- Ordinary interactive turn end, client detachment and idle Runtime retirement must not release leases. A background shell may still be using the resource.
- Stop, interruption, execution failure, Session archive or deletion must automatically release that Session's leases and cancel its pending claims. Cleanup must not depend on a human command.
- Releasing a lease must not stop an independent background shell. On the next authorized model work after interruption, Kent must tell the agent which resources it lost. It must never restart a stopped agent just to clean up.

## Developer reminders

- When an ordinary interactive agent ends its turn still holding newly acquired leases, Kent must preserve its answer and immediately give it one developer follow-up about those holdings.
- The reminder must let the agent use or release the lease, or deliberately stay idle by ending with an empty answer. Keeping the same lease must not trigger another follow-up.
- Kent must not wake the agent periodically, repeat the reminder just because another message arrived or schedule reminders by model step count.
- Kent must report changed holdings and new Task assignments. After compaction it must provide a fresh developer reminder like the [running-shell reminder](core-runtime-tools.md#compaction), listing current Session and Task leases, owners, slots, grant IDs and how to release them.
- Kent must omit an empty holdings snapshot. It must deliver reminders through the ordinary developer context and steering rules without rewriting previous messages.

## Task interruption and continuation

- A Task lease must survive Script exit into an ordinary handoff, Agent Node completion and changes of assigned Session. The Task must be able to release it explicitly before reaching a Terminal Node.
- Task completion or deletion must release all Task leases, cancel pending Task claims and discard any intention to reacquire.
- Interrupting a single branch must not take a Task resource from another working branch. A live Question or command approval must not release a resource.
- When the Task as a whole stops for interruption or parks at a Workflow transition approval or manual gate, Kent must give back its slots. Only the running server may remember what the Task held for later reacquisition.
- On Resume or continuation within that server lifetime, the Task must reacquire its former resources before an Agent or Script uses them. It must request the entire set together at the back of each relevant queue. It must hold none of the set while waiting.
- An earlier request for a set must keep its place on every requested resource. Later ordinary requests must not pass it on any of them.
- Workflow Execution must report a live resource wait as Queued with its reason and blockers. Promoting a concurrency-limited Task must not bypass a resource wait.
- Desktop must explain the resource wait and offer Cancel wait instead of a concurrency override. Cancellation must remove the request and return the Task to interrupted. A queued wait alone must not authorize Interrupt.
- Task reacquisition must wait without a CLI claim deadline and continue automatically when the full set is available. This wait must take place before running-agent capacity is consumed.
- Reacquisition may assign any available slot. Before work continues, Kent must identify the current assignment and explicitly report the previous and new slot if they differ. Scripts must resolve the current slot each time. Neither the same slot nor the same resource name guarantees that prior device state survived.
