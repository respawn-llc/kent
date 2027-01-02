## Platform scope

The browser is an unsupported developer fixture for checking shared UI when controlling the native app is impractical. Supported platforms take priority. Feature requests and acceptance criteria apply to supported platforms. The fixture may exercise features available through existing shared code. Features requiring native capabilities must be verified on the supported platform. Their absence from the browser fixture requires no fixture changes.

## Authority, connection, and shared behavior

- Desktop must support window-level New Chat shortcuts: Cmd+N and Cmd+Shift+N on macOS, and Ctrl+N and Ctrl+Shift+N on Linux and Windows. The current sidebar must take Project authority over the page behind it. If the current context does not identify one Project, the shortcuts must do nothing. Shortcut actions must run asynchronously without a loading spinner.
- Desktop must queue shortcut presses in their window and execute them sequentially, checking the current destination before each action. The unshifted shortcut must do nothing on a not-yet-created New Chat page. On that page in the main window, the shifted shortcut may open a new Chat window. In a not-yet-created Chat popup, both shortcuts must do nothing. Queued presses must not open further windows after focus transfers to the new Chat window.
- From Home with a selected Project, a Kanban board, or Task details, the unshifted shortcut must push an empty Chat with the default Agent onto the current window's navigation stack; the shifted shortcut must open it in a popup window. From an existing Session's Chat, the unshifted shortcut must push an empty Chat onto the current window's navigation stack so Back returns to the preceding Chat; the shifted shortcut must open it in a popup window. Both shortcuts must use that Session's Agent and that Agent's default settings, without copying other Session settings.

- Tooltips must not intercept pointer or scroll input. Tooltips must dismiss when their containing scroll surface scrolls.

- Across all destinations, the global sidebar owner selects shifting only when the measured main pane has at least 400 pixels after reserving the sidebar's preferred width and inset, and selects overlay otherwise. Destinations may explicitly require a mode. Home measures its inner main pane, excluding the Project catalog. A shifted sidebar cannot be widened far enough to reduce the main pane below 400 pixels. Any sidebar closes when its available width falls below 400 pixels. An open sidebar keeps its chosen mode until it closes.

- Read-only filesystem paths projected from structured data are home-relative when inside the user's home directory. This applies to labels, tooltips, execution-target facts, approvals, and image-tool labels. Editable path fields, clipboard values, and action/link targets must use their canonical values.
- Model-visible arbitrary text, conversation bodies, errors, and diagnostics are not path-rewritten. Patch labels must show absolute paths supplied by the model exactly. General environment CWD and Session rebind target-directory context must be absolute.

- All surface elevations use the shared global shadow styles in light and dark themes. Shadows must provide soft, low-contrast separation with diffuse edges. Individual screens use those shared styles rather than defining their own shadow treatments.

- Desktop must buffer at most 1,000 pending events per discrete shell observation: notification activation, file drops, attention events received by a renderer, and navigation history. When an observation reaches this limit, production Desktop must drop each incoming overflow event, log it, and continue observing. Debug Desktop must surface a fatal UI error without a retryable status. The native process and browser may stay open after this error. Desktop must not replay dropped events. Overflow must not change server-owned work.

- On macOS and Linux, dropping local files into a Desktop window must insert their absolute paths as plain text at the focused editable text input's selection. Multiple paths must be separated by spaces. If no editable text input is focused, Desktop must insert into the sole visible editable text input. With no visible editable input or several visible editable inputs and none focused, Desktop must ignore the drop.
- Dropped URLs must use the same input-target selection as file paths and insert as plain text without navigating away.
- File drops must never replace the application with the dropped file or create attachments. Windows must ignore file drops and support internal board dragging.

