## Purpose and scope

- A Workflow is a top-level reusable definition. Projects use Workflows through Project Workflow Links without owning copied Workflow definitions.
- Daily work is project-first: operators open a Project and choose one of its linked Workflows. Projects own a Task's namespace, workspaces, source-workspace defaults, and Project Workflow Link context.
- Home presents Projects as the primary destination and the global Inbox as a secondary destination.
- Workflow Library manages reusable Workflow files and their Project Workflow Links. It can list, open, create, copy, link, unlink, and remove Recent entries. It neither creates Tasks nor acts as a Task board.
- Tasks are created from a Project because Task creation requires Project, workspace, and Project Workflow Link context.
- Project/Workflow pairing is visible wherever it affects work. A Task's Project Workflow Link is its authoritative Project/Workflow pairing.
- The editor changes Workflow definitions, not live Task execution. Kanban and Task detail show live work and Task state.
- The editor uses **transition** and **transition branch** for user-facing graph connections.
- Projects must link and unlink Workflows by file location under the [declarative Workflow contract](declarative-workflows.md#discovery-and-project-links). There is no transfer-to-Project behavior.
- An editor opened from a Project is available only for a Workflow linked to that Project. An unlinked Workflow in that context is blocked rather than shown.

## Workflow canvas

- The canvas shows start, agent, script, join, terminal, disconnected Nodes, and Node Groups.
- Join Nodes are inspectable merge plumbing. They are not Kanban columns.
- Kanban column order comes from Workflow structure, never from authored Node-list order. Where structure leaves reachable non-terminal sibling branches unordered, Node Key decides. Reachable terminal columns follow reachable non-terminal columns where structure leaves them unordered. Visible rework cycles follow the order of their structural entry and discovery. A later review or gate Node must not precede the upstream family that reaches it.
- A saved Node Group is an execution-shaped parallel group: it contains its branch Nodes and exactly one owned Join, with one Fan-Out Transition into its branches. A one-Node group may exist only as an unsaved invalid Workflow Draft.
- Agent Nodes show their name and Assignee. Script Nodes show their configured path when present. Nodes without an Assignee have no role line.
- Node appearance distinguishes kind: start is blue, agent is gray, script has a code-like treatment, join is orange, and terminal is green. Invalid graph entities are red and override these treatments.
- Transition branches visibly distinguish their Context-Preservation Mode: a new Session is blue, a continued Session is gray, and a compacted-and-continued Session is orange.
- A transition displays its Transition Label or Transition Key. A Fan-Out Transition branch displays its Transition Branch Key.
- Node Groups appear as labeled branch islands. Their owned Join belongs to that group and appears to its right, vertically centered on it. Empty Node Groups are not saved.
- New Node Groups must start with a null name. The editor must allow operators to clear a Group name. An unnamed Group must display its Group Key as its label.
- Layout is deterministic, derived from Workflow structure, and left-to-right. Canvas positions are not Workflow data.
- Group backgrounds must be behind transitions and labels. Node cards and their interaction points must be above them.
- Opening a Workflow fits the complete graph. Refreshing a changed Workflow must not change pan and zoom, must clear stale selection, and must report that the Workflow changed.
- Canvas controls provide inspection, zoom in/out, fit-to-view, and zoom reset from the top-left. There is no minimap. The legend begins collapsed in the bottom-left and can be opened from the canvas.
- The add-Node control uses a plain plus sign. Zoom controls use zoom-specific or visually separate controls so plus always means add.
- Keyboard shortcuts support zooming, reset, fit-to-view, and deletion of selected editable graph entities.
- The expected working scale is 5–50 Nodes and 5–100 transitions. The editor must be usable through roughly 200 Nodes.

## Drafts and editing

- Edits stay in a Workflow Draft until Save and Apply. Discard abandons them.
- File authoring and applied definitions must follow the [declarative Workflow contract](declarative-workflows.md).
- Workflow details include name, description, and Execution Target Policy.
- The available Execution Target Policies are: no managed worktree, source `HEAD`, repository default branch, custom Git ref, and asking when executable work first starts.
- The policy selector explains each choice. Selecting custom Git ref exposes its value. Selecting any other policy clears the custom-ref value.
- A missing custom Git ref must produce a draft validation issue without immediately rejecting Save. The selected revision is resolved in each Task's source workspace when execution starts. The editor must not resolve repository state.
- Agent Nodes can edit display name, Node Key, and Assignee. Script Nodes can edit display name, Node Key, and script path. Start and terminal Nodes can edit display name and Node Key, but their kind and execution configuration are fixed.
- Available Assignees come from configured subagent roles. A referenced role absent from configuration must be visible and selectable.
- The Agent Node inspector keeps the ordinary Assignee picker and requires a concrete fallback Assignee.
- Each eligible serial Transition Branch inspector exposes an Assignee picker item labeled **Let the previous node choose**. Selecting it enables Assignee selection only for that Transition.
- An eligible Transition without that override uses the target Agent Node's configured Assignee, so incoming Transitions may mix override-enabled and fallback-only behavior.
- A checkbox labeled **Let the previous node select thinking level** enables thinking selection only for that eligible Transition.
- Assignee selection is unavailable with `N/A for current configuration` when no role is explicitly configured with `agent_callable = true`.
- With one explicitly agent-callable role, Assignee selection is available but no model-facing Assignee Parameter appears because Kent applies that role automatically.
- Thinking selection is unavailable with `N/A for current configuration` when no applicable target model supports thinking.
- With one finite supported level, the thinking checkbox may be enabled, but no model-facing thinking Parameter appears because Kent applies that level automatically.
- Node inspection is for identity. Transition configuration is edited by selecting a transition or transition branch.
- A normal transition inspector edits its label, key, model-facing description, applicable prompt and context, Parameters, approval, routing, and validation issues.
- A Fan-Out Transition branch inspector edits branch invocation details and shows its parent transition's source-choice label, key, and approval. The parent owns those source-choice details. Each branch owns its target prompt, Parameters, context, and routing.
- A Transition Label is distinct from its Transition Key and model-facing description. The label begins from the key until the operator changes it. The editor names these fields **Label**, **Key**, and **Model-facing description**.
- Normal transitions must not expose their generated branch key. Fan-Out Transition branches expose a **Branch key** derived from the target Node Key. Operators may edit it. It must meet Workflow Key requirements and be unique within its parent Fan-Out Transition.
- Parameters have a stable key and model-facing description. They are required when declared and their values are strings. `transition`, `commentary`, and `session_id` cannot be Parameter Keys.
- Each enabled Assignee or thinking selector shows its Protected Parameter in the owning Transition's ordinary Parameters list at its saved order.
- The editor applies the canonical Protected Parameter edit, delete, persistence, and hidden-state behavior from the terminology specification.
- A blank protected description appears as an empty editor field while Kent derives its default only for Workflow completion instructions.
- When an applicable thinking model has no enumerable catalog contract, a blank protected thinking description is an execution-validation issue rather than a Draft-save blocker.
- Fan-Out Transition branch Parameters form one Parameter Requirements set. Branches using the same Parameter Key share one produced value only when their descriptions match after ignoring leading and trailing whitespace. The shared description omits that whitespace. Different descriptions for the same key are validation errors.
- Prompt editing offers insertable chips for direct Parameters. Selecting one inserts `.Params.<parameter_key>` at the cursor, or at the end if the prompt is not focused. The chip for `{{.Params.<transition_key>.<parameter>}}` explains previous-transition references and must not insert text.
- Built-in Transition Prompt fields are exactly `.TaskId`, `.TaskShortId`, `.TaskTitle`, `.TaskBody`, `.NodeId`, `.NodeKey`, `.NodeDisplayName`, and `.SessionId`. `.Params.commentary` renders the source Transition Result commentary, or an empty string when none exists. Other top-level fields are validation errors.
- `.NodeId` must follow the permanent [Node-key alias contract](declarative-workflows.md#transition-prompts).
- A prompt can reference a previous Transition Parameter as `.Params.<transition_key>.<parameter_key>`, such as `{{.Params.planning.plan_file_location}}`. The referenced Transition must be guaranteed-prior: every path from Start to the prompt-owning transition branch source passes through it. Within parallel work, lookup stays within the same batch. Built-in Session references follow [Session references](#session-references).
- `.Nodes.<node_key>.<field>` is not an authorable prompt reference.
- Transitions into agent Nodes require a prompt for Task start or execution, though a Workflow Draft may save with an empty agent prompt. Transitions into non-agent Nodes cannot have prompts.
- Start transitions may prompt their first agent target but cannot declare Parameters. They can use built-in prompt fields and show no Parameter chips.
- A Join shows its read-only aggregate Parameters and same-key collision errors. Its outgoing transitions cannot declare Parameters. A Join-to-agent prompt can use aggregate Parameters as `.Params.<parameter_key>`. One Fan-Out Transition's matching Parameter Key deduplicates because it has one producing Transition Result. Matching keys from different producing transitions collide.
- Validation sections must show their heading and errors as plain lists.
- Context-Preservation Mode and Context Source apply only to transitions into agent Nodes. Unavailable Context Source choices must be visible, disabled, and show `N/A for current configuration`.
- Assignee and thinking selection is applicable only to serial Transitions from Agent or Script Nodes into Agent Nodes.
- Fan-Out Transition branches, Start and Join sources, and non-Agent targets do not expose protected selection Parameters.
- New Session and Compact and Continue Session entries expose enabled protected Assignee Parameters.
- Continue Session exposes a protected Assignee Parameter only when **Previous session from this target, or new session** will create a new Session.
- Continuation of an existing Session hides the protected Assignee Parameter and must use that Session's materialized Assignee unchanged.
- Eligible serial Transitions expose enabled protected thinking Parameters in every Context-Preservation Mode.
- **Previous session from this target** is available in continuation modes only when the agent target dominates the transition source: every path from Start to that source passes through the target. It uses the latest existing Session for that target Node in the same Transition Branch Key while parallel work is active, and fails if no such Session exists.
- **Previous session from this target, or new session** is available in continuation modes into agent targets. It uses that same existing Session when available and otherwise starts a new Session.
- Selected-Node Context Source choices list all agent Nodes for agent-target transitions. A choice is available in a continuation mode only when it is not the target and is guaranteed before the transition source. Invalid selections must be visible and disabled.
- Script, Join, and terminal targets do not start agent Sessions.

## Session references

- `{{.SessionId}}` must resolve the most up-to-date Session associated with the incoming Transition's source Node for the Task.
- `{{.Params.<transition_key>.session_id}}` must resolve the most up-to-date Session associated with the referenced Transition's source Node for the Task.
- Kent must supply Session references without authored Parameter declarations or agent-supplied values. Kent must reject attempts to supply `session_id` as a Transition Result Parameter.
- Session lookup must use the relevant Transition Branch Key when the source belongs to parallel work. The current execution or the referenced Transition's graph position must identify that branch. When several branch scopes are possible, the reference must render empty text.
- Session lookup must occur when the prompt is rendered and must not depend on Context-Preservation Mode or Context Source. A reused Session is eligible. A later visit to the source Node may supply its latest Session even when that visit selected a different outgoing Transition.
- Manual Move must use the same latest-source-Session lookup. A reference must not substitute the moved-from Node's Session or certify that the source Node executed on this visit.
- When no matching Session exists, a Session reference must render empty text. Kent must not substitute an explanatory message.
- Validation must reject Session references whose source can never own a Session, including Start, Script, and Join sources. Validation must not reject a reference merely because a Session might be unavailable at runtime.
- Prior-Transition Session references must satisfy guaranteed-prior validation. Required branches of a completed Join must also qualify for explicit Session references after that Join. Optional paths must not qualify. This Join rule must not change ordinary Parameter validation.
- Each Fan-Out Transition branch must use the fan-out source Node's Session for `.SessionId`. A Join-to-agent prompt must use explicit prior-Transition Session references for its agent predecessors. The Join itself has no Session.
- The editor must offer `.SessionId` through the existing built-in prompt chip interaction. When the editor can quickly determine that the source cannot own a Session, the chip must be visible but disabled and unclickable, with an explanatory tooltip. Otherwise the chip must be insertable and authored references must undergo validation.

## Topology editing

- Operators must assign Transition targets on the canvas. The inspector must not offer a target-selection list.
- Every editable non-terminal Node, including Start, agent, script, and Join, has one persistent creation handle on its right side. Terminal Nodes and canvases without topology editing do not have one. Transition endpoints do not occupy this handle.
- Dragging a creation handle connects to an existing target. Activating it without dragging opens the same agent/script/terminal picker as the canvas add-Node action without beginning a drag. Completing or cancelling a drag must not open the picker.
- Choosing a kind from a creation handle adds one ungrouped, unconfigured Node and one default normal transition from the source in one Draft change. The editor must not store a partially created result. The new Node receives derived layout without changing the current pan or zoom.
- After handle creation, the new transition is selected and its inspector opens. Keyboard selection focuses the inspector's first editable field. Pointer selection uses ordinary pointer focus. Dismissing the picker returns focus to the source handle.
- The shared Node-kind picker stays visible within the viewport, closes after selection, Escape, or outside interaction, and behaves consistently from every entry point.
- Hovering a transition exposes reconnect handles. An endpoint can be dragged onto a Node body or side. Nodes must not show target connection handles.
- Reconnecting must not change the transition's prompt, Parameters, context, approval, or key. Unless the topology itself is impossible, validation must report configuration made invalid by the new topology without removing it from the Draft.
- Reconnecting must not change dormant protected Parameter settings. These settings must be hidden until the new target enables an applicable selector.
- A Fan-Out Transition branch cannot reconnect its source because that would change Fan-Out membership.
- Unsupported graph entities are inspectable but cannot be edited.
- Topology editing includes adding and deleting agent, script, and terminal Nodes, creating and removing Node Group membership, creating and deleting transitions, connecting Nodes, reconnecting transition endpoints, and editing transition routing and configuration.
- Add Node creates an unconnected agent, script, or terminal Node. Validation must explain unreachable or incomplete states without removing them from the Draft. Start is fixed. Join is created through parallel-group editing.
- Connecting a source Node to a target Node creates a normal transition by default. If the target is an agent branch in a Node Group and the source already has one unambiguous Fan-Out Transition into sibling branches of that group, the connection joins that Fan-Out Transition. Other additions to a Fan-Out Transition are explicit parallel-group or Fan-Out actions.
- Deleting a Node deletes its incident transitions and deletes transitions left with no branches.
- Editable entities can be deleted through keyboard deletion, context actions, or inspector deletion actions.
- Deleting a transition with prompt text requires confirmation. Deleting Parameters alone requires no confirmation. Deleting a Node or Node Group requires confirmation when it would delete prompt-bearing transitions.
- Join cannot be added as a generic Node. It is created through Node Group and parallel-work editing.
- Dragging a Node changes Node Group membership without changing a saved canvas position. A drag ghost follows the pointer while the Node uses derived layout.
- Node Group drag-and-drop is validated as membership editing. If the editor cannot infer safe source or Fan-Out wiring, it must accept the membership edit and explain the incomplete wiring before Save.

## Save, validation, and conflicts

- Save and Apply and Discard share one bottom-right editor status area. It also shows unsaved state, validation issues, Apply blockers, remote conflicts, and errors.
- Draft validation and execution validation are separate. Blocking draft-validation errors prevent graph-changing saves. All saves must follow the [Workflow file's Parameter key rules](declarative-workflows.md#file-content). Execution-validation errors must be visible but must not prevent a save limited to Workflow details.
- Draft validation blocks prompts into non-agent targets, duplicate Transition Keys, invalid or duplicate Fan-Out Transition Branch Keys, invalid Parameter Keys or descriptions, invalid previous-Parameter references, and Join aggregate key collisions.
- Execution validation blocks starting or executing an agent-target transition without a prompt.
- Node-owned prompt and contract data outside the authored Transition contract is read-only in the editor. The editor never writes or round-trips it. A runnable definition must author Transition Prompts and Parameters.
- Apply validation must evaluate the complete candidate against the applied definition, including when the editor changed only Workflow details or made no local changes.
- Draft validation must run before the editor writes the file. After writing, Apply must evaluate current Task impact and show destructive or removal impact with any required confirmation.
- Save confirmation and file conflicts must follow the [editing contract](declarative-workflows.md#editing-and-external-changes).
- Apply must recalculate validation and impact together. An unconfirmed destructive change or changed destructive impact must require confirmation before Apply.
- A successful Apply must report the applied definition and validations to linked Projects.
- The editor must apply the [Workflow file schema compatibility contract](declarative-workflows.md#file-schema-compatibility) when opening and saving Workflow files.
- Save must follow the [definition-revision contract](declarative-workflows.md#definition-revisions), independently of file schema versioning.
- If the file changes while its local Workflow Draft is unsaved, the editor must keep the Draft until the user chooses a conflict action.
- The same remote-conflict behavior applies whether the editor was opened from Workflow Library or from a linked Project.
- Workflow file dialogs must fit within small windows. Content that exceeds the available space must be scrollable.

## Workflow library and project links

- Failed Workflow creation or linking must show an error notification without discarding the initiating form Draft or list.
- Workflow creation and linking pages must present read failures with Retry in the page.
- While a Workflow row is displayed without interruption, its linking action must show loading and prevent repeated submission while pending.
- If a Workflow row leaves the displayed list and later returns, its linking action may lose its loading state and repeat-submission protection.
- An accepted link request must complete even after its row leaves the displayed list. Completion must change navigation only when the original destination accepts it.
- Project Workflow management uses **Link workflow** language.
- Link workflow opens a global side panel listing reusable Workflows and offering **New workflow**.
- Workflow creation, location selection, and copying must follow the [creation contract](declarative-workflows.md#creation-and-copying).
- Project-originated creation must open the editor after saving and linking the file.
- Workflow Library creation must leave the file unlinked until the operator explicitly links it.
- Workflow Library and the editor can open a global Workflow definition. Project-originated boards and Task flows are Project-scoped.
- The editor may provide settings and deletion for its selected Workflow. Workflow Library and the side panel provide creation, copying, and linking.
- Project-context Workflow deletion must use the [deletion choices](declarative-workflows.md#deletion) in one in-app confirmation dialog.
- Preview, blocker, and failure details stay visible and retryable while that dialog is open. After deletion succeeds, the dialog closes before surrounding views update or navigate. If the surrounding view cannot complete after deletion, it shows a warning and never repeats deletion.
- Workflow settings include name, description, and linking or unlinking Projects.
- Project selection for settings and linking uses bounded Infinite Scroll inside the side panel and never materializes the complete Project collection.
- The editor's toolbar Add Node control opens the Node-kind picker on hover or focus. Clicking the control itself neither creates a Node nor toggles the picker.

## Side panel

- Workflow intermediary, picker, settings, and entity-edit flows use a reusable global right-side side panel.
- The side panel is an in-app, fixed right overlay below the title bar, with a glass treatment, left rounded corners, and an adaptive width of about 420–560 pixels within viewport margins.
- It supports local destinations and navigation, returning a result or cancellation to the flow that opened it. Opening another main destination or navigating back or forward closes it and cancels any unresolved flow that opened it.
- Side-panel destinations must be sufficiently complete to avoid stacked blocking surfaces. Child pickers can return a result to the preceding side-panel destination.

## Editing constraints

- A linked Workflow can be edited while its Project has Tasks.
- Graph changes affecting existing Tasks must follow the [Apply contract](declarative-workflows.md#applying-definitions).
- A Task is active for these rules when it has a non-terminal Current Node, pending Approval, unresolved parallel branch, or Exact Execution Scope.
- Start deletion is unavailable. Start is hidden from add and kind-change controls. An existing Start may be renamed where safe, but its kind is fixed. A blocked graph delete reports feedback.
- A Start Node's outgoing Transitions may be edited in a Draft. Execution validation must enforce the [Task Start contract](workflow-orchestration.md#nodes-transitions-and-validation).
- Start may source a Fan-Out Transition into a Node Group. When adding a branch to a Start-backed Node Group, the editor must use the same automatic connection inference and ambiguous-wiring warning behavior as for other Node Groups.
- A terminal Node may be deleted only when at least one other terminal Node exists. Otherwise deletion is blocked with feedback.
- A saved Node Group must have enough branch Nodes and exactly one owned Join to be execution-shaped. Otherwise Save is blocked.
- Apply must evaluate destructive impact. Draft edits must not evaluate that impact.
- Apply must block changes that invalidate existing Task references under the [Apply contract](declarative-workflows.md#applying-definitions).
- Changing the kind of a current Node is blocked. A Node without current Task references has no completed-work restriction on its kind.
- Transition routing, Parameters, and display details may change while Tasks exist. A live Exact Execution Scope keeps its model-visible completion requirements. If an incompatible applied edit makes its completion invalid, completion fails without Task mutation. Start and Resume use requirements from the applied Workflow definition. Pending Approvals follow the [applied-definition Approval contract](declarative-workflows.md#pending-approvals).
- Completed Tasks must not block removing or retargeting their former incoming Transition Branches. These edits must not change their results, Parameter values, comments, or Session associations, and must not move the Tasks.
- Backlog and terminal Tasks do not require confirmation before otherwise unreferenced Nodes or transitions are removed.
- Manual Task moves are blocked when they would violate a selected prior-Node continuation Context Source. Previous-target continuation uses the context resolved for that transition.
- Saving a Workflow graph must not delete or move Tasks between Nodes. GUI Node-key renaming must update their references under the [file identity contract](declarative-workflows.md#file-identity).
