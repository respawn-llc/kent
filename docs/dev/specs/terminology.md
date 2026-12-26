Use these terms consistently in specs and product surfaces. These terms extend common English for Kent's domain.

## Provider Access

### Provider Connection

A named server-owned provider-access configuration containing provider implementation, endpoint, authentication selection, and connection/protocol capabilities. Agents and roles select it by its user-chosen configuration ID. Agent or role settings determine model and context policy.

### Reasoning Type

The provider-assigned compatibility type of saved reasoning or an encrypted native compaction checkpoint. Types are OpenAI, Anthropic, Grok, and unencrypted. A Reasoning Type is independent of a Provider Connection's user-chosen ID and the selected model. Matching types do not establish cross-account compatibility.

### Nano

A specially configured inference role that performs one model Step and returns its completed result to a consumer. Nano is not an Agent or subagent. Consumers supply task instructions and input and own result interpretation.

## Session identity

### Session Short ID

A positive incrementing number used to address a Session in CLI commands and agent-facing output. It is unique within a Kent persistence root and is never reassigned after deletion. The Session's UUID is its authoritative identity.

### Session link

A URL that addresses an existing Session by its full UUID. See [Session links](desktop-chat.md#session-links) for the accepted format.

## Shared resources

### Shared Resource

A name that Sessions and Tasks on one Kent server use to coordinate access to a limited number of slots. The caller decides what the name and each slot represent.

### Resource Lease

One Session's or Task's current claim on one slot of a Shared Resource. A slot number identifies a position in the pool. A grant ID identifies one acquisition of that slot.

## Workflow

### Task

A durable user-facing unit of work. A task owns its current workflow Nodes, task metadata, unresolved workflow interactions, comments, and Session associations. A Task may have several current Nodes while parallel work is active. Kent stores no separate history of completed Node execution or workflow movement.

### Task Dependency

A Project-scoped directed planning relationship from one Blocker Task to one Blocked Task. The ordered Blocker Task and Blocked Task identities identify the relationship. A Task Dependency has no separate product identity. It is satisfied when its Blocker Task is done and is unsatisfied otherwise.

### Blocker Task

The source Task in a Task Dependency. A Blocker Task must be done for that dependency to be satisfied.

### Blocked Task

The target Task in a Task Dependency. Unsatisfied Task Dependencies warn before Kent starts or manually moves the Blocked Task into executable work, but they do not prohibit that work.

### Task Short ID

A human-facing, project-scoped task identifier formed from the project key plus a project-local sequence, e.g. `KNT-123`. Assigned at task creation and immutable thereafter.

### Project Key

A human-facing, uppercase Project identifier and the prefix of new Task Short IDs. A Project Key is unique within a persistence root. **Project Short ID** is a synonym for Project Key.

### Workflow Version

A monotonic definition revision stored in a Workflow file. Its edit behavior follows [Definition revisions](declarative-workflows.md#definition-revisions). It is separate from the Workflow file schema version.

### Workflow schema version

The version of the public Workflow file format. Supported versions and migration behavior follow [File schema compatibility](declarative-workflows.md#file-schema-compatibility).

### Workflow

A durable directed graph that describes how tasks move through work. Workflows are top-level reusable definitions linked into projects.

### Applied Workflow definition

The complete Workflow definition accepted through Apply and used for Task operations. Editing its source file leaves this definition unchanged until a successful Apply.

### Execution Target Policy

A workflow-level rule for choosing where a task's executable nodes run. The five policies are no managed worktree, source `HEAD`, repository default branch, custom Git ref, and `ask_on_first_execution`, which asks the operator when an unlocked task first reaches executable work.

### Execution Target

The target-selection provenance locked to a task when its first executable action succeeds. For a managed target it records the requested Git revision and resolved commit while the current managed-worktree relation, root, and named branch may be conservatively restored or changed by the operator. A no-managed-worktree target follows the task's current source workspace. Later nodes and retries reuse the locked mode and managed selection provenance despite workflow edits or Git ref movement, except for unavailable-original-target replacement defined in [Workflow Orchestration](workflow-orchestration.md#execution-targets-and-worktrees).

### Execution Root

The directory Kent uses as the working directory and relative-path base for a Task's executable Nodes. It is the Task's source workspace when the Task uses no managed worktree and the managed worktree root otherwise.

### Worktree Base Dir

The server-configured canonical directory within which every Kent-managed Worktree root must resolve. The `worktrees.base_dir` setting configures it.

### Working Directory

The directory Kent uses as the shell working directory and relative-path base for a Session's tools. It may be the Session's Execution Target Root or one of its descendant directories.

### Execution Target Root

The Workspace root or current managed Worktree root that contains a Session's Working Directory. It is the Workspace root when the Session uses no managed Worktree.

### Main Workspace

The Workspace root a Session uses when it is not targeting another Worktree. Main Workspace identity belongs to Kent and is independent of Git's main worktree.

### Git main worktree

Git's non-linked worktree prepared by `git init` or `git clone`. A repository has one Git main worktree when it is not bare. The Git main worktree can differ from the Main Workspace when the Workspace root is a linked worktree.

### Workflow Draft

A Workflow definition that users can save while validation reports graph or Project errors. A Workflow Draft must have valid identifiers, valid references, unique keys, supported values, and exactly one Start Node, subject to the [Workflow file save exception](declarative-workflows.md#file-content).

### Validation Context

The operation for which Kent validates a Workflow, such as editing a draft, creating a Task, or starting work. The same validation issue can be informative for one operation and blocking for another.

### Project Workflow Link

An active association from a Project to a Workflow file location. Each Task belongs to one Project Workflow Link. Location resolution follows [Linked locations](declarative-workflows.md#linked-locations).

### Label

A Project-owned user-defined organizational tag with an immutable UUID v4 identity and a mutable display name. A label is reusable across every workflow board linked to its Project, and tasks may use any subset of labels owned by their own Project. Labels do not affect workflow state, scheduling, prompts, or execution.

### Assignee

The subagent role materialized for an Agent Current Node. An Agent Node configures the required fallback Assignee. An eligible incoming Transition Branch may select a different effective Assignee. There is no separate product Assignment entity.

### Node

A state in a Workflow. Start, Agent, Script, and Terminal Nodes can appear as workflow states or board columns. A Join combines parallel branches and is excluded from board columns.

### Current Nodes

The Node or Nodes that contain a Task at this moment. A Task usually has one Current Node. It can have several Current Nodes only while parallel branches are active. Current Nodes belong to the Task and have no independent identity. A non-Terminal Current Node entered through a Transition stores that Transition Branch so Kent can resolve its live prompt and context policy from the applied Workflow definition. A Terminal Current Node must have no incoming Transition Branch reference. Pending Approvals follow the [applied-definition Approval contract](declarative-workflows.md#pending-approvals). Leaving a Node removes its current execution state.

### Node Group

A workflow editor grouping around related graph nodes. GUI-authored node groups are execution-shaped parallel groups: they contain branch nodes and one join, and the fan-out is represented by one fan-out transition. A one-node group may exist only as an unsaved draft editing state.

### Start Node

The node where new tasks enter a workflow. A start node is non-executable and has no authored parameters.

### Task Start

An explicit server-owned operation that prepares a Task's first execution while the Task is at start/backlog, then atomically applies the Start Node's outgoing Transition once preparation succeeds.

### Terminal Node

A sink node where workflow automation stops.

### Edge

A directed connection from one Node to another. In product surfaces, an Edge is presented as a Transition Branch.

### Transition

A source-node decision that moves a task toward one or more target nodes. A normal transition has one transition branch. A fan-out transition has multiple branches selected together.

### Transition Branch

One target branch of a transition. The branch owns target-specific invocation behavior such as target node, prompt applicability, parameters, context preservation, context source, routing, and join behavior.

### Fan-Out Transition

A Transition with multiple branches that adds several parallel target Nodes to a Task's Current Nodes from one source-node decision.

### Parameter

A stable-key string fact produced by an agent source when it applies a Transition. Parameters are declared on Transition Branches, are required when declared, and can be materialized into target prompts, later-node prompt references, joins, and validation.

### Protected Parameter

A Parameter with a Kent-owned semantic purpose tied to a Workflow control. Changes to its editable Key or description must not change its purpose. It belongs to the Transition Branch's ordered Parameter collection and can be renamed, redescribed, and reordered, but cannot be deleted while its owning control is enabled. Disabling the control or making it inapplicable may hide the Protected Parameter without changing its saved settings. It is required only when Kent exposes it in the effective Runtime Parameter Contract. While exposed, its value has ordinary Parameter behavior.

### Transition Prompt

A prompt template owned by a transition branch into an agent node. Transitions into non-agent nodes do not have prompts.

### Transition Result

Structured data produced when an executable current Node completes and selects a Transition. It includes the selected Transition Key when the source Node has multiple outgoing Transitions, optional `commentary`, and top-level Parameter values required by the selected Transition.

### Parameter Requirements

Requirements for Transition Parameters that must be present before a current Node can complete. They are derived from the selected Transition and its fan-out branches.

### Parameter Binding

The association that makes a Transition Parameter available to a target prompt or Join.

### Transition Key

A stable workflow-wide key for a transition. Agent nodes emit transition keys when more than one outgoing transition is available. Prompt templates use transition keys to reference previous-transition parameters.

### Transition Label

The human-facing label for a transition. Labels are display text. Transition keys are stable contract identifiers.

### Transition Branch Key

A stable key for one branch inside a fan-out transition. Branch keys distinguish target branches in editor visuals, routing, and join aggregation.

### Context-Preservation Mode

Per-transition-branch policy for the next node's execution context:

- `new_session`: start a blank Kent session and inject the previous transition result plus task metadata.
- `continue_session`: continue a selected previous Kent session with a new prompt/goal and bound metadata.
- `compact_and_continue_session`: ensure the selected previous session is compacted, then continue it under a fresh target-node Session Contract generation with a new prompt/goal and bound metadata. Kent may compact eagerly after the source assignment completes when future reuse is guaranteed. Otherwise lazy compaction runs when the selected target starts.

### Context Source

Per-Transition-Branch policy deciding which saved Session supplies context for continuation modes. `immediate_source` uses the Session bound to the source Current Node during normal completion. During Manual Move it falls back to the latest saved unscoped Session associated with the selected Transition's source Node. `node:<node_key>` selects the latest saved Session associated with a guaranteed-prior agent Node. `previous_target` selects the latest saved Session associated with the Transition Branch target and requires that one exists. `previous_target_or_new` selects that Session when one exists and otherwise starts a new Session. While parallel work is active, every selection is scoped to the same Transition Branch Key as the source Current Node.

### Workflow Pre-Compaction

Post-completion compaction of a saved Workflow Session before it becomes dormant. Kent performs Workflow Pre-Compaction when future Workflow execution can reuse that Session and its context usage reaches the configured threshold. Guaranteed future `compact_and_continue_session` reuse also uses this boundary regardless of context usage.

### Eager Compaction

Automatic post-turn compaction of an eligible non-Workflow Session at its speculative trigger, as defined in [Core Runtime and Tools](core-runtime-tools.md). Eager Compaction runs after a successfully completed user turn, Goal loop step, or background step that produced a nonblank final answer. It follows the Session's ordinary automatic-compaction setting. User shell, compaction, and runtime-maintenance steps are not eligible.

### Exact Execution Scope

The immutable identity of one live agent or Script execution for a Task's Current Node and, when applicable, its parallel branch. Resume creates a new Exact Execution Scope only after the previous scope stops. Only a matching Exact Execution Scope proves that execution is live. Saved Task state, transcript entries, timestamps, Goals, and client state do not prove liveness.

### Resource Generation

The version of the live Session resources used by an Exact Execution Scope. Replacing those resources advances the Resource Generation. No stale handle can mutate or close the replacement.

### Script Node

A workflow executable node that runs a local executable on the Kent server without starting an agent session. It reads incoming workflow parameter values from JSON stdin, writes workflow completion JSON to stdout, and uses stderr only for diagnostics.

### Session Contract

The generation-scoped snapshot of the model, provider, generation settings, enabled tools, native web-search mode, and system/reviewer prompts used by a Session. Committed compaction expires this snapshot. The next model request establishes a fresh generation. `compact_and_continue_session` establishes a fresh target-node generation when that target starts, including when the selected history was compacted eagerly after an earlier assignment completed. Developer context is part of the transcript.

The context window, automatic-compaction threshold, and Compaction Mode belong to activation policy and are excluded from the Session Contract. A Session's provider-capability facts must be unchanged across runs for continuity. These facts and the activation policy do not independently invalidate prompt caches or rotate cache lineage.

Thinking effort is Session-owned state outside the Session Contract, as defined in [Model Requests And Cache Continuity](core-runtime-tools.md#model-requests-and-cache-continuity).

### Snapshot Policy

A rule determining when a typed group of captured Session properties becomes eligible for refresh. Eligibility alone cannot authorize changing established provider input. The owning product operation determines the permitted application boundary.

### Workflow Snapshot

The Session-owned snapshot of effective Workflow completion mode. Its refresh boundaries are defined in [Node Completion](workflow-orchestration.md#node-completion).

### Runtime Parameter Contract

The possible and required Transition Parameters for an executable Current Node. Kent derives this contract from the applied Workflow definition when work starts or resumes. Kent stores no obsolete contract as execution history.

### Session

A durable Kent conversation associated with an Agent Node on a Task and, during parallel work, its Transition Branch Key. A Task can have many saved Sessions because of loops, parallel branches, retries, or Context-Preservation choices. Script Nodes have no Session.

### Compaction Mode

The strategy used to compact a Session's context. The modes are disabled, local, and provider-native.

### Compaction Trigger

The condition or request that initiates compaction, such as a manual request, automatic threshold, speculative threshold, handoff, or Workflow post-completion requirement.

### Node Transition

An atomic Task state change through a Transition Branch. It removes completed source Nodes from Current Nodes, applies Parameter bindings and context preservation, and adds or blocks the target Nodes. Kent stores no applied transitions as workflow movement history.

### Join

A non-agent fan-in Node that waits for the required current parallel branches before continuing. It exposes a read-only aggregate of incoming branch Parameters. Same-key incoming Parameter collisions are invalid.

### Task Interrupt

A resumable stop operation for one Session or every Exact Execution Scope on a Task. It waits for affected execution to stop and records the affected Current Nodes as interrupted. It leaves the Task, Session, and worktree intact.

### Task Delete

An operation that removes a Task. Kent offers deletion only when the Task appears quiescent and checks that condition again before making changes. Deletion safely removes reconstructible managed artifacts, leaves Session artifacts intact, and removes the Task only after cleanup succeeds. Repeating cleanup for an already-absent managed artifact succeeds. Task Delete is separate from deleting a whole Workflow.

### Quiescence

The Task condition in which no work is executing, no automatic start is pending, and no conflicting lifecycle operation is in progress. Task Delete and whole-Workflow deletion require this condition.

### Question

A user-blocking ask emitted by a Session through `ask_question`. Questions carry prompt text, optional suggestions or options, an optional recommended-option index, and structured answer requirements.

### Orchestrator

An agent Node whose Transition Prompts ask it to coordinate work. Orchestration may happen inside one Session or through Workflow graph branches.

### Operational Stop State

A workflow/task state where auto-execution stops because the task is done, interrupted, blocked, or awaiting manual/user action.

### Workflow Execution

The product authority that sequences Workflow lifecycle changes, starts eligible work within the configured capacity, prevents conflicting changes, keeps related work together when possible, and reports live state.

### Automatic Intent

A temporary request for Workflow Execution to start eligible work automatically. Automatic Intents are lost on restart and are not reconstructed from saved Task state.

### Immutable Live Snapshot

A read-only view of live Workflow activity at one point in time. The view can become stale. Each operation checks the authoritative live state again before it changes a Task.

### Task Comment

A durable note on a Task. Deleting a Task Comment removes it completely.

## GUI

### Toast

A transient or persistent global notification surfaced by the desktop app. Toast and snackbar are equivalent terms in Kent GUI docs and code.

## TUI And Transcript

### Streaming Message

The temporary assistant message shown while a response is arriving. A Streaming Message is not committed transcript history. Committed assistant text finalizes it exactly once and takes its place. If a completed response has no committed assistant text, Kent removes the Streaming Message with the typed `superseded` reason before the next model generation or before the response exits. This includes Question-only and tool-only continuation, Workflow preflight, external Workflow completion, reasoning-only or no-op retry, and final-answer-with-tools termination before final text is committed. A completed response with no active Streaming Message emits no stream-terminal event. Kent also removes the Streaming Message after interruption or abnormal termination. No assistant text can arrive after Kent finalizes or removes the Streaming Message.

### Thinking Status

The transient one-line description of a Session's current runtime work. While the main Agent works, the server may update Thinking Status with its current reasoning status. Thinking Status is live runtime presentation. It is excluded from conversation content and durable transcript history.

### Reasoning Trace

A provider-produced plain-text reasoning summary associated with an Agent Step. Kent may project a Reasoning Trace progressively while it arrives. A completed Reasoning Trace is durable transcript content. A Reasoning Trace is distinct from Thinking Status.

### Ongoing Mode

The primary long-running TUI transcript mode. Ongoing Mode writes committed history to terminal Scrollback and shows live content below it. It has no separate scrollable viewport. It never rewrites lines that it has emitted.

### Detail Mode

The TUI mode for inspecting a bounded transcript page with selection, expansion, and line scrolling. The page changes when Detail Mode opens, when the selected Session changes, or when the user loads an adjacent page. Live events do not change the open page.

### Decision Model

A model that evaluates named questions against shared input and returns typed answers. See [Decision Models](decision-models.md).

### User message carried across compaction

A user message carried across a compaction boundary in the model working set. See [User instructions across compaction](core-runtime-tools.md#user-instructions-across-compaction) for transcript presentation.

### Transcript Mode

The rendering posture for transcript entries. Current modes are ongoing and detail.

### Alternate Screen

Terminal buffer separate from normal scrollback. Ongoing mode uses native terminal scrollback for persistent history and must not use Alternate Screen.

### Alternate Scroll

A terminal mode that converts wheel input into navigation events on Alternate Screen surfaces. Kent enables it only while a surface that supports wheel navigation is open. Ongoing Mode never enables it. The rollback editor ignores mouse input and also keeps it disabled.

### Mouse Capture

Terminal mode where the app receives mouse events, overriding native terminal selection. Kent keeps mouse capture disabled in ongoing and detail modes.

### Normal Buffer

Terminal buffer with native scrollback. Ongoing mode renders committed history here and treats emitted lines as immutable.

### Scrollback

Terminal-owned history of normal-buffer output. Kent must not replay, clear, or restyle committed ongoing scrollback after startup.

### Immutable Area

The Ongoing Mode content already emitted into Scrollback. Kent can append below it but cannot change, inspect, or compare it to decide later output.

### Mutable Band

The bottom part of Ongoing Mode that Kent can repaint. It contains unstable assistant output, live tool activity, prompts, pending messages, the composer, and the status line.

### Logical Line

One authored or rendered line that contains no line break created only by terminal width. The terminal can soft-wrap one Logical Line across several visible rows.

### Promotion

The act of appending stable Streaming Message lines from the Mutable Band into the Immutable Area.

### Re-emission

Appending content to the Immutable Area when equivalent content was already emitted there.

### Reconciliation

Comparing saved or received transcript data to emitted terminal content to decide what to render, suppress, reorder, or replace.

### Scratch Rehydration

Recovery that erases the Mutable Band, reopens the Session, and appends the active transcript segment below Scrollback without inspecting or changing the Immutable Area.

## Runtime Steering And Goals

### Chat Operation

A server-owned operation that resolves a Chat target, optionally creates a Session, prepares an Active Session Runtime when required, and requests the selected Chat mutation. A client request may wait for and receive the result, but client connection and request lifecycles do not own or cancel the Chat Operation.

### Active Session Runtime

The shared process-local resource for one Session. Interactive clients, headless runs, and Workflow execution use the same resource as equal control surfaces. An Active Session Runtime may be Idle, with no live Exact Execution Scope, or Executing, with one live Exact Execution Scope and Live Execution. A durable Session may have no Active Session Runtime.

The server-owned idle lifetime is defined in [Core Runtime And Tools](core-runtime-tools.md).

### Session Watcher

A Desktop Chat open and connected to a Session, a TUI Chat open and connected to a Session, or an active CLI wait/watch command on that Session. These are the only watching cases. A general server connection, Session list, or one-off read is not a Session Watcher.

### RuntimeActivity

The authoritative live status of a Session. It reports whether the Session is unavailable, starting, idle, running, awaiting a live Question or Approval, finishing, or closing. It also identifies exclusive work such as a user turn, Goal continuation, Workflow execution, compaction, shell command, or background step. Running and waiting require a matching Exact Execution Scope. Saved state and client-local assumptions cannot make a Session appear active.

### Steering Intent

A typed request accepted by an Active Session Runtime to apply one Session mutation in acceptance order. While an Agent Step executes, a Steering Intent that needs a Step Boundary waits for that boundary. An Idle Runtime may apply it immediately. A Steering Intent carries only its concrete operation and acknowledgement or result. A Steering Intent in Pending Work reuses its concrete operation identity and adds no second generic request identity, replay, or reconciliation behavior.

### Engine Intent Queue

The process-local internal queue that serializes Engine intents and drains them during the Step Boundary window. It is not Steering or Pending Work, carries no Pending Work identity, and is not exposed to clients.

### Append Certainty

The result that tells Kent whether a Session change became durable. Kent never shows an uncommitted change as applied. The owning operation determines whether retry is permitted. Kent applies a committed change exactly once and never retries it, even when later notification fails.

### ReadModelVersion

The increasing Session value that orders live status, prompts, main-view updates, and interruption results. Clients ignore updates older than the newest value they have accepted. A Read Model Version orders facts. It is not a transcript position.

### Forced Local Detach

The second-`Ctrl+C` exit path while an Interrupt is pending for the same Live Execution, identified by its Step ID. The TUI exits and detaches without force-closing the shared Active Session Runtime. A different running Live Execution sends its own Interrupt instead.

### Live Execution

The process-local live work in an Active Session Runtime, distinct from the durable Session and Workflow Task. Kent must identify this work with one Step ID, without a separate runtime Run identity. The Step ID must be unchanged across the execution's provider requests and caused tool calls. The identity must not change the per-request Agent Step boundaries.

### Agent Step

The protected interval from one provider-request start through its response and every tool call and committed tool result caused by that response, ending when Kent is ready to make another provider request. Model context, tool surface, execution target, Working Directory, validation state, and already-steered input must not change during the Agent Step.

### Workflow-Completed Agent Step

An Agent Step whose terminal Workflow completion has committed while caused tool calls or results are finishing. It carries the originating Exact Execution Scope and Live Execution's Step ID. It permits only unfinished caused tool/result handling and matching same-Step exact Goal admission. It is not interruptible and accepts no prompt answer, exact steer, or duplicate Workflow completion.

### Result Group

An atomic ordered durable unit containing one or more compatible complete tool results from one Agent Step. Each result keeps its completion, model-visible output, and associated operator diagnostic together. One Agent Step may commit several Result Groups when an intermediate Question, Approval, or another durability-dependent operation requires already-complete results to become durable before the Step ends. The remaining results become durable before the next provider request or Step completion. A Result Group never spans Agent Steps or Agent Turns and becomes visible only after the whole group is durable.

### Agent Turn

A complete agent run from accepted input until the runtime returns to idle. An Agent Turn is composed of one or more Agent Steps.

### Step Boundary

The interval after one Agent Step ends and before another provider request begins. The Active Session Runtime applies accepted boundary-required Steering Intents in order. Manual compaction and Worktree transitions may start in this interval before Kent chooses ordinary model work or idle.

### Queue

A user-facing action that accepts one input into the server-owned post-turn Queue. During an Agent Turn, queued input waits until that turn ends. Queued model messages start subsequent Agent Turns one at a time in Queue order, as specified in Runtime Steering Loop. Shell Queue Items execute without starting a model turn. When the Active Session Runtime is idle and ordinary work is eligible, queued input starts immediately.

### Steer

A user-facing action that accepts one input into the Active Session Runtime's mutation order. During an Agent Step, steered input takes effect at the next eligible Step Boundary without waiting for the Agent Turn to finish. When the Active Session Runtime is idle, Steer starts ordinary work immediately.

### Equal Full-Control Attach

Every client attached to a Session has the same control capabilities over the shared Active Session Runtime. Kent has no controller client, limited-control client, read-only attachment, or client lease.

The client and Runtime boundary for this attach is defined in [Core Runtime And Tools](core-runtime-tools.md).

### Goal

A persistent objective set by the user or the model, including inside a workflow-controlled Session. An Active Goal can drive work across Agent Turns through the Goal Continuation Loop.

### Goal Continuation Loop

The driver that repeats the step loop to keep working a goal across Agent Turns, injecting goal reminders. While an Exact Execution Scope drives the Session for Workflow Execution, the Goal Continuation Loop must not operate. The workflow turn loop is the single continuation driver, and the Goal is a passive objective folded into the workflow's continuation nudge.