- Desktop is a thin remote-control client of an already-running Kent server. The server is authoritative for Projects, workspaces, Workflows, Tasks, runtime, Workflow Execution live state, validation, Approvals, Questions, comments, worktrees, and durable state.
- Desktop must never start or bundle the Kent server or edit server configuration files directly. Desktop must connect using its locally saved WebSocket address, defaulting to `ws://127.0.0.1:53082/rpc`. Address acceptance must match CLI and server WebSocket behavior. Desktop must not read connection or theme preferences from config.toml or environment or import those values into Desktop settings.
- The saved address must select the server without requiring its data root to match a local Desktop path.
- A compatible, ready server is required before ordinary feature content opens. If protocols are incompatible, Desktop must show `Update Kent`, both protocol values, and instructions to update the service and Desktop from the same build. Use the same blocker whichever side is newer.
- If the server is unavailable or authentication is not ready, show a concise failure and next action, including instructions to run the server when unreachable.
- When startup fails, the application shell must be available. Home omits endpoint, version, authentication mode, and other runtime identity.
- Every Desktop request or observation must make one independent attempt and complete or fail. Desktop must not automatically retry, replace a failed observation, replay an operation, or issue a repair read after failure. The sole exception is the background resubscription for [transient native attention subscription loss](#inbox-questions-approvals-and-notifications).
- Desktop must permit otherwise valid subsequent actions and destination/input-driven reads without a global connectivity gate. Desktop must not pause operations for online status or resume them when connectivity changes. Desktop must support internal transport reuse and required authentication.
- After failure, Desktop must not discard available content or required drafts. Desktop must show the failure in the owning operation or destination, except for [transient native attention subscription loss](#inbox-questions-approvals-and-notifications). Desktop must follow [user-facing error recovery](server-api-contract.md#user-facing-errors): a failed read must offer Retry in its failure state only when repeating it could help, such as after a network failure but not after a protocol mismatch. The failure state may be shared by the screen. Session-link lookup failures before Chat opens must follow [Session links](desktop-chat.md#session-links). Retrying a write must use its ordinary action path. Desktop must not show a global recovery banner.
- Desktop must not refresh reads because of generic window-focus changes, except for the selected Workflow source focus checks defined in [Declarative workflows](declarative-workflows.md#editing-and-external-changes). Online or reconnection changes must not refresh reads. Ordinary domain events, successful actions, destination/input changes, and explicit actions may start their normal independent reads.
- Processes observation and its failure presentation must follow the [Desktop Chat Processes contract](desktop-chat.md#tools-and-processes).
- When the operator leaves a destination, Desktop must stop its observations and dispose of its pending local action handling. Submitted mutations must use their ordinary completion behavior, including feedback and content refresh after navigation. Local disposal must not cancel accepted server work or discard navigation-owned drafts.
- After a failed Script-path validation check, the Workflow editor must run checks on its five-second schedule. Each check must make one attempt. This scheduled observation must not enable generic focus, online, or reconnection-driven recovery.
- Keep unsent local drafts for new Tasks, comments, and editable Task or Project text while the window stays open. Except for rapid Task Label assignment edits, Desktop must not queue mutations. Desktop must not automatically replay mutations after reconnection. Each mutation revalidates its safety-critical facts, and an accepted save overwrites remote changes.
- Shared Task, Label, dependency, and Workflow actions, New Task creation, and Processes actions must show loading per submitted action without imposing a screen-wide busy restriction. Independent actions must be allowed to race without client reconciliation. Loading must prevent repeated submission of the same non-rapid action without blocking unrelated actions or local Draft editing. Workflow linking has the narrow row-lifetime exception defined in [Workflow Library and Project links](workflow-editor.md#workflow-library-and-project-links). Validation and readiness restrictions apply.
- Start and Manual Move must share loading for the same Task until its request finishes. Other Tasks and unrelated actions must be usable. Dependency confirmation and Execution Target selection must follow their specified interaction, with loading when the action is submitted.
- When independent Task actions return competing confirmations, Board and Home must show the newest received confirmation in their single confirmation dialog. It must replace the previous confirmation without changing the displaced Task. The operator can start that Task's action again. Desktop must not queue confirmations or hold a confirmation backlog.
- Board Manual Move previews must share per-Task Start/Move loading and participate in the same newest-confirmation presentation. Previewing or confirming one Task must not block unrelated Tasks.
- Process termination loading must end when its request settles. Other Processes must be independently actionable.
- Desktop must buffer at most 1,000 pending Project subscription events. When the buffer is full, production Desktop must drop the incoming event, log each dropped event, and continue observation. Debug Desktop must surface overflow as a fatal UI error without a retryable status. It need not terminate the native process or host browser. Overflow must not change server-owned work.
- Local capabilities such as clipboard, directory selection, separate windows, window controls, and notifications are distinct from server readiness. When unavailable, explain the unavailable action. Cosmetic shell behavior may be absent in a browser presentation.
- Text input is plain multiline Markdown. Rich Markdown must render every source newline as a visible line break and fit within its available surface width. Only a code block may scroll horizontally inside its own block. Task Detail and Workflow Editor content use the shared rich Markdown presentation with sanitized raw-HTML and link behavior. Board previews are flattened text previews: they strip Markdown formatting and raw HTML without rendering rich structure or controls, show readable text labels, and use bounded content for dense boards. Completed supported code is syntax-highlighted and selectable in rich content. Incomplete code is selectable plain text.
- Rich Markdown must load image references from any HTTP or HTTPS origin, including third-party hosts.
- Activating a permitted external Markdown link must open it directly in the system's default application without a confirmation dialog. Desktop must sanitize raw HTML and block unsafe links.
- Task Description and Goal objective use one shared large Markdown field. Desktop must not maintain feature-specific copies of its read or edit presentation.
- The shared Markdown field has one base read-and-edit presentation and one optional collapsible presentation. The collapsible presentation adds overflow detection, a fade, and an accessible Expand action without creating another Markdown editor.
- Each destination configures the editor's minimum height and the collapsible presentation's height clamp.
- The destination owns the field's Markdown Draft, editing state, expanded state, dirty-Draft reconciliation, and server mutation. The field reports user editing, expansion, Draft-change, and submission intents without saving.
- The destination supplies the field's accessible label, placeholder, disabled state, and mutation error. The field presents no built-in visible label, associates a supplied error with the editor, and contains no Task or Goal copy.
- In enabled read mode, the field renders selectable rich Markdown. When the destination enables task-list interaction, selecting a Markdown task-list checkbox updates the destination-owned Draft without saving it.
- A plain click or tap with no text selection enters editing. Dragging selects rendered Markdown without editing. Links and task-list checkboxes perform their own actions. Keyboard focus keeps the rendered presentation, and Enter or Space enters editing.
- In disabled mode, the field renders read-only rich Markdown or its empty placeholder. It offers no editing focus or task-list interaction, and it must not change destination-owned presentation state.
- Leaving the active editor returns the field to rendered Markdown without discarding its Draft.
- Pressing a floating field action must keep the editor in place until the pointer click completes, including when the button does not take focus. Keyboard activation of the action must remain available.
- When focus is in a Desktop text field outside the Workflow editor, Command+Enter on macOS and Ctrl+Enter on Windows or Linux must invoke that field's configured submit, save, or selection action. The shortcut must follow the same validation, disabled state, and confirmation behavior as that action.
- The shortcut must do nothing when the focused text field has no submission action.
- The shortcut must not change the field's ordinary Enter behavior.
- Desktop uses localized user-facing text, accessible controls, standard compact loading, error, and empty states, and motion that respects reduced-motion preference. On macOS and Linux, top chrome uses a contrast fade for readability. Windows uses progressive blur without a darkening fade.
- Shimmer placeholders must crossfade into their content using the UI kit’s fast motion timing. Reduced motion must show the replacement immediately.
- Dialogs, popups, confirmation flows, and dropdowns only collect an operator result, except for read-only subscription-usage inspection. Result-collecting surfaces close before returning that result to their parent destination. The parent destination owns navigation, server requests, pending state, failures, and retries through its action paths.
- Project creation and Project and Task deletion use in-window dialogs. Confirmation results that are inapplicable do nothing.
- Cards are reserved for board Task cards. Navigation, browsing, and selection collections use list rows.
- Workflow browsing rows must show available name, description, and revision from remembered or applied metadata and an Edit action. Directory discovery rows must follow the [file-listing contract](declarative-workflows.md#listing-and-opening). Selecting the row opens the Workflow editor. Edit opens Workflow settings without loading the Workflow graph.

- Loading and busy presentation throughout Desktop must use spinners or skeletons without transient loading or busy copy. Loading buttons must crossfade between their action label and a replacing spinner without changing width. Numeric progress, error and empty explanations, and Session, Task, and tool states must not change.

## Worktree deletion

- The origin Session action must display the Session name when present, otherwise its numeric Session ID, otherwise its UUID. Opening the origin Session must use its canonical Session ID.

- The Worktree list destination must own deletion preparation, confirmation choices, and request state. The confirmation popup must only present those values and forward operator actions.
- The operator must click Delete to start deletion preparation and open the confirmation popup. Hovering Delete must not start preparation or open the popup. The operator must click Confirm separately to submit deletion.
- The popup must use click-away and Escape dismissal. Its controls must be Confirm and Include branch, without a Close action or a Clean status label.
- Include branch must default to selected when the list destination opens. Its choice must remain in memory across popup openings and deletions within that destination, and must reset when a new list destination opens. The choice must not be saved to settings or disk.
- When Include branch is unavailable, confirmation must retain the branch. When the operator clears Include branch, confirmation must retain the branch, including a branch created by Kent.
- Confirm must close the popup immediately and submit the captured deletion choice. Closing the popup or navigating away must not cancel an accepted deletion.
- Preparation and deletion must replace only the affected row's actions with a spinner. The popup must have no loading state. Other Delete actions must be unavailable while a deletion is pending.
- Refresh must keep loaded rows mounted without a full-list loading state. Successful deletion must remove its row with a smooth exit that settles immediately when reduced motion is enabled.
- Removing a Worktree must not reset the list's scroll position. Restoring focus after removal must not scroll the list to the focused control.
- Deletion preparation, deletion, and refresh failures with a loaded list must use temporary error notifications without replacing the list. Failed deletion must restore the affected row's actions. Reopening the popup must permit a new attempt.

## Transcript during compaction

- Desktop must show committed rows at the live end of the transcript as they arrive, including during compaction. Refreshing the transcript after compaction must keep those rows in order across the page boundary.

## Transcript configuration notices

- Desktop must show the committed Thinking-update entries defined in Model Requests And Cache Continuity in its ordinary transcript.
- Each Thinking-update entry must use a compact, non-expandable row labeled `Thinking set: <level>` with a settings-cog icon.
- Workflow Mode entry/exit notices must use a graph icon. Headless Mode entry/exit notices must use an information icon. Worktree Mode entry/exit notices must use a branch icon, and Session rebind notices must use an information icon.

## Home and navigation

- All resizable Desktop windows must use a minimum content size of 320 × 213 logical pixels, regardless of which page is open.

- Closing a Desktop window must close only that window. Desktop must exit when its last window closes.
- While a Chat popup is open, the operator must be able to open the main Project list on macOS, Windows, and Linux.
- On macOS, reopening Desktop from the Dock must show the main window.
- On Windows and Linux, launching Desktop again while it is running must bring its main window forward. If the main window is closed, Desktop must open it.
- Activating a native notification must open its destination even when the main window has been closed and another Desktop window is open.

- Navigation Chrome must show a small gauge icon beside the theme control with a `Subscription usage` tooltip when at least one configured connection supports subscription usage. It must hide this control when no configured connection supports subscription usage. Determining visibility must not fetch provider quota.
- When the loaded catalog has no supported subscriptions and the control is hidden, Desktop must discover connections added while it is hidden only after restart or reload. Desktop must not add focus refresh, periodic catalog polling, or background quota requests for this discovery. Opening an available usage popup must refresh its catalog.
- Clicking this control must open a read-only popup listing all supported subscription connections. Clicking the control again, clicking outside, or pressing Escape must close it.
- The popup must use the existing UI kit and a lazy list. Its height must be capped at roughly five connection entries and reduced to fit smaller windows.
- Connection entries must use compact rows without nested cards. Each entry must show its name and muted plan on one line, with thin quota-window bars and subtle separators between connections.
- Subscription loading, quota presentation, and icon Retry must follow [Desktop subscription usage](provider-connections.md#desktop-subscription-usage).

- Home opens on Inbox unless a valid last-opened Project or Workflow destination can be restored. Back and forward use available navigation history. Otherwise Back returns Home.
- Home has compact navigation and content side by side when both are usable, otherwise navigation stacks above content. It has no resizable splitter or temporary navigation drawer.
- Home navigation must provide Projects and Workflows catalog controls and a Settings destination above the active catalog's infinite-scrolling list. Settings must follow Projects and Workflows.
- Home shows no destination title in the global window chrome.
- Selecting a Project opens its workspace. Selecting the open Project again or selecting a catalog control returns Home content to aggregate Inbox.
- A Project workspace has no repeated Project identity header or header action.
- A Project workspace has `Tasks`, `Sessions`, and `Subagents` tabs. The Project opening preference must offer Last used, Tasks, and Sessions and default to Last used. Last used must remember each Project's tab, including Subagents, across restarts and isolate this memory by server. A Project without a remembered tab must open Tasks. Explicit deep links must open their requested destination.
- Switching among a Project workspace's `Tasks`, `Sessions`, and `Subagents` tabs crossfades overlapping outgoing and incoming content and respects reduced-motion preference.
- Selecting an Inbox item opens Task Detail using the global adaptive sidebar presentation without replacing Home content or navigating away from Home.
- An Inbox item shows at most five lines of its detail message before truncation. Selecting the item opens its complete Task Detail.
- The Project workspace Workflow strip uses infinite scroll. The visible content of each Workflow chip is its name. Selecting one opens that Project's Workflow board.
- `Manage workflows` is available from `Link workflow` for reusable Workflows, including those not linked to the selected Project. Project Task and board destinations are Project-scoped.
- Board actions belong in board chrome. Workflow selection uses a click-controlled non-modal popover that closes after selection or outside activation. Desktop has no default browser-style hover effects beyond explicitly designed interaction feedback.
- Each Workflow row in the board's Workflow selection popover must offer a small pen action on the right. The action must close the popover and open that Workflow's editor in the current Project context without changing the board's selected Workflow.
- When the unfiltered Project catalog confirms there are no Projects, the empty Inbox must explain that a Project groups work and connects Kent to a workspace. Its Add Project button must use the existing folder selection and Project creation flow. Workflows and Settings must stay accessible.
- When Projects exist, an empty Inbox says `All caught up` without showing recent Projects or choosing a Project automatically. A filtered, loading or failed Project list must not trigger first-Project guidance.
- Project navigation rows show Project identity and editing. Project name and default-workspace path use at most two lines. Selection is communicated accessibly as well as visually.

## Desktop settings

- Desktop settings must contain only Desktop-local preferences. The server owns context, Agent, model, and Workflow configuration.
- The bottom of Settings must link to [Manage connections and Replay setup](desktop-onboarding.md#replay-setup) as separate server-backed destinations.
- Selecting Settings must replace Home's detail pane and replace the sidebar catalog with a table of contents. The Projects, Workflows, and Settings destination rows must be above it. The table of contents must contain only category heading titles. Selecting a title must smoothly scroll the single Settings page to that section, respecting reduced-motion preference. When the page fits without overflow, selecting a title must not scroll. The highlighted title must follow the visible section as the page scrolls.
- Settings must use one scrollable page. General must group Server connection, Notifications, and Project opening. The server-config action must accompany Server connection. General must contain options without a separate category. Appearance must group Theme, Low-power mode, Transparency, and Reduced motion. Categories with fewer than three options must not have headings.
- Table-of-contents highlighting must use the scroll-spy library defaults. Limited overflow may leave General highlighted at the bottom while Appearance is visible.
- Settings must not show dividers between options. Only genuinely non-obvious settings must have concise, actionable hover help. Settings must use existing UI-kit components unless a component change has explicit User approval.
- The connection field must have an explicit save action. In Settings, Save must be an icon button matching the Task Details header Save button, aligned with the address when space permits and wrapping otherwise. Other preferences must save on change. A failed save must not change the effective setting and must show failure feedback.
- Full-page errors must share one centered layout with an icon, a title, a concise explanation and the available actions grouped below it. Diagnostics must not repeat the explanation.
- Each server startup blocker must show the cause and recovery instructions in one island. Change server must open the Server WebSocket address and its action in place of the recovery instructions and actions. Back must return to the blocker without saving the edited address.
- When switching between startup blockers and the server address form, the island must resize smoothly around its center. The outgoing content must fade out and the incoming content must fade in without overlapping text. Reduced motion must show the destination immediately.
- During the main window's initial startup, Connect must validate and save the address even when unreachable, then make one connection attempt without restarting or automatically retrying. When a change requires restart, the action must say Save connection. An unreachable server must show server-start guidance.
- Desktop must offer Retry only when repeating the request can resolve the failure. Retry must request fresh readiness and show progress on the button. If the error persists, Desktop must show a temporary notice.
- Connect and Check setup status must keep the current surface visible during the request and show progress on the pressed button. A check must request fresh readiness and report a still-pending setup. Desktop must dismiss that notice on a server change or when setup is no longer required.
- When the server requires first-time setup, Desktop must follow [Desktop onboarding](desktop-onboarding.md#entry-and-ownership). Desktop must wait for readiness before starting Attention subscriptions and other operations that require an active server.
- A connection change from a secondary window's startup blocker must require whole-app restart. Secondary windows must use the main window's active server even when another address is saved for the next restart.
- A connection change from Settings must save for the next restart and keep the current server active until then. Switching servers must not mix server-specific local client state or stop server work. The unsent New Chat draft must be shared across servers.
- Settings must not display the connected server's config path or a Server configuration tooltip. Settings must provide an open-file link action alongside Server connection. When the exact server-reported path exists locally, Desktop must enable opening it in the default platform application, including for remote connections, without machine verification.
- The server-configuration action must occupy a full-width clickable row, with its label on the left and Open plus an outward-arrow icon on the right.
- The server-configuration action must precede the WebSocket address. Open must use bright primary color, including when the unavailable action is disabled.
- Settings option rows must have equal heights and evenly spaced labels and control centers. Adjacent three-option selectors must have approximately 8px between them. The gap between sections must be larger than the heading-to-content gap.
- Theme must offer System, Light, and Dark and default to System. System must follow OS theme changes. The theme setting must replace the debug theme toggle.
- Reduced motion must offer Off and On and default to Off. On must disable animations. OS reduced motion must disable animations even when Off is selected.
- Transparency must default to On. Off must make the window opaque without disabling in-window blur.
- When Transparency is Off or Low-power mode is enabled, Desktop must create opaque native windows rather than painting opaque content over transparent windows.
- Low-power mode must be a boolean defaulting to Off. When enabled, it must disable all blur, behind-window transparency, and animations. Enabling it must not change the saved Transparency and Reduced motion values. Their controls must be disabled with tooltips showing `Low-power mode overrides this`.
- Connection changes from Settings, Transparency, and Low-power mode must require restart and show a dismissible Sonner with Restart. Theme, Reduced motion, Notifications, and Project opening changes must apply immediately. Global settings must govern every Desktop window after taking effect.
- Selecting Restart must dismiss the notice and start relaunch without a loading toast. Relaunch failure must show error feedback.
- Permission, I/O, memory, and disk-storage failures must not trigger settings recreation and must show failure with Retry.
- Adding settings must not change valid saved preferences, including self-update. Missing preferences and unknown enum values must use that preference's default. Unknown fields must be ignored. Only a missing or structurally invalid whole document must trigger recreation with defaults.
- A crash during a Desktop preference write may cause the next launch to reset those preferences to defaults.
- When a settings read failure prevents normal startup, Desktop must show an opaque error shell with Retry without overwriting the file or connecting with guessed settings. After Retry reads the settings successfully, Desktop must offer Restart to create the window with those settings.

## Projects and workspaces

- Shared Project-workspace relationships and detach safety follow the [Projects And Workspaces](project-workspaces.md) specification.
- Choosing a directory already attached to a Project opens that Project. Choosing an unattached directory opens Project creation with an editable name and Project Key. The default name is the directory basename.
- A Project Key is editable at any time, is unique, uses 2–8 uppercase letters or digits, begins with a letter, and is the prefix for future Task Short IDs. Existing Task Short IDs must be unchanged and resolvable.
- Project name is one line, 1–80 visible characters, and has no leading or trailing whitespace. Name and key save together. An unchanged persisted key, including an empty one, must not block a name-only save. Back discards unsaved name and key edits.
- Changing the default workspace or attaching or detaching a workspace applies immediately.
- Workspace catalogs use infinite scroll, contain at most 100 entries per request, hold a bounded page window, show the default first, and then use newest attachment first.
- After a workspace-catalog page-edge failure, loaded rows must be visible with Retry at that edge. A first-page failure uses the standard retryable error state.
- Raw Project Settings catalog pages are not deduplicated or reconciled. Detach must refresh the loaded Workspace catalog from the server, including when the Workspace was already detached. Other Workspace mutations do not refresh loaded pages, which may overlap or be stale.
- Workspace detach confirmation must use an in-window modal over the destination, outside the sidebar layout. Confirm must close the modal and submit the detach through Project Settings. Project Settings must show request progress and success, blocker, or error feedback in the main window.
- Desktop must present every Workspace detach blocker in the existing failure notification with a localized explanation, a positive count when supplied, and a short next step. Retry must use the explicit unlink action without automatic cleanup or new navigation actions.
- For known Workspace detach blockers, Desktop must use the remedies in [Detach blocker guidance](cli-commands.md#detach-blocker-guidance), phrased for Desktop without CLI commands.
- For an unrecognized Workspace detach blocker, Desktop must show localized generic guidance, the blocker code, and any positive count. It must advise updating Desktop and server together without guessing a remedy.
- A workspace row shows the shared shortened-path presentation, default status, and unlink action. Choosing an already attached path focuses its row or gives equivalent feedback.
- Choosing an already attached path outside the loaded pages keeps the current list and scroll position and shows success-style feedback without adding or finding its row.
- Project Settings loads Project metadata and the Workspace catalog independently.
- Project Settings must follow the shared independent-request and local-failure behavior.
- Project Settings must not combine distinct mutation requests or confirmation choices.
- Leaving Project Settings must stop its screen observations without canceling accepted server work. While the window is open, leaving Project Settings must not suppress a started mutation's failure feedback or ordinary content refresh.
- Project Settings metadata contains no Workspace rows or Workspace pagination. Project Settings and New Task obtain Workspace rows from the same Project Workspace catalog.
- A Workspace-catalog first-page failure leaves Project name and Project Key editable and saveable, keeps Attach available, and gives the Workspace area its own Retry state.
- A recoverable Project-metadata failure gives the metadata area its own Retry state while loaded Workspace attach, default, and unlink actions are available. A missing Project uses the ordinary Back behavior.
- Unlink confirmation explains that removal must not delete files from disk or make existing Sessions unreadable, and that active work blocks removal. It requires no typed confirmation.
- Project-scoped New Task uses the only linked Workflow when exactly one is linked, regardless of whether it is the Project default. With two or more linked Workflows, it uses the linked default Workflow. With no linked Workflow, or with two or more and no linked default, New Task is unavailable and directs the operator to Link Workflow. An invalid selected Workflow is visible and permits Backlog Task creation.

## Project task list

- The Project Task list is the unified Project-wide view of Tasks across every linked Workflow. The Home Project workspace's `Tasks` tab and the standalone Project Tasks destination use the same surface.
- With one or more linked Workflows, the Workflow chip strip is above the list. Its controls appear in the order `Sort`, `Link Workflow`, then every linked Workflow. With no linked Workflows, the strip is absent and the empty state provides the only `Link Workflow` action. Each Workflow chip presents no Project-default or validation indicator. Selecting a Workflow opens its board.
- The Workflow chip strip owns its loading and error state independently from Task counts and rows. Before Workflow results are available, it shows `Sort`, `Link Workflow`, then the standard loading or retryable error presentation. A Workflow-list delay or failure must not block already available Task-list content.
- The Task list uses the Project workspace backdrop directly without its own border, island backdrop, or custom surface color. It has no repeated title, separate action strip, search, or filter controls.
- Project Task sorting uses the same Sort chip and popover as Workflow boards. The popover offers `Updated`, `Created`, `Status`, `Title`, `Labels`, and `Short ID`, in that order, followed by the same `Asc`/`Desc` direction selector.
- Sort changes apply immediately while the popover is open. The popover has no Apply, Done, Clear, or Reset action. Changing the field must not change the selected direction.
- The default Project Task order is `Updated Desc`. At that default, the chip is neutral and says `Sort`. Any other order makes the chip primary and changes its text to `Sort · Field · Asc` or `Sort · Field · Desc`.
- One selected order applies inside Active, Backlog, and Done. Status sorting uses the server's Task-status order inside each group and never changes group membership. Workflow Column sorting is not available for the Project-wide list.
- Each containing Project workspace or standalone Project Tasks destination starts at `Updated Desc`. That mounted container owns its selection, which resets when the container remounts and is not synchronized with another mounted Project Task-list destination or persisted across relaunches.
- The fixed column order is Status, Short ID, Title, Dependencies, Stage, Labels, and Workflow. Users cannot resize, reorder, add, or remove columns.
- Every Task is one compact, single-line row with no divider or zebra striping. Hover, focus, press, and selection use rounded animated row treatments.
- Status uses a fixed-size icon column. Dependencies, ID, Stage, Workflow, and Labels reserve only the width required by the widest loaded row, within bounded display limits. Their high-water widths do not shrink while bounded pages rotate. Title uses the available width after other columns and gives up width first.
- ID shows the complete Task Short ID when it fits. When space is constrained, start ellipsis must show its numeric suffix. Its complete value must be available in a tooltip and to assistive technology.
- Title, Stage, Workflow name, and Labels do not wrap. Stage and Workflow name use end ellipsis. Stage uses muted text and a tooltip containing its full value.
- Stage must show one name per Task. For a grouped Current Node, Stage must show the Group name when present, otherwise the first listed member Node's name, otherwise that member's Node Key. An ungrouped Current Node must use its own name or Node Key. Parallel Nodes within one Group must show one Stage.
- Labels use the same fitting-chip and `+N` overflow presentation as board cards, with compact vertical padding readable in a single-line row.
- A Task with direct Blocker Tasks shows the board's dependency-progress chip. A Task without direct Blocker Tasks leaves the Dependencies cell empty.
- The server supplies Stage, dependency progress, and assigned Label display data in each bounded Task-list row. Stage reads must be bounded to the returned Task page and must not read complete Workflow definitions. Desktop must not derive dependency progress or load a separate Project Label catalog to render rows.
- Each section status icon has the accessible name `Status` and opens a tooltip listing every canonical state icon and name without group subheadings or duplicate descriptions.
- Rows are grouped in the order `Active`, `Backlog`, and `Done`. Active contains Waiting for question, Waiting for approval, Interrupted, Running, Queued, and Active. Backlog contains Backlog. Done contains Done.
- Active starts expanded. Backlog and Done start collapsed. The mounted Project workspace owns disclosure state, which resets when it remounts.
- A group with zero Tasks is hidden. Each visible group header shows the server-supplied exact count, including while collapsed.
- A group header's vertically centered chevron, name, count, and other row area form its disclosure control. Its separately interactive, vertically centered status icon opens the shared flattened status legend without toggling disclosure.
- The Task list omits a visible global column header. Its hidden column-header presentation provides accessible labels without reserving list space. Group headers scroll normally.
- The list is one virtualized scroll area. Workflow chips, exact group counts, and the first 25-Task page of every initially expanded group begin loading in parallel.
- Initial loading requests only each expanded group's first page. Infinite-scroll continuation becomes eligible after operator scrolling or restoration of a saved nonzero offset, then paginates each expanded group independently and holds only a bounded nearby page window.
- Collapsing a group unmounts its Task rows and releases its loaded pages. Expanding it starts loading its first bounded page again. Collapsed groups do not load Task rows.
- Each expanded group requests the selected order from the server and restarts its bounded pagination at the first page when that selection changes. A collapsed group is unloaded and uses the current selection when expanded. Desktop must use the server-returned order and must not sort rows.
- The list surface renders while exact counts load, with the standard loading state in the row area. Expanded first pages do not wait for counts or Workflow chips before requesting. Once counts arrive, all non-empty group headers appear together and already loaded rows render immediately.
- An expanded group's first-page loading or failure boundary appears beneath that group header and retries only that group. Later page failures must not discard loaded rows and use the standard retry boundary at the affected paging edge.
- During refresh, each group header must show its last exact count and loaded rows must be visible. Counts and rows may briefly disagree while separate bounded requests converge.
- Project updates refresh exact counts and loaded bounded pages, move Tasks between groups, and restore the selected order without a manual refresh action.
- A sort change keeps rendered groups and rows visible while replacement pages load. A replacement failure keeps the selected order and rendered rows and shows the retryable error for the affected group.
- A sort change must use the current numeric vertical pixel offset when that offset is valid for the replacement content. If the replacement content is shorter, the scroll position clamps to the nearest valid offset. Desktop must not load extra pages solely to restore an otherwise invalid offset. A sort change must not change group disclosure or open Task interactions.
- Live refresh must anchor the leading visible Task at its screen position when possible. If that Task becomes hidden, the list must use the nearest visible position without expanding a group.
- When its Task moves off-screen or into a collapsed group, an open Task Detail must not close. Live reordering must not scroll to keep the selected Task visible.
- The visual vertical scrollbar is hidden while wheel, trackpad, touch, and keyboard scrolling are available. The Task list never scrolls horizontally.
- Task-list scrolling is smooth, including programmatic position restoration and live-refresh anchoring. Reduced-motion presentation positions the list immediately.
- When exactly one Workflow is linked, the Task list hides Workflow because every Task belongs to that Workflow. With multiple linked Workflows, responsive Task columns hide Workflow first, before otherwise-fitting Label chips collapse into their `+N` counter. Labels then hide, followed by Stage, then Dependencies, as available width narrows. Title receives the width available after other columns and truncates. It hides only when that width fits fewer than seven characters. Status and Short ID never hide. Group headers span the full list width.
- Every Interrupted status icon offers Resume through the board operation, including its pending, error, dependency-confirmation, and Execution Target continuation behavior. The server is authoritative, and an unavailable Resume uses the ordinary failure treatment. Other status icons are informational. Activating Dependencies, ID, Title, Stage, or Workflow opens the Task's general Task Detail. The Dependencies chip must not focus the Dependencies section from this list.
- Activating Labels opens the Task Label assignment chooser without opening Task Detail. Successful assignment updates the row. Pending and failure behavior follows the assignment flow.
- An open Task Detail or Label chooser gives its Task row the selected treatment. Only the last-opened interaction shows selection. Closing a Label chooser restores an already-open Task Detail's selection when its row is visible.
- Task Detail uses the global sidebar presentation policy.
- Opening Task Detail adds no route or browser-history entry. Closing it clears its selected treatment.
- The Task table exposes accessible grid, row, grid-cell, disclosure, selection, tooltip, and loading/error labels. Its hidden column-header presentation provides accessible labels. It uses ordinary browser focus and activation behavior and adds no table-specific keyboard-navigation model.
- Leaving and returning to the Tasks tab while the same Project workspace is mounted restores its vertical pixel offset. It must not load special pages or reconcile the former position by Task identity. Remounting resets this state.
- When exact counts show no Tasks, the list groups are replaced with an empty state.
- Before the Workflow request establishes a result, the zero-Task empty state offers `Link Workflow`. The established Workflow result determines the final empty-state action.
- With no linked Workflows, the empty state's primary action is `Link Workflow`.
- With linked Workflows but no Tasks, the empty state says `No tasks yet`. Its primary action is `New Task` when exactly one Workflow is linked or when multiple are linked with a default. Otherwise it is `Link Workflow`.
- A successful Link Workflow action opened from the Tasks empty state returns to Tasks rather than opening the Workflow board. Cancel closes the linking page. Failure keeps the linking page open with its entered state and error presentation.
- A successful New Task action closes creation and reissues the Task-list reads. The successful creation response is authoritative for that operation, while list responses are stale-tolerant. The action must not change the current Backlog disclosure state, programmatically reveal the created Task, or open Task Detail.
- Canceling New Task closes the form. Creation failure keeps the form open with its Draft and error presentation.
- The Project Task list has no persistent New Task action outside its empty state.

## Workflow boards

- Workflow attachment, file opening, and deletion must follow [Declarative workflows](declarative-workflows.md).
- Workflow definition updates must follow the [Apply contract](declarative-workflows.md#applying-definitions).
- A board is scoped to one Project and one Workflow, and shows Tasks from all attached workspaces. Workspace supplies context without restricting the board scope.
- Workflow selection orders the Project default first, then Workflows by last use, then display name. Backlog is fixed left, Workflow Nodes follow their defined order, and Done is fixed right. Join Nodes are not columns. Groups follow their Workflow grouping.
- Every board column must offer an expand/collapse button, including Backlog, the first Active column, and columns containing Tasks.
- An expanded column must place its collapse icon to the right of its Task-count chip and use the same collapse icon for every column.
- A collapsed column must show its Task count.
- By default, Backlog, the first Active column, and columns containing Tasks must be expanded. Other empty columns must be collapsed.
- Manual column choices must last only while the user stays on the current Project/Workflow board and reset after leaving and returning.
- Task arrivals, departures, Questions, and Approvals must not clear a manual collapse choice.
- A Task drop may temporarily expand a manually collapsed column for the move and its confirmation, but must restore the user's choice afterward.
- An unnamed Node Group must have a blank board header. Its columns must keep the existing vertical offset below that header.
- A Task card shows Task Short ID, title, server-native status text, and workspace context only when the Project has multiple workspaces and the Task source differs from the default workspace. It must not show Execution Target facts.
- A Task card with one or more direct Blocker Tasks shows a dependency-progress chip before its Labels.
- The dependency-progress chip uses a circular progress indicator and `satisfied blockers / total blockers` text.
- The chip uses the primary tone while any direct dependency is unsatisfied and the success tone when every direct dependency is satisfied.
- The chip's accessible name is `Dependencies: N of M complete.`.
- Hovering or focusing the chip shows `N of M dependencies satisfied`.
- When every direct dependency is satisfied, the tooltip appends `. Time to cook!`.
- A Task card with no direct Blocker Tasks omits the chip.
- The server supplies both dependency-progress counts. Desktop never derives them from loaded relationship rows.
- Selecting the dependency-progress chip opens Task Detail focused on Dependencies.
- Board cards use infinite scroll in both directions, 25 cards per page, and hold at most three nearby pages per active column. Cards outside the nearby area release their loaded pages. Returning starts at that column's first page in the selected order without changing its expanded state.
- Card bodies show previews with outer whitespace removed, content limited to 512 Unicode code points, and explicit truncation. They must not show full bodies. Only visible cards render Markdown previews. An ellipsis indicates either truncated content or insufficient card space.
- Questions and Approvals have distinct semantic card emphasis. Card selection opens Task Detail.
- Opening Task Detail must not show a loading spinner on its board card. Board card action loading must use the existing footer action area, not the card header.
- Resume appears only when the server says it is available. For a Task queued by the automatic Agent concurrency limit, Resume promotes its queued Current Nodes into explicit admission and starts them immediately despite the limit. The board card renders that queued Resume action as a warning-colored stop sign with the tooltip `Waiting due to concurrency limits`. Task Detail uses the ordinary Resume button. Interrupt appears in the same action position only for exactly one interruptible live agent Session and acts immediately. Several live agent Sessions use Task Detail for per-Session control. Scripts use the Task-wide action.
- For a Task queued behind a [Shared Resource](shared-resource-leases.md#task-interruption-and-continuation), the board and Task Detail must use the resource wait reason and cancellation action.
- Board states include Backlog, idle, queued, running, interrupted, Approval-blocked, Question-blocked, and done.
- Dragging a Backlog Task to its first executable Node starts it immediately without confirmation. That target says `Drag here to start automation`. A drop onto Done performs a manual archive move without normal Workflow completion.
- When an otherwise valid Start or executable Manual Move has unsatisfied Task Dependencies, Desktop opens dependency confirmation before Execution Target selection or another continuation dialog.
- The dependency-confirmation title is `Start task ahead of deps?`.
- The dependency-confirmation body is `This task has N unsatisfied dependencies. Do you still want to start it?`.
- Dependency confirmation has a corner Close control, outline `View deps`, and primary `Start`.
- Dependency confirmation must not list Blocker Tasks.
- Close and ordinary dialog dismissal leave the Task unchanged.
- `View deps` closes the confirmation and returns that result to the board. The board opens the Blocked Task's own Task Detail focused on Dependencies.
- `Start` closes the confirmation and returns one proceed intent to the board. The board applies that result through its start or move action path.
- Dismissing a later continuation leaves the Task unchanged and discards that proceed intent.
- Every manual workflow override requires confirmation. Submitting required values confirms a move that needs them. A move without required values uses a generic manual-override confirmation.
- When a Task has several Current Nodes, dragging any one card copy represents moving the whole Task. Dropping onto any Node that is already Current is a no-op.
- Board card dragging must coexist with local file-path drops on macOS and Linux. A card drag must show a floating preview that follows the pointer, with lift and release motion that respects reduced-motion preferences.
- An accepted card drop must animate from the release position into the destination immediately and stay there while server evaluation, confirmation, or execution is pending. Success must leave the card at that placement without returning through the source column. Cancellation or failure must animate the card back to its server-owned position.
- A Manual Move drop asks the server to evaluate that Task and destination without changing the Task. The board must not receive or store a per-Task list of executable Manual Move destinations. Dragging over a destination makes no server request.
- Columns are neutral while dragging. Red marks only destinations that available authoritative or structural facts already prove ineligible. The desktop must not predict eligible destinations before a drop.
- An ineligible drop makes no workflow change and shows a reason-specific Toast. Unexpected failures use the generic move-failure treatment.
- When exactly one usable incoming Transition contains the destination, Kent selects it automatically. When several are usable, the first dialog phase shows unselected radio choices using Transition labels. Duplicate labels append their source Node names.
- The second dialog phase shows every required value as editable. Resolved values are prefilled and may be overridden. Earlier-Node values show only their output field name and description.
- Advancing to the values or confirmation phase animates the content and dialog size, subject to reduced-motion preference. The dialog has no Back action. Cancel closes it, and choosing another Transition requires another drop.
- Selecting a Fan-Out Transition moves to every target Node. The dialog must not list sibling destinations, and dropping onto one fan-out member never starts that branch alone.
- Selecting an Approval-gated Transition in the Manual Move dialog acts as the Approval without opening another Approval surface.
- Starting or manually moving to executable work opens Execution Target selection when the Workflow asks on first execution. Manual Move also opens it when its configured target is unavailable. Its dialog closes before Execution Target selection opens. A usable fixed policy is not overridden.
- Execution Target selection offers no managed worktree, source `HEAD`, repository default branch, and custom Git ref, defaulting to repository default branch. An unavailable configured target explains the failure and must use the useful prior selection and custom ref where possible.
- Closing Execution Target selection leaves the Task unchanged. Manual Move must not interrupt live work until required target selection succeeds. During Manual Move resolution or setup, Desktop must store the complete Move input and whether it uses configured policy or an explicit target. It must prevent duplicate submission and show one generic pending state without setup-attempt progress. An actual typed setup failure keeps its diagnostic and existing worktree in the originating dialog with Retry current target, Choose another Execution Target, and Cancel. Other Manual Move failures use the ordinary error surface.
- Desktop must keep Task Start, Resume, and Move pending while the server prepares execution and commits the action's atomic cutover. A Task being started must be in Backlog during preparation. Preparation progress must be operation feedback and must not become Task or Current Node state. Preparation failure must surface the typed diagnostic and applicable ordinary retry or Execution Target selection without creating a canonical setup-recovery item. Failure must not trigger client-side restoration of Task placement or automatic retry. Leaving the route, disconnecting, or closing Desktop must stop only local observation. Reconnection must not refresh Task state or replay the action.
- Board movement, Done permission, paging, status, Resume, and Interrupt follow server-authoritative live execution facts. The desktop never infers blockers from stored Task state.
- Submitting a Manual Move revalidates it. If the Task or Workflow changed while its dialog was open, the desktop uses the ordinary move error and provides no dedicated stale-preflight recovery flow.
- Invalid and default-Node-only Workflows must be visible with their Tasks. Invalid Workflows permit Backlog creation, editing where allowed, and comments, but disable drag, Start, Resume, manual move, and Done. Existing executable Nodes created under an earlier valid definition must offer their server-provided Resume and Interrupt actions.
- The board must show Workflow execution-validation issues in a collapsible notice. Those issues must not add a warning or confirmation step to Backlog Task creation.
- A non-startable Backlog Task must be visible.
- Dragging near a board or hovered-column edge scrolls that surface with increasing speed. Horizontal and vertical scrolling can run together. Horizontal takes priority if both cannot be reliable.

## Desktop task search

- The main window's application chrome always has a Search icon at the outer edge of its navigation controls. Search is the rightmost navigation control on macOS and the leftmost navigation control on other platforms. It is adjacent to the back and forward controls when they are visible.
- Selecting the application-chrome Search icon opens global Search from every ordinary page in the main window.
- `Command-S`, `Control-S`, and `Alt-Space` open global Search from every ordinary page in the main window. These shortcuts suppress their platform or browser default action.
- Global Search covers every Project.
- Separate native windows do not provide global Search.
- A board has a `Search` chip immediately after the Unblocked chip. It uses the same visual treatment and height as the Labels chip.
- The board Search chip opens Project-scoped Search that spans every Workflow linked to that Project.
- Selecting either Search entry point opens the single centered command-palette dialog over a blurred backdrop. The board entry point filters results to the current Project, while the application-chrome entry point searches every Project. The dialog uses a frosted-glass surface.
- Global Search applies no Project or status condition.
- Project-scoped Search applies only the current Project and no status or other condition.
- Opening either entry point while Search is open must set the dialog's navigation scope without opening another dialog.
- Opening Search animates the backdrop from unblurred to blurred. Its island fades in while moving upward by 30 pixels into place.
- Closing Search reverses that motion: the backdrop unblurs while the island fades and moves 30 pixels downward. Search must be mounted until the complete exit finishes. Search uses the fast motion duration. These motions are subject to reduced-motion preference.
- Search and its blurred backdrop appear above the main content and an open Task sidebar. Opening Search must not close or otherwise change the sidebar.
- The search input is an inline top row separated from the results by one thin divider. The input is not a nested island.
- The dialog focuses the input when it opens.
- Search uses the case-insensitive literal Task Search contract.
- Search includes Task Short IDs, titles, complete bodies, and Comments.
- Desktop submits a nonblank searchable query 300 milliseconds after the last edit.
- A blank query, a literal query without a searchable trigram, or a searchable query with no matching Tasks collapses the dialog to the Search field without explanatory copy.
- Initial Search loading expands a centered loading indicator beneath the input. Replacement loading keeps prior results visible without adding a loading indicator to the input.
- The dialog grows downward from a stable top edge as results appear and shrinks back to the Search field as they disappear. Size changes animate subject to reduced-motion preference.
- While a replacement query is debouncing or loading, the prior results must be visible and usable.
- Desktop stores one search query in process memory across global and Project-scoped Search. Changing scope reruns that query within the selected scope. Restarting Desktop clears the query.
- Closing and reopening Search must restore the selected Task group for that scope while its result set is current.
- Results use infinite scroll and must follow the server's Task grouping, hit pagination, and ordering. Desktop must not deduplicate repeated Task groups across pages.
- Each selectable result represents one returned Task group. It shows a status icon, Task Short ID, and title.
- Search uses the same status-icon mapping and semantics as related-Task rows in Task Dependencies. The status icon appears immediately before Task Short ID.
- Hovering a Search status icon shows its expanded localized status name.
- Task Search must not return Node or column display names. Desktop uses the localized status kind, such as `Done` or `Running`, and must not derive a display name from Node IDs.
- Task Short ID uses the ordinary foreground color. The title uses the same typographic hierarchy as a Task card.
- A result previews at most the first three returned non-Short-ID hits in their server-provided order. Desktop must not rerank hits.
- A returned Short ID hit uses the Task Short ID header without additional emphasis or a duplicate preview and must not consume a preview position.
- Desktop applies the preview allowance independently to each returned Task group, including a repeated group on a continuation page.
- Each hit preview shows the server-provided matching fragment and emphasizes the matching text without a text source-kind label or a general horizontal inset.
- Comment-hit previews use a message-bubble icon in the same muted foreground color as the surrounding hit text. They have no connector bar or additional horizontal inset.
- When the Task has undisplayed hits after the highest ordinal represented by the Short ID header or a preview, the result shows a plain muted `…N more hits` line using the server-provided total hit count and hit ordinals.
- When a result set arrives, its first Task group is selected unless the stored selection identifies a group in that result set.
- Up Arrow and Down Arrow move selection without moving focus from the input.
- Actual pointer movement over a result moves selection without moving input focus or scrolling the result list. Results moving beneath a stationary pointer do not change selection.
- Arrow navigation must not change the list position while the selected result is visible. When selection crosses a visible edge, the list scrolls only enough to reveal that result and animates the scroll smoothly, subject to reduced-motion preference.
- At the last loaded result, Down Arrow is a no-op until another result arrives. At either loaded boundary, repeated navigation never wraps or resets selection to the first result.
- Selecting a row with the pointer or pressing Enter for the selected row closes Search and opens that Task in the Task Detail sidebar.
- Escape and backdrop selection close Search without opening a Task.

## Labels and board sorting

- An ordinary Board Task card click must open Task Detail. Shift-click must open an existing Task Session in ordinary Chat navigation. The card context menu must offer `Open in Chat` for active and paused Tasks. These Chat entry points must use the same applicable Sessions, direct-open behavior, and multiple-Session picker as Task Detail. Opening Chat must not create a Session or resume the Task. Pending Question actions must be separate.

- Boards have one transparent filter-and-sort row. Its controls appear in this order: `Labels`, `Sort`, `Unblocked`, `Search`. It has no status, attention, or column filter.
- `Sort` uses an icon followed by text and opens a popover styled like the Label chooser.
- The Sort popover lists `Updated`, `Created`, `Labels`, and `Short ID`, in that order. An `Asc`/`Desc` segmented selector controls the direction.
- The Sort popover has no Apply, Done, Clear, or Reset action. Sort changes apply immediately while the popover is open, and changing the field must not change the selected direction.
- The default is `Updated Desc`. At that default, the chip is neutral and says `Sort`.
- Any custom order makes the chip primary and changes its text to `Sort · Field · Asc` or `Sort · Field · Desc`.
- Each Workflow board opens at `Updated Desc`. Switching away and back or relaunching Desktop resets the sort.
- One selected sort applies inside every board column. Board field comparison and tie-breaking follow the Workflow orchestration specification.
- Label filtering, Unblocked filtering, and sorting never change each other's selected state. Every active board filter combines with logical AND before the server sorts.
- A sort change keeps rendered cards visible while replacement pages load. If replacement fails, Desktop keeps the selected sort and rendered cards and shows the retryable board or column error.
- A sort replacement keeps each column mounted and uses the board's card movement animation, subject to reduced-motion preference. Desktop makes a best effort to restore the visible position, but that position may move as replacement card heights settle or normal bounds clamp it.
- The Unblocked filter uses a two-state chip labeled `Unblocked`. Its inactive state applies no dependency restriction. Its selected state includes only Tasks with no direct Task Dependencies or no unsatisfied direct Task Dependencies.
- The Unblocked chip uses the same styling and padding as the other filter chips. It appears after the other filters and before search.
- The Unblocked filter applies to every board column and every column count.
- The Unblocked selection belongs only to the current board route. Desktop resets it when the operator leaves the board or selects another Project or Workflow. Desktop must not persist it across relaunches.
- Unblocked filter changes apply immediately through server filtering. Existing cards and counts must be visible until their corresponding replacement arrives, and each authoritative result applies as it arrives. If a replacement fails, Desktop must show the affected prior result with a persistent Retry error.
- The trigger says `Labels` with no filter, `Labels · N` with named Label conditions, and `No labels` for the unlabeled filter. N counts included and excluded Label conditions. A clear action appears only for an active filter.
- One Label filter and its OR/AND mode apply to every board in a Project and persist for that Project in the desktop installation. They are not shared with other clients. OR is the default.
- Board Label filtering uses the shared Label-expression semantics in the Workflow orchestration specification.
- `No labels` clears all named Label conditions and disables OR/AND. Selecting it again removes that filter without losing the remembered named mode. Selecting a Label clears `No labels` and restores the remembered mode. Clear removes the filter and restores OR.
- Filter changes apply immediately through server filtering while the chooser is open. There is no Apply step. Existing cards must be visible without a replacement loading state until new content arrives. Active filters change each column count to the matching Task count.
- Deleting a participating Label removes its included or excluded condition from the saved filter. Removing the last named Label condition clears the named restriction. Deleting another Label must not change an active `No labels` filter.
- One chooser manages filtering, Task Label assignment, and Label creation, renaming, and deletion. There is no separate Project Label page.
- Search is case-insensitive substring matching and follows the Project's manual Label sequence. While search has text, the chooser hides reorder handles and must not permit reordering. When no exact case-insensitive name exists, offer `Create “…”`.
- After a Project Label reorder succeeds locally or arrives from another client, active boards refresh their card pages and adopt the resulting server order while showing rendered cards until replacement pages arrive.
- A Project permits at most 100 Labels. At the limit, search and selection are available and creation explains its unavailability. Deletion restores creation.
- The chooser shows at most 10 scrolling result rows, keeps search and context controls visible, must not close for selection or management actions, and discards an uncommitted rename on close.
- In board filtering, activating a named Label row cycles from neutral to included, from included to excluded, and from excluded to neutral. Included shows a green checkmark. Excluded shows a red X. Neutral shows neither state icon. A Label created from the filter chooser must be neutral.
- In the board filter chooser, `No labels` is fixed before the Project Labels and has no reorder handle. Each Project Label has a six-dot reorder handle when at least two Project Labels exist.
- Only the reorder handle starts a drag. Pointer dragging scrolls the result list near its vertical edges. Keyboard reordering keeps the destination in view and supports start, movement, drop, and cancellation.
- Dragging previews the requested sequence. Dropping persists it once. The chooser must immediately project the requested sequence and show reorder loading while saving. It must adopt the authoritative response on success. On failure, the chooser must restore its prior catalog only if its own projection is installed. It must not overwrite a newer admitted catalog. It must show the reorder failure notification without a repair read. The operator may submit another reorder through the ordinary action.
- While create, rename, delete, or reorder is pending, the chooser must show loading for that action and prevent its repeated submission. Label selection and unrelated catalog actions must be available. Unrelated catalog actions must be allowed to race without client reconciliation. Separate choosers and windows do not coordinate their requests.
- Rename edits in place and can be committed or cancelled. Validation failures appear inline. Deleting a Label requires confirmation and removes it from all Tasks.
- Assignment omits OR/AND and `No labels` and keeps binary row selection. It otherwise has the same chooser search and Label-management behavior. A Label created from an assignment chooser appears and becomes selected after creation succeeds. Labels are neutral chips ordered by the Project's manual Label sequence in the chooser, Task Detail, and board cards.
- Board cards show fitting complete Labels in their footer. When some Labels cannot fit, `+N` occupies the last fitting position. Task Detail places Labels directly after Task ID. The entire Label value opens the chooser.
- A board card lays out its dependency-progress chip before Label chips. Labels use only the width available after that chip and follow their `+N` behavior.
- Task Label assignments can change in every Task state. Assignment changes update immediately, then adopt the server result. Failures restore the prior state and show a persistent Retry error.
- During connected use, Task Label assignment must accept rapid edits eagerly and queue them without requiring the operator to wait after each selection. Assignment loading must not block further Label selection.
- Leaving the destination that owns queued Task Label edits must discard selections that are unsent when its scheduled local cleanup finishes. Queued selections may submit before cleanup finishes. Submitted requests must finish normally.

## Tasks

- Ordinary navigation that opens or reopens Task Detail must start at the top, regardless of the Task's attention state or Comment scroll position.
- Back and Forward that reopen Task Detail must start at the top without replaying an earlier focus request.
- Clicking an already-open Task without an explicit target must be a no-op.
- An explicit attention, Approval, or “view dependencies” action must jump to its requested target, including when the Task is already open or the operator has scrolled away from that target.
- An explicit focus request must not affect later ordinary openings.
- Task Detail must keep the scroll offset when rows load or resize. An explicit jump must position the requested item below the sidebar header.

- Task Detail must identify Current Nodes by their workflow display names in effective Agent and thinking labels and their tooltips, not by Node IDs.

- New Task requires title and accepts optional body, Project Labels, Source URL, and source workspace. Workflow selection is outside the form.
- Every New Task entry point must show an optional Source URL text input after the description. It must default to empty and accept arbitrary text without URL validation. Its placeholder must be `Full URL of the original issue or task`.
- The source-workspace selector uses the Project Workspace catalog with infinite scroll and bounded page retention.
- Source-workspace options use the Workspace-name presentation.
- The source workspace defaults to the opened attached Workspace or Project default Workspace. A detached initiating Workspace is omitted and the Project default is selected.
- An attached initiating Workspace outside the loaded pages must be one pinned option for the dialog lifetime and appear before loaded rows.
- The selector presents one option per Workspace identity even when raw catalog pages overlap.
- If page retention discards the selected Workspace's page, the selector must store one compact selected-Workspace summary. A loaded row for the same Workspace takes the summary's place.
- While an initiating Workspace read is pending, Desktop must not automatically select the catalog default.
- If the initiating Workspace read fails, Desktop keeps that failure distinct from detachment and offers an independent Retry. It must not discard loaded catalog pages or form Drafts, or automatically select the catalog default.
- Retrying the initiating Workspace read must not restart the Workspace catalog.
- An explicit source-Workspace selection commits immediately. A later initiating Workspace result or Retry must not replace it.
- With one workspace, source-workspace selection is shown but unavailable.
- Selected existing Labels are assigned atomically with Task creation. Creating a Label during Task creation selects it after Label creation succeeds. Create Task is unavailable while Label creation is pending. Canceling or failing Task creation must not remove that Label from the Project.
- Creation makes a Backlog Task without starting automation. Title and body must be editable in every Task state. Source workspace is editable only in Backlog. A managed Execution Target is tied to its original source workspace. No-managed-worktree execution uses the Task's current source workspace.
- Task creation and editing show server validation errors.
- Task Detail can appear inline, in a separate window when supported, or as a standalone destination. Reopening an already separate Task Detail focuses it rather than duplicating it. Closing it after a mutation reissues its visible reads.
- A separate Task Detail window must not be pinned always on top.
- On wide layouts that place Description and Metadata side by side, both islands must have exactly the same height. Their shared height is the maximum of the Description intrinsic height and the Metadata intrinsic height.
- Side-by-side Description and Metadata islands use the same surface elevation and render their complete shadows without clipping.
- Metadata property labels use one consistent font size, line height, weight, and foreground treatment. Value typography may communicate value semantics such as code, status, or muted secondary information.
- Task Description uses the shared collapsible large Markdown field.
- Long descriptions use a collapsed intrinsic height of roughly half the available height, bounded by about five and ten rendered lines. Collapsed text must fill the Description island's allocated height, including extra height supplied by Metadata. The fade and expand action must stay at the bottom of that allocated viewport and appear only when the full Markdown overflows it. Expansion lasts until that Task Detail closes, keeps the description top anchored, grows downward, and occurs automatically for editing.
- A Markdown task-list item uses one product-styled checkbox in place of its list bullet.
- Selecting a checkbox in an editable Task description updates the local Markdown body Draft without saving it. Task Save persists the changed body.
- From an editable Task description with a valid title and a dirty Draft, the text-field submission shortcut must submit the current Task title and body together.
- From an editable Task description with a clean Draft, the text-field submission shortcut must close description editing without a Task mutation.
- While a dirty Task Description Save is pending, editing must be active and the Draft must be complete.
- A successful dirty Task Description Save must close editing after the server operation completes.
- A failed dirty Task Description Save must keep editing active without discarding any part of the Draft and must present the mutation error.
- Task Detail begins with Inbox, which contains current blockers and answer, Approval, and Resume controls. Comments have composer, list, edit, delete, and count. There is no completed Workflow movement or execution-history view.
- Task Detail shows Task Short ID, title, Markdown body, Project, Workflow, source workspace name and root, all Current Nodes and states, completion state, and available actions including Task Delete. When available, it also shows Execution Target, managed worktree, requested revision, resolved commit, branch, Agent role and execution state, Session identity, source URL, and assignee or column.
- Source root and Execution Root are not separate facts. Unavailable expected facts are hidden. Useful continuity facts may be empty or unassigned. Unexpected meaningful absence is an unavailable or error state. Unavailable managed worktrees have no managed-worktree fact.
- Visible values copy by selecting the value itself, with clipboard feedback that identifies the copied value on success and includes the error on failure. Short commit display copies the complete commit. Actions that copy deliberately hidden content must use explicit controls.
- Source URL is read-only in Task Detail. GitHub issue links must display as `owner/repo#123`, show the full URL on hover, and open the full URL externally. Other valid web, secure web, and mail links use their host as the label and open externally. Other values are plain source text.
- Source display must also recognize standard Jira, Linear, and Confluence URLs without fetching their content, including self-hosted Jira and Confluence. Jira links must display as `site · ABC-123`, Linear links as `workspace · ABC-123`, and Confluence links as `site · Page title` when a title is available in the URL or `site · Page 12345` when only the page ID is available. These links must use the full original URL for hover and opening.
- Source display must also recognize GitLab, Azure DevOps, and YouTrack issue links using URL-only formatting. This display behavior must not require importing from those services.
- Task Detail must show a read-only pull request URL when present. Desktop must not offer pull request URL editing.
- A Task card with a pull request URL must show a pull request icon in its footer after the spinner or placeholder and before dependencies, using secondary foreground contrast. The icon must be visible without dependencies. Selecting the icon must open the pull request URL through the ordinary external-link action.
- Existing displays of current Transition Parameter values, including pending Workflow Approvals, must render whole external URLs as links, values starting with `./` as literal text, and ordinary content as Markdown. Parameter text uses the same size and secondary text color as the approval commentary. A copy action at the right edge of the Parameter heading copies the original value. Its tooltip says `Copy value to clipboard`, and successful copying shows `Copied`.
- Only a whole Parameter value with a filename extension can identify a client-local file. A path may be absolute under the client operating system's path rules, home-relative, or a local `file://` URL. Desktop checks the exact path, including any spaces, once when the value becomes visible. The result stays displayed as the reader scrolls. Markdown destinations use ordinary Markdown rendering.
- Desktop must check supported network paths in the background using the operating system's existing access. Kent must not request credentials or permissions for this check. Operating system prompts that Kent cannot suppress follow the operating system's behavior.
- Existing client-local image paths must render inline where possible. Existing other client-local file paths must open in the OS default application when selected. Missing paths must use ordinary rendered content.
- If an image cannot render, Desktop must show its path. Selecting the path must open it when possible. If opening is unavailable or fails, Desktop must copy the path instead.
- An attempted native file-open failure must produce an error notification with its diagnostics, including when copying the path succeeds. Copy feedback must not conceal that error. If copying also fails, Desktop must report its diagnostics.
- Local image previews in Transition Parameter output must be limited to files of at most 20 MiB. Larger files must show the clickable path instead. This limit must not restrict opening the original file or remote Markdown images.
- Core Task Detail, Task attention, Comments, and Activity load independently. Comments and Activity start their first page asynchronously and in parallel without blocking other Task Detail content. Attention loading must not block core detail. Opening from Inbox focuses its requested attention item once available. Live server changes update open Task Detail without replacing unsaved title or body edits or collapsing the surface.
- Comments and Activity use 50 rows per page, newest first, and hold at most 10 nearby pages per feed.
- A Comment header's author title must occupy all width left after its icon, timestamp, and delete action. The title must ellipsize only when that space is exhausted, both while editing and viewing the Comment.
- Each feed uses edge-driven infinite scroll in both directions. Loading beyond the page budget evicts the farthest page on the opposite side, and returning to an evicted side reloads it.
- Live feed changes refresh the loaded bounded pages. Desktop keeps the visible row steady when it is loaded and otherwise uses the nearest loaded position.
- After a page-edge failure, loaded rows must be visible with Retry at that edge. A first-page failure and an empty feed use the standard feed error and empty states.
- If core Task Detail, Task attention, or live Task observation fails, Task Detail must replace its page content with the standard error state. The error must not appear above a separate scrollable Task body. Attention and observation failures must offer Retry for the failed operation. Core detail failures recover by reopening or refreshing Task Detail. Deleted comments are hidden.

## Task dependencies

- Desktop follows the Task Dependency behavior in the Workflow orchestration specification.
- Task Detail places one flat Dependencies area after the description and metadata islands.
- The Dependencies header shows the exact dependency-progress chip used by Task cards.
- The Dependencies header omits the chip when the Task has no direct Blocker Tasks.
- Dependencies contains `Blocked by` first and `Blocks` second, separated by one divider.
- Each subsection header is a separate row and includes its relationship count and an icon-only Add control.
- Add uses the circular icon-control presentation.
- Empty subsections must be visible with reachable Add controls.
- The `Blocked by` and `Blocks` lists are complete and do not paginate.
- Each related-Task row shows one status icon, Task Short ID, and one-line title.
- A related-Task title truncates with an end ellipsis through layout. Desktop must not shorten or rewrite the source title.
- A related-Task row must not show its Workflow name.
- Related-Task rows put Tasks whose status is not `done` first, then order each group by Task Short ID.
- `done` uses a success-colored circular checkmark.
- `backlog` uses an empty foreground-colored circle.
- `active` uses a static primary-colored progress circle.
- `queued` and `running` use a spinner.
- `waiting_approval` and `interrupted` use a secondary-colored circle.
- `waiting_question` uses a primary-colored question-mark circle.
- The Desktop sidebar owns a navigation stack for sidebar-local movement.
- Opening a root sidebar destination must discard the prior sidebar stack and establish a new root.
- Selecting a related Task pushes Task Detail onto the sidebar stack.
- Selecting a Task already in the stack returns to that Task and discards every later destination.
- Dependency Add opens a compact picker with project-scoped full Task search.
- The picker places a New Task plus action beside and after its search field, with compact existing-Task results below.
- The picker smoothly morphs its height as search results and state feedback appear or disappear, subject to reduced-motion preference.
- Selecting New Task from Task Detail pushes the ordinary New Task form and adds the originating relationship as a removable prepared relationship.
- Selecting an existing Task adds it in the chosen `Blocked by` or `Blocks` direction without opening Task Detail.
- After an existing Task is added, the picker must be open and must remove that Task from its eligible results.
- Reaching a direction's 50-Task limit closes its open picker and leaves the accessible disabled Add control visible.
- The picker excludes the open Task when present and Tasks already related or prepared in the chosen direction.
- A Task prepared in one direction is eligible in the opposite direction. Task creation applies the ordinary reciprocal-relationship validation.
- Desktop must dismiss the preceding New Task creation-error notification before sending each New Task creation request.
- Successful New Task creation must only pop the current sidebar destination.
- Back returns to the preceding sidebar destination.
- Back is hidden at the root.
- X closes the complete sidebar stack.
- The sidebar has no Forward action.
- The sidebar holds at most 50 destinations.
- A push beyond the limit must not change the root and must evict the oldest non-root destination.
- Only the current destination may be mounted and live.
- Back restores Task Detail description expansion, selected Comments or Activity tab, unsaved Task title and body edits, unsaved new-comment text, and one edited-comment draft.
- Restored Task Detail reissues its independent server-owned reads and layers saved unsent input over the returned projections.
- Inactive Task Detail data follows the ordinary Desktop query-cache lifetime.
- A mounted Task or Project destination that receives a typed missing result goes Back, including closing when it is the root.
- Missing destinations in the stack are skipped lazily when Back reveals them.
- Leaving the Desktop screen that owns a root sidebar closes that root unless another root has replaced it.
- Completion from a replaced destination must not close or change the replacement sidebar.
- Related New Task disables header Back and X only while its atomic creation request is pending.
- Ordinary New Task keeps header Back and X available while its request is pending.
- A failed related creation restores header Back and X and must offer the form recovery path.
- Successful Project deletion from Project Edit closes that mounted Project Edit sidebar.
- Inbox Previous and Next replace the current Inbox Task without adding sidebar history.
- Related-Task navigation and Dependency Add are unavailable while a Task or comment save is pending.
- Relationship Remove is independently available while another Task Detail save is pending.
- Pop out opens only the current Task and closes its originating sidebar after the separate window opens.
- A pop-out completion from a replaced destination leaves the replacement sidebar open.
- Each relationship row has an accessible trailing Remove action rendered as a minimal uncircled red `X`.
- Remove acts immediately without confirmation.
- While removal is pending, Desktop must show a spinner on the relationship row. After success, Desktop must refresh the relationships and progress counts from the server.
- Dependency actions use icon-only controls outside confirmation dialogs.
- The `Blocked by` picker's New Task action opens the ordinary New Task form for a new Blocker Task.
- The `Blocks` picker's New Task action opens the ordinary New Task form for a new Blocked Task.
- Related-Task creation uses the open Task's Project and Workflow.
- Related-Task creation defaults source workspace to the open Task's source workspace and keeps the ordinary source-workspace selector available.
- Every New Task form places Dependencies immediately after Labels.
- Desktop New Task exists only as a sidebar destination. It has no fallback dialog or separate native-window route.
- New Task Dependencies uses the same two visible subsections, selected-row presentation, and Add controls as Task Detail.
- New Task permits up to 50 prepared `Blocked by` Tasks and 50 prepared `Blocks` Tasks.
- New Task labels dependency progress as a preview and derives it from the selected Blocker Task statuses available in the form without separate polling or refresh orchestration.
- The New Task dependency picker's New Task action pushes another New Task destination without a relationship to its unsaved parent.
- Selecting a prepared relationship row uses ordinary Task Detail sidebar navigation. When that Task is absent from the stack, Back restores the authored New Task Draft. When that Task is already in the stack, including the originating Task, Desktop returns to that Task Detail, discards New Task and its Draft, and has no Back return to that Draft.
- A stacked child New Task keeps Back and X available while Task creation is pending.
- Leaving a stacked child while creation is pending must not cancel creation. A late success creates the child Task but must not navigate or add it to the restored parent Draft.
- Canceling a stacked New Task returns to the complete parent Draft with its picker closed.
- Successful creation of an active stacked New Task returns to the complete parent Draft with its picker closed and adds the created Task as a prepared relationship in the requested direction.
- The restored parent Draft includes title, description, source workspace, Labels, and prepared relationships. Field validation is recomputed on the next submission.
- Submitting New Task atomically creates the Backlog Task and every prepared directed Task Dependency.
- A New Task creation failure creates neither Task nor any relationship, must not discard any part of the form, and presents the server error in a user-facing notification.
- Canceling New Task creates neither Task nor relationship.
- The Add control is unavailable with an accessible explanation when its relationship direction has reached the 50-Task limit.
- Kent rechecks the limit when New Task is submitted.
- Dependency changes reissue open Task Detail and visible board-card reads. A later dependency mutation revalidates its safety-critical facts rather than relying on those projections.

## Inbox, questions, approvals, and notifications

- An agent-answered Question in the transcript must show a small faint `Answered by agent <session ID>` line below the commentary block. Clicking the line must copy only the Session ID and use the same copy feedback as Task Detail copyable values. Human answers and older answers without recorded agent identity must omit this line.

- If the native Desktop app's attention subscription drops transiently, it must resume observation in the background without opening a duplicate subscription. Desktop must log the failure for diagnosis without showing a listener-loss notification. This exception applies only to transient loss of the native attention subscription. Recovery must not affect other requests or replay missed alerts.
- Inbox lists the global infinite-scrolling attention feed. Task Detail owns Question and Approval actions through its bounded Task attention view.
- If the server rejects the native Desktop attention subscription because setup is required or runtime activation failed, Desktop must show the confirmed cause and how to address it. The notice must direct the operator to fully quit and reopen Desktop once the server is ready and must omit Retry. For other failures to start and terminal failures, Desktop must show a notice with Retry. While the notice offers Retry, it must stay open until Retry is selected, with no timeout, close button, or swipe dismissal. Retry must clear the notice and start a new attention subscription only when the previous attempt has failed.
- If the window showing the Retry notice closes before Retry is selected, Desktop must show the same notice in one other suitable window. If none is available, Desktop must show the notice when a suitable window becomes visible and registered, including when a minimized window is restored.
- Inbox-opened Task Detail can move through the live Inbox order with Previous and Next. After resolution removes the open Task, Next advances to the replacement item. These controls are unavailable outside Inbox.
- The top Task Detail action opens or focuses the highest-priority unresolved attention. Every unresolved item not awaiting an answer result must offer its applicable inline controls. Preparation failures use the ordinary Task action failure presentation defined by [Workflow Orchestration](workflow-orchestration.md#execution-targets-and-worktrees).
- Home Inbox shows only task-scoped attention. It has no Workflow-validity badge or section.
- Home Inbox, in-app alerts and system notifications show the Task short ID and title on the first line. The second line shows the Question preview or the following summary:
  - A Transition Approval shows `<source Node label> → <target Node label> transition`. For parallel targets, show `<source Node label> → <first target label> and <number of additional targets> more`.
  - A file access Approval shows `Session wants to access 1 file` or `Session wants to access <count> files`. A standalone Session uses its short ID in the notification title.
  - An interruption shows `Task <short ID> was interrupted`.
- Task Detail must label its Session action `Open in Chat`, or `Open in CLI` where Chat is unavailable. The action must include Sessions referenced by Current Nodes, even when the Task is paused, alongside live Sessions. Opening Chat must not resume the Task or start an Agent. With no applicable Session, the action must be absent. With one applicable Session, it must execute the action directly. With multiple applicable Sessions, it must show a scrollable popup using the Task search popup's row treatment. Each one-line row must show one label in the small body font: the Session name, otherwise its Current Node's Agent role name, otherwise its numeric Session ID. A historical Session without any of those labels must use its UUID. Rows must not show a Node label alongside the Session label. Activating a row must act only on that Session. Open in CLI must keep its command-copy behavior. The `Interrupt` action must keep its Task-wide behavior without a Session picker.
- Home Inbox items must highlight their complete area on hover, including the Open in Chat action. That action must occupy the header row and reduce only the title's available width. The body must use the full item width. Session list titles and bodies must use the full item width without reserving space for an absent action.
- Questions support suggestions, freeform commentary, recommendations, pointer or keyboard selection, and ordinary focus navigation. An option Question selects its valid recommended option by default and otherwise selects option 1. Malformed recommendation metadata follows the same option-1 fallback. Live refresh must not change the user's selection or draft. Selection and recommendation are distinct states. A Question with no suggestions has only freeform response and must not offer `Neither`.
- Runtime Approvals use the actual prompt and approval-specific choices. They select the one-time allow choice when offered and otherwise the first offered choice. They must not offer `Neither`. Deny requires commentary. A consolidated outside-workspace Approval begins with `Agent wants to access a batch of files, but <count> are outside workspace dir:`, shows every unique model-provided path and any different real resolved path as an ordered bullet, and ends with `Allow this access?` before its choices. Workflow Transition Approval must offer only Approve and show the current source Node, Transition Key and label, target Nodes, required values, and commentary where available, with typed choice unavailability as defined by [Pending Approvals](declarative-workflows.md#pending-approvals).
- Task Detail sends each `Submit answer` independently and must not collect responses across Questions or runtime Approvals.
- In Task Detail, number shortcuts must target the first Question or runtime Approval whose top is visible. In Chat, number shortcuts must target the current Question or runtime Approval only when the picker is expanded and the top of the prompt is visible. Unmodified number keys `1`–`9` select the corresponding choice, then focus its commentary field. `0` always selects `Neither` when offered, including when its numbered choice also has a `1`–`9` shortcut. Each radio button must be followed by the choice number and a dot before the option text; `Neither` must show only `0.` as its number. Hovering the radio button must show its available shortcuts in a tooltip. Number shortcuts must not intercept typing in editable fields. Enter sends the selected answer; Shift+Enter inserts a newline.
- Selecting `Submit answer` removes that prompt from local attention before Kent reports the result.
- Task Detail moves focus to the next unresolved prompt's first answer control.
- The next prompt accepts edits and submission while earlier answer deliveries are in progress. Answer deliveries may finish in a different order.
- Task Detail must apply ordinary server broadcasts and answer results to its available attention state. Successful answers may refresh attention through the ordinary domain refresh path.
- When a Question starts waiting on an open Task, Task Detail must refresh its reads and apply the updated attention.
- If delivery fails while the same Task Detail is present, Task Detail must restore the submitted selection and commentary for the exact Session, Step, and Tool Call ID in its latest available server order unless that state identifies the prompt as resolved. It must surface the failure and permit resubmission without moving focus away from another prompt being edited.
- A failed answer must not trigger an additional pending-prompt read. If delivery and observation both fail, an already-resolved prompt may be visible until a later broadcast, independent read, or explicit resubmission supplies its authoritative outcome.
- Task Detail must not replay a failed answer automatically.
- If delivery fails after the operator leaves the originating Task Detail, Desktop discards the submitted answer state and identifies the Task in the failure notification. Reopening the Task uses server-provided defaults for an unresolved prompt.
- Leaving Task Detail discards unsubmitted Question and runtime Approval answer state.
- A prompt resolved by another client disappears without feedback.
- Task Detail must not offer Decline for Questions or runtime Approvals.
- Interrupt acts immediately without confirmation.
- Task Detail opened from Inbox must not close after resolution while Inbox updates in the background.
- Desktop attention includes workflow Questions, workflow Approvals, ordinary Session Questions and Approvals with a Desktop response surface, and executable Nodes interrupted by errors. It excludes user interruptions.
- Notifications must offer Automatic, Native, and In-app and default to Automatic. This setting must govern all attention alerts, including Task attention, Session prompts, Session turn-end alerts, and Session naming failures. This setting must not change ordinary action and error feedback.
- Desktop must keep a single attention observation active while any Desktop window is open, including when the main window is closed. A secondary window may display in-app alerts but must not observe global attention or send system notifications on its own.
- In Automatic mode, the focused Desktop window must show a persistent in-app attention notification, including when that window is a Chat popup. An ordinary Session prompt must not show a duplicate notification while its owning Session Chat and picker are already the focused destination. If no Desktop window is focused, Desktop must attempt a system notification when available.
- Native mode must send native-capable attention alerts to the OS even when a Desktop window is focused, without duplicate Sonners.
- Desktop must show each in-app attention alert in at most one suitable window. It must prefer the focused window, then the main window if suitable, then one suitable secondary window. If no suitable window can display the alert, Desktop must skip it without saving, queuing, or replaying it.
- In In-app mode, Desktop must deliver attention alerts as Sonners even when no Desktop window is focused.
- Selecting an in-app attention notification must open Task Detail or Session Chat through the main window at the relevant attention item, reopening the main window if needed. Selecting the notification in a Chat popup must leave its Chat in place. Every attention alert can be closed regardless of duration.
- On macOS, selecting a system notification for a Session must focus its existing separate Chat window when one is open. If the Session has no separate window at the time of the click, Desktop must open its Chat in the main window. Task system notifications must focus the main window and open the matching Task Detail. On Windows and Linux, system notifications must open their destination in the main window.
- On macOS, a system notification for an ordinary Session Question or Approval must select the addressed pending item in its Chat. If that item has resolved, the picker must retain its current selection among the remaining items or show an empty picker. Notification activation must preserve drafts for pending items and must not submit an answer. A macOS system notification that opens a Session without a prompt focus must show its latest Chat content.
- Outside the macOS system notification rule for ordinary Sessions, Question notifications must select the first unresolved Question in their batch. Approval and error-interruption notifications must select their matching item.
- Notification batches are server-authoritative. Resolved notifications dismiss matching persistent in-app notifications. Notification delivery never changes Workflow state. Development failures fail immediately with diagnostics, while production proceeds without delivery.
- Desktop must use the [Session Question batch](core-runtime-tools.md#questions-and-approvals) for both in-app and system notifications. For a batch with several Questions, Desktop must show the Question count in the description, not the title.
- On Linux, Desktop requests dismissal of a matching system notification through the operating system. Delivery of newer alerts continues if dismissal fails.
- Notification messages are optional structured context. Desktop owns and localizes fallback copy when a message is absent. The server never supplies fallback UI copy.
- Desktop must receive global Session turn-end attention through the [Runtime Steering And Model Loop](runtime-steering-loop.md#turn-end-attention) contract, including for Sessions without an open Chat.
- Desktop must deliver turn-end notifications according to the Notifications setting.
- Selecting a turn-end notification must open its Session through ordinary Desktop Session navigation.
- Turn-end system notifications must identify Kent as the app, use `Session ended: <name>` as the title, and show a plain-text preview of the turn-ending assistant final message as the body. Desktop must localize the copy and ellipsize the title and preview independently to at most 80 Unicode code points each.
- Desktop must not run TUI client lifecycle hooks.

## Logs

- The Desktop log must use the fixed path `~/.kent/gui/desktop.log`, independent of KENT_PERSISTENCE_ROOT, and be limited to 10 MB.
- By default, logs redact authentication headers, tokens, environment values, and request bodies.
