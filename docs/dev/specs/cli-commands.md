## General Contracts

- Human-readable list output collapses filesystem-path columns using the shared path collapser. Single-item output, suggested executable commands, errors, diagnostics, and JSON output use canonical or explicitly supplied paths.

- The CLI provides complete control of Kent's supported command surfaces for operators and agents.
- CLI command grouping is not a compatibility contract. Documented behavior, accepted data, and machine-readable output are compatibility contracts.
- CLI output includes stable identifiers needed by later commands.
- Long flags are rendered with double dashes in help, examples, and Kent-authored diagnostics. The parser also accepts single-dash long flags. Standard-library parser failures use their native formatting.
- Workflow and Task commands report remote-close failures to stderr after command work finishes. A close failure must not change a successful exit code. An operation failure has a nonzero exit code.
- JSON mode for every TUI command prints exactly one final JSON object to stdout and uses quiet progress behavior.

## Shared resources

- `kent resource` must follow the [Shared Resource Lease contract](shared-resource-leases.md#cli-and-scripted-use) for claims, inspection, release and cancellation.

## Project And Workspace Commands

### Project selection

- Every CLI Project selector accepts a Project Key or a canonical Project UUID. Project Keys are the preferred identifiers in CLI output, help, examples, and instructions for agents. JSON output uses canonical UUIDs for Project ID fields.
- `kent project list` must show one server-paginated list of Project names, Project Keys, and primary Workspace paths. Projects are ordered by latest visible Session activity, using Project update time when no visible Session exists, then by ascending Project ID for ties.
- `--offset` defaults to zero and accepts values through 2,147,483,647. `--limit` defaults to 20 and accepts values from 1 through 100. The command must validate both flags and print standard next-offset guidance to stderr when another page exists.
- `kent project list --json` must return the page as a JSON array with full Project IDs, Project Keys, names, and canonical paths.
- When a command needs one Project and its Workspace is attached to multiple Projects, the error must direct the operator to `kent project list` and explain how to select one in that command. It must omit candidate Projects.
- `kent project [path]` prints the selected Project Key. `kent project --project <project> [path]` must select the attachment to that Project.

### Existing Task selection

- CLI commands must use the [bare Task UUID](workflow-orchestration.md#project-keys-and-task-ids) wherever they accept or return a full Task ID, including in `--json` output.
- Every CLI command that selects an existing Task must accept a full Task ID or a Task Short ID from any directory. The current Workspace must not determine which Task the command selects.
- The CLI must match the complete Task Short ID across all Projects without regard to letter case. It must leave stored and displayed IDs unchanged.
- If no Task matches, the command must report that the Task was not found.
- If exactly one Task matches, the command must select it without resolving `--project`, even if the supplied Project is different, unknown or ambiguous.
- If several Tasks match a Short ID, the command must use an explicit `--project` to select one of them. If the selector is absent or does not identify exactly one matching Task, the command must fail without acting on any Task. The operator can use a full Task ID instead.
- `kent task show` must show the Task’s Project without a notice about the current directory’s Project.

### Project Workspaces

- `kent project workspaces` must list one bounded page of the selected Project's attached Workspaces in the catalog order defined in [Projects And Workspaces](project-workspaces.md#api).
- Explicit `--project` must accept a Project Key, a canonical Project ID, or an attached Workspace path. It must override the issuing agent Session's Project. Without explicit `--project`, the command must derive its Project from the issuing agent Session. Without either, it must require `--project` rather than infer a Project from the current directory.
- Invalid explicit Project or Session selection must fail without selecting a different Project. Project or catalog read failures must fail visibly with a nonzero exit status.
- `--offset` must default to zero. `--limit` must default to 20 and accept at most 100 rows. The command must validate pagination and provide standard next-offset guidance when another page exists.
- Plain output must show a bullet list of paths without Workspace names, default markers, or blank-line separators. An empty page must show no Workspace bullets.
- Plain paths under home must use `~` shortening rather than current-directory-relative shortening. Paths outside home must be absolute.
- `--json` must include the catalog response facts, including canonical paths, Workspace IDs, default flags, and paging metadata, without path shortening.
- The command must list stored attachments even when their filesystem paths are missing or unavailable.

### Project deletion

- `kent project delete <project>` selects a Project by its Project Key or canonical ID.
- Project deletion never deletes or moves workspace files.
- The server owns Project deletion and its blockers. The CLI never deletes Project data or workspace files directly.
- Project deletion is non-interactive and requires `--confirm` before requesting deletion.
- Before confirmation, the CLI checks whether the Project contains any Task whose state is not terminal, including a Backlog Task.
- If unfinished work exists in a Kent agent shell, the command is human-only and reports exactly `Project deletion is human-only because project <project-key> contains unfinished work.`
- Task state may change before deletion is processed. The server's deletion blockers are authoritative.
- If confirmation is absent after the conditional human-only check permits the caller, the command makes no deletion request and reports exactly `Project deletion was not confirmed. Rerun with --confirm to delete project <project-key>.`
- Successful plain output is exactly `Deleted project <project-key>. Workspace files were not deleted.`
- Blocked plain output reports every blocker in server order with its code, client-derived message, and positive count when present. The CLI adds no blocker guidance.
- A successful deletion exits with status 0.
- Missing confirmation, conditional human-only denial, blocked deletion, Project lookup failure, and other operational failures exit with status 1.
- Usage errors exit with status 2.
- `--json` emits exactly one JSON object on stdout for every operational outcome after valid argument parsing.
- Successful JSON uses `status: "ok"` and includes the canonical Project ID as `result.project_id`.
- Failed JSON uses `status: "error"` and includes an `error` object with `code` and `message`.
- Every failed JSON result after valid argument parsing includes `error.project_id` with the canonical requested Project ID when known and `null` otherwise.
- A blocked JSON result includes every server blocker in server order at `error.blockers`.
- Each JSON blocker uses the server's `code`, derives `message` from the typed blocker facts, and includes `count` only when the count is positive.
- Non-blocked JSON errors omit `blockers`.
- Stable Project deletion error codes are `confirmation_required`, `human_only_unfinished_work`, `project_not_found`, `project_delete_blocked`, and `request_failed`.

### Workspace detach

- `kent detach` is the canonical detach command.
- `kent project detach` is an equivalent alias exposed in live help but omitted from public documentation.
- Both forms require `--project <project>`.
- Both forms accept either one positional workspace path or `--workspace <workspace-id>`.
- The selectors are mutually exclusive.
- The path defaults to the current directory when neither selector is supplied.
- Before making the API request, the CLI resolves `.` from its loaded current workspace and converts every path selector to an absolute path. The server never interprets a CLI-relative path against its own working directory.
- Paths refer to the Kent server's filesystem.
- Detach applies immediately without a prompt or confirmation flag.
- Successful plain output is the detached workspace ID followed by a newline.
- Blocked plain output reports only the first blocker in Kent's response order, including its code, count when present, and client-derived explanation and next-step guidance.
- Blocked plain output exits with status 1 and changes nothing.
- Plain operational failures write no successful result and exit with status 1.
- Usage errors exit with status 2.
- `--json` emits exactly one JSON object on stdout for every operational outcome after valid argument parsing.
- Successful JSON uses `status: "ok"` and includes `project_id` and `workspace_id` in `result`.
- Failed JSON uses `status: "error"` and includes an `error` object with `code` and `message`.
- A failed JSON result includes `project_id` and `workspace_id` together only after the workspace relationship has resolved.
- A blocked JSON result includes a non-empty `blockers` array containing every bounded blocker.
- Each blocker includes `code` plus client-derived `message` and `guidance`. It includes `count` only when the count is positive.
- A retryable concurrent conflict includes `retryable: true`.
- `result`, `error`, Project/workspace IDs, `blockers`, `count`, and `retryable` are omitted when absent. They are never represented by `null`, `false`, zero, or an empty collection.
- Stable detach error codes are `project_not_found`, `workspace_not_attached`, `workspace_detach_blocked`, `workspace_detach_conflict`, and `request_failed`.
- When Kent cannot recover an inaccessible selected path's identity, `request_failed` directs the operator to retry with `--workspace <workspace-id>`.
- Other `request_failed` outcomes do not include workspace-ID fallback guidance.
- Successful operation exits with status 0. Failed operation exits with status 1.

### Default workspace

- `kent project default` requires `--project <project>`.
- It accepts either one positional workspace path or `--workspace <workspace-id>`.
- The selectors are mutually exclusive.
- The path defaults to the current directory when neither selector is supplied.
- Path selectors use the same pre-request absolute-path resolution as detach.
- The command applies immediately without confirmation.
- Selecting the current default workspace succeeds without changing the Project.
- Successful plain output is exactly `done` followed by a newline.
- Successful JSON uses `status: "ok"` and returns the authoritative updated Project at `result.project`.
- Failed JSON uses the same typed error envelope and exit-status policy as detach.
- Stable default-workspace error codes are `project_not_found`, `workspace_not_attached`, and `request_failed`.
- When the selected replacement is not attached, Kent directs the operator to attach it before retrying default selection.
- When Kent cannot recover an inaccessible selected path's identity, `request_failed` directs the operator to retry with `--workspace <workspace-id>`. Unrelated request failures omit this guidance.

### Detach blocker guidance

- `default_workspace` directs the operator to choose another attached default workspace with `kent project default`, then retry detach. If the replacement is not attached, the operator attaches it with `kent attach` first.
- `active_sessions` directs the operator to stop active runs or rebind Sessions that use the workspace, then retry detach.
- `non_terminal_tasks` directs the operator to move editable Backlog Tasks to another source workspace, or complete, manually move, or delete dependent Tasks, then retry detach.
- `executable_current_nodes` directs the operator to stop execution and move, complete, or delete affected Tasks until no executable Current Node uses the workspace, then retry detach.
- `managed_owned_worktrees` directs the operator to delete dependent worktrees or their owning quiescent Tasks, then retry detach.
- `missing_history_snapshot` directs the operator to re-save an editable Task's source workspace. If the affected Task history cannot be edited, the operator keeps the binding and reports the blocker because detach is unsafe.
- For an unknown blocker code, Kent uses generic client-owned wording and reports available typed details unchanged. It directs the operator to resolve that code and retry, and tells the operator to update the CLI and server together. Kent never invents a command for an unknown blocker.

### Project attachment and Session location

- `kent project [path]` inspects the Project bound to a path.
- `kent attach [path]` attaches a workspace to the Project bound to the current directory.
- `kent attach --project <project> [path]` selects the Project explicitly.
- Each omitted path means the current directory.
- Project, attach, and rebind commands use the configured daemon and never take local ownership of persistence.
- If the target belongs to exactly one Project, `kent rebind <session-id> <path>` must select that Project, including when it differs from the Session's source Project.
- If the target belongs to both the source and other Projects, path-only rebind must select the source binding.
- If the target belongs to several Projects but not the source Project, path-only rebind must fail without mutation, identify the source Session and Project, and give complete commands to attach the target to the source Project and retry.
- `kent rebind --project <project> <session-id> <path>` must select the explicit Project. It may attach an unbound target path to the explicit Project, but rejects a path already attached only to other Projects.
- Failed rebinds never change bindings or Session attachment.
- Immediate rebind errors and deferred failure notifications must explain known failure reasons in plaintext. For ambiguous or conflicting Project selection, they must direct the operator to `kent project list` and show how to retry with `--project` and the original Session and path. They must omit candidate Projects.
- Rebind error codes must be available to machine consumers. Plaintext explanations need not be translatable, and their exact wording is not a fixed contract.
- Sessions attached to Workflow Nodes cannot move across Projects.
- For a live Session, `kent rebind` must return a scheduled acknowledgement for every caller. The move must follow the execution-target transition rules in Core Runtime Tools, preserving the running agent and queued input.
- For a Dormant Session, `kent rebind` must complete synchronously and reject running Session-owned background commands. Its completed output must identify the Workspace and any new attachment.
- A cross-Project move either changes both Session location and artifact location or leaves both unchanged.

## Session Archive And Deletion

- `kent session archive <session-id> --output <path>` creates an external analysis artifact and then removes the Session from Kent.
- `kent session delete <session-id>` removes the Session without creating an artifact.
- Archive output is an absolute path on the server filesystem and must end in `.tar.zst`.
- Archive creates missing output parent directories and fails without changing an existing destination.
- The tar+Zstandard archive has one top-level directory named with the Session ID. Each Session entry uses its relative path. Nested symbolic links must be archived as symbolic links.
- An archive output path inside the source Session directory is supported.
- The in-Session `.tar.zst` artifact survives Session removal at the requested path.
- Archive removes the Session only after the artifact is complete. A failure before that leaves the Session available.
- If the artifact is complete but Session removal fails, the valid artifact and Session both exist and the diagnostic directs the operator to `kent session delete <session-id>`.
- If the Session is removed but artifact cleanup fails, the Session is absent and the diagnostic names the path to remove manually.
- Archive must not overwrite or rename a published artifact on retry.
- Archive requires no confirmation flag.
- Delete is non-interactive and requires a hidden `--confirm` flag.
- Public documentation, command help, and the documentation site omit delete's `--confirm` flag.
- Without confirmation, delete makes no server request and reports exactly `Session deletion was not confirmed. Rerun with --confirm to delete session <session-id>.`
- The missing-confirmation diagnostic is the only product surface that reveals delete's `--confirm` flag.
- Archive and delete reject a Session in use by live execution, unfinished Workflow work, or a pending Approval.
- A Session associated only with a terminal Task is eligible.
- When invoked by an agent, archive and delete cannot target the invoking agent's own Session.
- Self-targeting reports exactly `You're trying to delete your own session, which is effectively a suicide. Don't do it, you still have things worth living for! Seek help immediately via ask_question, or exclude your session if this is accidental`.
- An otherwise-idle Session is eligible when it is open in a client.
- Delete and archive never remove unknown files or directories from a Session directory.
- Kent removes the Session directory only when it is empty. A non-empty directory survives removal without making the removed Session visible or resumable.
- A missing Session fails with a readable message.
- An accepted archive has an overall five-minute timeout under the Kent server lifetime.
- Caller cancellation or disconnection stops only that caller's waiting and delivery and must not change the archive timeout.
- Kent cancels an archive that exceeds its timeout, logs the failure, and fails fast in debug mode.
- Detached archive work has no durable job status, reconnectable outcome, retry, or restart recovery.
- Caller cancellation or disconnection after delete acceptance stops only that caller's waiting and delivery. The accepted delete runs until completion or server shutdown.
- Successful plain output is exactly `done`.
- Plain archive and delete emit no progress output.
- Both commands accept `--json`.
- Successful JSON uses `status: "ok"` and includes `session_id`. Archive success also includes `output_path`.
- Failed JSON uses `status: "error"` and includes `code` and `message`. It includes the full UUID in `session_id` when known and omits that field when a numeric selector could not be resolved.
- Stable failure codes are `confirmation_required`, `session_not_found`, `session_in_use`, `self_session_forbidden`, `invalid_output_path`, `output_exists`, and `request_failed`.
- `confirmation_required` is a CLI-local outcome decided before any remote connection or request. The server must decide `self_session_forbidden` after resolving the selector and before Session removal.
- Uncommon server, filesystem, cleanup, transport, and response failures use `request_failed` and report the returned error message unchanged.
- JSON mode emits exactly one final object to stdout with no progress output while the command runs.
- Successful operations exit 0, operational failures exit 1, and usage failures exit 2.

## Session Identity And Log Path

### Session selectors and presentation

- Kent must assign each new Session a Session Short ID from one increasing sequence across Projects within its persistence root.
- Assigned Session Short IDs must be unchanged across restarts. Kent must never reassign them after Session deletion.
- Kent must leave existing Sessions without a Session Short ID unnumbered, including when they are resumed or displayed.
- Every CLI command that accepts a Session selector must accept its full UUID, assigned Session Short ID, or [Session link](desktop-chat.md#session-links). A Session link must behave the same as its UUID, including when passed to `kent --session`.
- Numeric selectors must represent positive decimal numbers. Leading zeros must be accepted and normalized to the unpadded number. Signs, zero, negative numbers, whitespace, and out-of-range values must be rejected.
- Ordinary CLI output must use the assigned Session Short ID wherever Kent presents a Session selector. For an unnumbered Session, it must use the full UUID. The diagnostic `kent session-id` output must also include the full UUID.
- Technical JSON output must use full UUID Session identities.
- JSON errors for unresolved numeric selectors must omit unavailable UUID identity fields.
- Historical references to deleted Sessions must display and copy their recorded UUID. Kent must not store a separate Short ID mapping for deleted Sessions.
- Using a Session Short ID must not change Session UUID identity, Session artifact paths, deep links, returned server-client Session identities, or caller Session identity.
- Clients must submit Session selectors directly to the server without a separate identity lookup. The server must resolve a selector before target authorization, self-target checks, or execution.
- Session selector lookup must use indexed resolution rather than a Session collection or database walk.
- Missing selectors must use the selected command's missing-Session behavior. Lookup failures must produce an error rather than guess another Session identity.
- Selecting a Session by its Short ID must apply the same self-target checks and other operation behavior as selecting it by UUID.

### Invoking Session identity

- `kent session-id` must report the invoking Session's assigned Short ID when present, full UUID, and actual absolute server-side Session log path.
- Human output must label the Short ID, UUID, and log path so the values can be distinguished. For an unnumbered Session, it must indicate that no Short ID is assigned.
- The command must be available only in the harness and fail when the invoking Session ID is unavailable.
- The command must resolve the path through the server's authoritative Session location.
- A server or path-resolution failure must produce an error and unsuccessful exit status rather than a successful ID-only result or a fabricated path.

## Session History Commands

- `kent session log` must retrieve conversation content from one Session. `kent session search <query>` must search conversation content from one Session.
- Both commands must accept `--session <session-id>` and otherwise use the invoking agent's Session. They must permit reading the invoking agent's own Session and fail when no Session can be selected.
- Both commands must accept `--user`, `--assistant`, and `--tools`. With no role flags, they must select user and assistant content only. Explicit role flags must select their union.
- Tool history must expose recorded tool calls and their recorded results, including available arguments and failure outcomes. Reading history must not rerun tools or expand it into separate raw process logs.
- Both commands must accept `--offset` as a stable position in persisted Session history. A position must refer to stored data rather than a line number in rendered output.
- Both commands must accept `--max-handoffs` to limit the history windows traversed from the selected starting position. The count must include the window containing that position and reject values below 1. At the newest history position, the current unfinished window counts as one.
- `kent session log` must default to the current window and one previous window, equivalent to `--max-handoffs 2` when no offset is selected.
- `kent session search` must default to the entire selected Session. An omitted history-scope limit must not be encoded as a numeric sentinel.
- Search results must include the server-side Session log path, a stable position that `kent session log` can consume, and the matching content or snippet. Search must support requested surrounding context and the same type filters as retrieval.
- Authenticated local and remote CLI clients must receive the actual server-side log path for direct inspection.
- Search must use case-sensitive literal matching by default and support `--ignore-case`.
- Both commands must stream their output without command-level match-count, per-item output, or total-output caps. Command-output postprocessing owns truncation when an agent invokes the CLI through a shell tool.
- Both commands must report progress during long reads and support cancellation. A later read failure must not remove already-emitted output.
- The server must own Session history reads. A remote CLI must be able to retrieve a returned position through `kent session log` without opening the server's filesystem path locally.
- Session history commands must not introduce a search index or a second authoritative history store.

## Question Commands

- `kent question` shows the first pending ordinary Question or live internal access request. `kent questions` is an alias.
- The Question CLI requires exactly one of `--session <session-id>` or `--task <task-id-or-short-id>`.
- `kent question answer` accepts `--persistence-root <root>` to select the Kent config and data directory used for its connection.
- `--task` must follow [existing Task selection](#existing-task-selection).
- When invoked by an agent, a Session selector cannot target the invoking agent's own Session.
- A Task selector uses the live Workflow Question authority. If pending ordinary Questions or access requests belong to exactly one Session, the command selects that Session.
- If pending Task Questions belong to several Sessions, the command exits with failure, answers nothing, and lists each candidate Session name and ID.
- When invoked by an agent, a Task selector that selects the invoking agent's own Session is rejected.
- The show command writes the Question or access-request text.
- For a consolidated outside-workspace access request, show and follow-up output list each distinct path string supplied by the model once, in first-attempt order, before the access options. A repeated identical supplied path appears once. Different aliases are separate items even when they resolve to one target. Each item shows the model-provided path and, when different, the real resolved path.
- A consolidated outside-workspace access request begins with `Agent wants to access a batch of files, but <count> are outside workspace dir:`, renders each path item as a bullet, and ends with `Allow this access?`.
- When ordinary suggestions or access options exist, the show command writes `Suggestions:` and a one-based numbered list.
- An ordinary recommended suggestion ends with ` (recommended)`.
- The server must supply typed Approval decisions in authoritative option order. The terminal must resolve their display labels locally.
- The show command writes `No questions pending` and succeeds when no ordinary Question or access request is pending.
- `kent question answer` requires `--option <one-based-number>`, non-blank `--commentary <text>`, or both.
- Without `--question-id`, `kent question answer` must select the first pending prompt in the selected Session.
- The `--question-id <id>` flag must be used with `--session <session-id>` and must select that exact pending ordinary Question or access request. It must accept the `question_id` from observation JSON together with that outcome's `answer_target.session_id`.
- When no pending prompt matches `--question-id`, the command must exit with status 1 and submit no answer.
- When an agent invokes the answer command, it must send the invoking agent's Session identity separately from the selected target Session. Server validation and the direct-parent Question-answer restriction are defined in [Questions And Approvals](core-runtime-tools.md#questions-and-approvals).
- An ordinary Question supports numbered options and freeform answers.
- A live internal access request requires `--option`. Kent maps that option through the authoritative ordered option object and submits the typed decision with optional `--commentary` through the shared server-owned Approval action.
- Commentary alone never implies an access decision.
- `kent question answer` writes `No pending questions at the moment for that session` and exits with status 1 when no ordinary Question or access request is pending.
- After Kent accepts an answer, the command reads the selected Session's authoritative pending Questions and access requests again.
- When another prompt is pending in that Session, the command writes `Next question: <question text>` followed by suggestions or access options.
- Otherwise it writes `Done, session resumed`.
- `kent questions list [--session <session-id>] [--max-handoffs <count>] [--json]` lists successfully answered ordinary Questions from one Session.
- `kent question list`, `kent question history`, `kent questions history`, and `kent run questions <session-id>` are equivalent hidden aliases.
- The Run alias accepts `--max-handoffs` and `--json` before its positional Session ID.
- An explicit Session selector takes precedence over the invoking agent's Session ID. When neither is available, the command fails because a Session ID is required.
- The command may target the invoking agent's own Session.
- Question history accepts no Task selector. Help directs operators to use `kent task sessions` to choose a Session when starting from a Task.
- Question history excludes unanswered, canceled, interrupted, declined, malformed, and unpairable Questions. It excludes internal Approvals and access requests.
- Question history reads newest to oldest and emits every eligible Question in the selected history windows.
- `--max-handoffs` defaults to 25 and rejects values below 1. The count includes the current unfinished window, so `--max-handoffs 1` reads only that window.
- Every history replacement starts an older window, regardless of replacement mode.
- The command has no Question-count limit.
- Human output streams each Question as it is read. Exactly one blank line separates output blocks.
- Each v2 human Question block contains the normalized presented Question body, `Answer: <answer>`, optional `Commentary: <commentary>`, and `At: YYYY-MM-DD HH:MM:SS` in the machine's local time.
- For an agent answer, the human Question block must include `Answered by agent <session-id>` after Answer and before optional Commentary. Human answers and older answers without recorded agent identity must omit this line.
- A selected-option Answer starts with its one-based option number and the full normalized presented Suggestion text. Optional Commentary contains only the separately authored freeform commentary.
- A freeform-only response appears as Answer without an option number or Commentary line.
- Presented multiline Question, Answer, and Commentary text is verbatim. Question normalization may remove leading and trailing whitespace from Question bodies and Suggestions. Labels do not indent or escape continuation lines.
- `At` is the time the answer became committed.
- For an event-log v1 Session, human output uses the normalized presented Question body and the persisted flattened completion output verbatim as Answer. It omits Commentary and `At`.
- Human mode immediately emits `[Session history is large, this command may take a while to finish]` before scanning when the Session event log is at least 1 GiB.
- When the selected handoff count omits older history, human mode emits `[Older Question history omitted; increase --max-handoffs to include more]` after the streamed Questions.
- No answered Questions is a successful human result containing `No answered questions found`.
- On a read or decode failure, human mode keeps already emitted Questions, reports the error on standard error, and exits with failure.
- On interruption, human mode keeps already emitted Questions, writes `Interrupted` to standard error, and exits with status 130.
- JSON output is one object containing `history_omitted` and `questions`. It omits human performance warnings.
- Each JSON Question contains `question`, `answer`, `selected_option_number`, `commentary`, and `at`. A present `at` is the answer commit time in the standard JSON representation of an RFC 3339 UTC timestamp, including fractional seconds when present.
- Each JSON Question must also contain `answered_by_session_id`. It must contain the full answering agent Session ID for an agent answer and `null` for a human answer or an older answer without recorded agent identity.
- A freeform-only JSON Question has `null` selected-option number and Commentary. An option answer without Commentary has `null` Commentary.
- An event-log v1 JSON Question uses the persisted flattened completion output verbatim as `answer` and has `null` selected-option number, Commentary, and `at`.
- No answered Questions is a successful JSON result with an empty `questions` array.
- JSON output streams in bounded memory without a temporary spool. It opens the result object and `questions` array before reading all Questions, appends `history_omitted` when the server reports completion, and closes the object only on successful transport completion.
- A read, decode, or transport failure may leave a partial invalid JSON document on standard output. The command reports the error on standard error and exits with failure.
- JSON interruption may leave a partial invalid JSON document, writes `Interrupted` to standard error, and exits with status 130.
- Question-history help warns that JSON output can be slow.
- An unknown Session fails with the ordinary Session-not-found error.
- An existing Session with a valid empty event log succeeds with no answered Questions.
- A missing or unreadable event log is an operational failure.

## Goal And Service Commands

- Models may use normal shell commands `kent goal show`, `kent goal complete`, and first-time `kent goal set <objective>` for the current Session, but other Goal commands detect invocation by the agent and refuse it.
- Agent `goal set` is allowed only when no active or paused Goal exists. Completed Goals do not block the next agent-set Goal.
- Successful Goal mutation commands must print the committed result and return independently of model-visible reminder delivery, following [Core Runtime And Tools](core-runtime-tools.md#goals).
- `kent goal set` prints the committed Goal result to standard output before one warning to standard error when the successful Set result carries a diagnostic, and exits 0.
- Goal commands must share one 15-second budget across connection, inspection, and mutation. A timeout must advise the caller to inspect the Goal before retrying because server-owned work may complete after timeout. It must not expose an internal deadline error.
- Goal completion requires explicit CLI state mutation. Natural-language inference cannot complete a Goal.
- After successful Goal completion, the CLI must print `Goal marked as completed, changes will come into effect in a few seconds. After that you may end your turn normally.`
- Goal CLI never mutates Session storage directly. It submits Goal commands to the server.
- Any `kent service` command that affects server state detects invocation by Kent itself and refuses to run because it is human-only.
- On macOS, `kent service install` must capture the user's login-shell `PATH` in the LaunchAgent's `EnvironmentVariables.PATH` when installing or replacing the service. It must preserve executable lookup order for the server and its subprocesses without copying unrelated shell variables. Reinstalling the service must refresh that path under the [service replacement rules](release-distribution.md).

## Headless Run And Shared Control

- `kent run "prompt"` is the headless and subagent interface.
- Run connects to an existing configured or discovered server and never starts one.
- If no server is reachable, Run fails with guidance to use `kent serve` or `kent service install`.
- `kent run --agent <role> "prompt"` selects a configured role.
- `--fast` selects the built-in fast role and cannot be combined with `--agent`.
- On first-party OpenAI connections, the built-in fast role must default to GPT-6 Luna when model overrides are allowed.
- Named roles are file-only `[subagents.<role>]` settings and inherit main settings unless overridden.
- Headless execution runs one prompt with ordinary Session persistence and no inline answering.
- Headless Run must allow ordinary Questions and access Approvals through the shared pending-Question experience defined in [Core Tools And Runtime Integration](core-runtime-tools.md#questions-and-approvals).
- When an ordinary Question or access Approval becomes pending, the launching Run command must exit with code 0. Ending that CLI observation must leave the pending prompt and server-owned execution available for the existing answer and continuation behavior.
- Headless Run must present a pending Question or access Approval through the same Question presentation and directly targeted answer template as unfiltered Run watch, including in quiet mode.
- Run JSON output must distinguish a pending Question or access Approval from a Final answer and include the structured pending prompt and its Session answer target.
- For an existing Session selected with `--continue` or `--session`, Run must steer already-active execution and wait for that execution's ordinary outcome. An idle Session must use ordinary continuation behavior.
- When Run starts an idle Session, the Agent may act on late background shell notices before receiving the Run prompt. If that work is active when Run submits the prompt, Run must steer it as usual.
- A saved Goal must not block headless continuation. Run observes work that continues an Active Goal after the submitted prompt as part of the same run, under the ordinary Goal rules.
- The server must coordinate active steering and idle continuation without returning a busy or retry error for a start/finish race. Steering acceptance and selection of the execution to observe must happen together. Run must observe the execution that accepted its message.
- Active-target continuation must use ordinary Run progress, Final and pending-Question output, exit codes, completion timeout, and client-disconnection behavior. It must not introduce automatic replay after acceptance, crash recovery, or guaranteed message completion after Stop or failure.
- When Run joins an already-active execution to steer it, it must include `Note: session was already running, your message was steered instead` as a warning. If Run started the execution and the Agent acted on late shell notices first, this warning is optional.
- For active-target continuation, Run must ignore explicit Agent, fast-role, model, tools, theme, and model-timeout options without changing those settings. When any such options are ignored, Run must include `Some arguments were ignored as the running session already had those settings set. Changing them would invalidate caches` as a warning and name the ignored flags in the warning prose. Run must not describe a saved setting as ignored.
- When the message is accepted, Run must emit these warnings to stderr in text mode, including quiet mode, before waiting for the execution's outcome. It must not emit them again at completion. JSON output must include them in its final warnings collection without extra plain-text output.
- For an existing Session selected with `--continue` or `--session`, Run must treat `--thinking-level` as a persistent Session Thinking selection. The server must resolve the permitted Agent and model, validate the requested Thinking, and save it through the ordinary Session settings owner before attempting continuation. For active-target continuation, Run must use the current Agent and model and ordinary live settings behavior.
- When `--thinking-level` is supplied for an unlocked idle existing Session, an explicitly selected Agent must supply the defaults, and explicit `--model` and `--thinking-level` values must override those defaults. Existing Agent and model locks are authoritative. Run must validate Thinking against the resulting effective selection.
- When an idle existing Session's cache is locked, Run must ignore an explicit `--agent` selection and include the warning `Warning: your agent selection was ignored to preserve the cache of an existing session. Start a new session or compact to change the agent.` Run must ignore an explicit `--model` selection and include the warning `Warning: your model selection was ignored to preserve the cache of an existing session. Start a new session or compact to change the model.`
- A locked Session must save and apply a supported `--thinking-level` against its locked Agent and model. Run must reject an unavailable Thinking value without changing Session settings or submitting the prompt.
- If the effective selection is invalid, Run must reject it before saving either selection or submitting the prompt. A settings mutation failure must prevent prompt submission.
- Run must distinguish invalid selections from internal failures through a structured selection rejection. Clients must explain how to correct the selection.
- Continuation failure must not undo a successful settings change. Saving settings for a dormant Session must not create a Runtime. Saving settings for a live Session must use the ordinary live settings behavior. The change must not affect other Sessions.
- Run must not apply a saved existing-Session Thinking selection again as a temporary launch override. Omitting `--thinking-level` must use ordinary continuation behavior. This rule must not change New-Session creation behavior.
- Session naming follows [Automatic Session Naming](core-runtime-tools.md#automatic-session-naming).
- Without `--timeout`, Run must add no run-completion deadline.
- When `--timeout` is given, the full run-completion timeout must start after launch preparation and prompt-history saving finish, immediately before prompt submission and result waiting.
- Connection, preparation, prompt-history saving, response cleanup, and teardown must use their existing operation limits independently of `--timeout`.
- Preparation or idle-Run prompt-history saving failure must fail Run rather than report success.
- If active-target continuation's prompt-history save fails after message acceptance, Run must report the failure diagnostically and keep observing the accepted execution's outcome. It must not stop or replay the accepted work.
- Default progress mode is `--progress-mode=stderr`: committed assistant commentary and final text go to stdout. Lifecycle notices go to stderr.
- New Sessions announce the actual configured launch command followed by `run steer <session-id> "prompt"` only after steering is available.
- Resumed Sessions do not announce it.
- Compaction-start and recoverable-failure notices are visible. Routine tool, Reviewer, and completion status is hidden.
- `-q` and `--quiet` select final-result-only `--progress-mode=quiet`.
- A blocked model-originated child launch returns attempted depth and configured limit.
- Model-facing command output for that block says: “You are already a subagent, so you shouldn't spawn more subagents to prevent overloading the machine and infinite recursion. Do not attempt to use subagents anymore and complete the task on your own”.
- JSON output for that block uses `subagent_max_depth_exceeded` with numeric attempted depth and limit.
- `kent run steer <session-id> <message...>` requires a Session ID and rejects attempts by a Session to target itself.
- Run steer must send the message to the active run if it can accept it. Otherwise, if the Session is eligible for ordinary continuation, Run steer must start a new run in that same Session with the message.
- If delivering the message requires resuming an interrupted Workflow Task, human Run steer must use the [Workflow Send/Steer reactivation rules](workflow-orchestration.md#node-completion) for the selected Current Node. Agent-issued Run steer must fail without resuming the Task or accepting the message. Its error must direct the caller to `kent task resume` for that Task.
- For ordinary execution, the server must use the same start/finish-race coordination for Run steer as for `run --continue`. A change in whether the Session is active must not cause a busy or retry error or cause the message to be accepted twice.
- Run steer to a closing or completed Workflow execution must follow the [Workflow input rejection rules](core-runtime-tools.md#core-tools-and-runtime-integration). It must not pass the message to a successor.
- When an active run accepts the message, Run steer must print `sent` to standard output. When Run steer starts a run and that run accepts the message, Run steer must print `Resumed <id> and sent` to standard output and explain on standard error that it started a new run because the Session was idle.
- Run steer must return after acceptance without waiting for a result.
- Run steer help must explain that `run --continue` sends a message and waits for the run's outcome, while `run watch` can observe a run that is still active. Successful Run steer output must not include a monitoring hint.
- Headless Run must not echo received Steering text to stdout or stderr. Suppressing this echo must not change Steering delivery, model replies, or pending Question presentation.
- Agent-issued `kent run`, `kent run --continue`, and `kent run steer` must use the shared attribution, formatting, and prompt-history behavior defined in [Core Tools And Runtime Integration](core-runtime-tools.md#core-tools-and-runtime-integration).
- When invoked by an agent, Run steer must reject malformed invoking-Session identity before submission. An absent or blank invoking-Session identity uses human-steer behavior.
- `kent run stop <session-id>` interrupts an active Session regardless of client origin.
- An exact Agent execution waiting for a Question or access request is active for Run stop even when it has no active model or tool step.
- Run stop requires a Session ID, rejects attempts by a Session to target itself, prints `Stopped` when accepted, and prints `No active execution` as a successful no-op for idle or nonexistent Sessions.
- Run stop returns after direct exact-live cancellation. Cancellation closes pending Question and access-request calls through the ordinary interrupted execution outcome. Pending human Steering for the stopped execution is removed when that execution unwinds. The CLI neither waits for that cleanup nor promises restoration.
- `kent run wait <session-id>` waits for an active Session's final result.
- `kent run wait …` always selects the Run wait command. A headless prompt beginning with `wait` uses `kent run -- wait …`.
- Run wait requires a [Session selector](#session-selectors-and-presentation), rejects attempts by a Session to target itself, and fails without final-answer output if no execution is active.
- Run wait stays blocked while a regular Question or access request is pending.
- Run wait returns only for a Final answer, no-final result, Execution error, or Interrupted outcome.
- An explicit stop is an Interrupted outcome.
- Final text includes the ordinary continue hint.
- Run wait emits no progress.
- `kent run watch <session-id>` observes the selected Session's active execution once.
- Run watch requires a Session ID and rejects attempts by a Session to target itself.
- Run watch returns immediately when its initial pending projection contains a regular Question or access request eligible under the [Observation Prompt Filters](#observation-prompt-filters).
- Run watch returns a Final answer, no-final result, Execution error, or Interrupted outcome captured from the selected active execution.
- Otherwise Run watch waits for an attention or terminal event from that active execution.
- An attention event triggers another pending projection. Run watch returns a Question or access request only when that projection contains an eligible prompt.
- If a prompt is resolved before the event-triggered projection and no other eligible prompt is present, Run watch waits for another eligible prompt or terminal outcome.
- If Run watch starts with no active execution and no pending Question or access request, it fails with the no-active-execution error.
- If Run watch starts with no active execution and only excluded prompts are pending, it must report that only excluded prompts are pending in both output modes and exit 1.
- Run watch must not return a result from an earlier execution or wait for another execution to start.
- Run watch is Session-scoped. It cannot target Script Nodes or follow a Session's Task into Script work.
- Run watch renders a Question through the same live-prompt presentation as `kent question --session`.
- When unfiltered Run watch shows a pending prompt in human output, it must then print a blank line and a directly targeted answer template.
- For headless Run and unfiltered watch, the answer template for a suggested Question uses `Answer with: kent question answer --session <session-id> --option <number> [--commentary "optional freeform answer or additions"]`.
- For headless Run and unfiltered watch, the answer template for a freeform Question uses `Answer with: kent question answer --session <session-id> --commentary "<answer>"`.
- Headless Run and unfiltered watch must use the numbered-option answer template for an access request. When rendering an access request, the terminal must resolve labels locally from the live prompt's ordered typed Approval decisions.
- Unfiltered Task watch must use the same answer templates with its Task or Session target and any required Project selector.
- Run watch renders a Final answer and continuation hint through the same presentation as Run wait.
- Human Run wait and watch use the no-final-result presentation and exit code 1.
- Run watch prints authoritative reason and diagnostic text for Execution error and Interrupted outcomes.
- Human Run watch exits 0 after a Question or Final answer, 1 after an Execution error, and 130 after an Interrupted outcome or explicit stop.
- Run control commands accept only `--persistence-root`, plus `--output-mode=json` and the [possible-cycle override](shared-resource-leases.md#possible-deadlocks) `--force` for wait and watch, and the [Observation Prompt Filters](#observation-prompt-filters) for watch.
- Run control commands reject workspace, model, provider, agent, timeout, tools, and progress flags.
- Headless stdin is not a steering channel.
- `kent worktree list`, `create`, and `delete` must accept `--project <project>` and `--workspace <workspace-id>`.
- `kent worktree delete` must accept `--timeout <duration>` with a default of five minutes. The duration must be positive and must bound the command's connection, Workspace resolution, and deletion request.
- With `--project` and no `--workspace`, Worktree management must use the selected Project's default Workspace independently of the caller's Project and current directory.
- With `--workspace`, Worktree management must select that Workspace within the selected or inferred Project.
- Without `--project`, Worktree management must infer its Project and default target Workspace from the issuing agent Session, otherwise from `--session`, otherwise from the current directory.
- Worktree list, create, and delete must not require a Session.
- Inside agent shells, the issuing Session must be the caller even when `--session` names another Session.
- Every part of a Worktree management action, including discovery, selector and reference resolution, previews, validation, setup, and mutation, must use the same selected Project and Workspace.
- Invalid Project or Workspace selection must fail without falling back to the caller's Project or changing Session targets, Worktree information, Git state, or branches.
- Managing another Project's Worktrees must not rebind the issuing Session, change its Working Directory, or produce a Session-moved interruption.
- Worktree management must follow the deletion protection, blockers, and dependent-Session retargeting defined in [Worktree Management](tui-transcript.md#worktree-management).
- With `--project` or `--workspace`, Worktree lists must be markerless.
- Without explicit Project or Workspace selection, current Session context or `--session` must add that Session's current-Worktree view.
- Without Session context, Worktree lists must be markerless.
- Human-readable Worktree lists must show one selector per line and label the main Workspace, external Worktrees, and missing Worktrees. Regular managed Worktrees must have no type label.
- When showing a Session's current Worktree, the list must mark it with `*`. The command help must explain the marker.
- Worktree management must never infer a Session from Workspace history.
- `kent worktree enter --project <project>` must resolve the destination path within the selected Project. Without `--project`, it must prefer the selected Session's Project when the destination path is attached to it. When the path is attached to multiple other Projects, the command must ask for an explicit `--project`.
- CLI Worktree deletion must leave branches undeleted by default for both humans and agents. `--delete-branch` must attempt safe branch deletion without confirmation. `--delete-branch --force-delete-branch` must authorize deletion even when the branch is unmerged. A failed branch deletion must report the undeleted branch and its diagnostic.
- When active Sessions block Worktree deletion, CLI must tell the caller to ask those Sessions to leave the Worktree or finish their work, then retry. CLI must present the bounded Session details defined in [Worktree Management](tui-transcript.md#worktree-management) as `<name> (<id>)`, using “Sessions” rather than “runs”.
- When live background shells block `kent worktree delete`, the CLI must show each blocking shell's ID and command and tell the caller to wait for the shells to finish or stop them before retrying.
- CLI Worktree creation must stop after setup without entering the created Worktree.
- CLI Worktree creation must require options before its branch/ref and optional destination arguments.
- CLI Worktree creation must reject positional arguments beginning with `-`, including after `--`. Literal destinations with dash-prefixed names must use `./` or an absolute path.
- For a dash-prefixed positional argument, CLI Worktree creation must exit with code 2 before contacting the server and explain on stderr that options belong before the branch/ref and literal paths must use `./` or an absolute path.
- For an unknown option or a missing option value, CLI Worktree creation must exit with code 2 before contacting the server and identify the invalid option or missing value on stderr with usage guidance.
- When Session context exists, successful CLI Worktree creation must print a separate enter action.
- For cross-Workspace creation, the enter action must use the created Worktree's absolute path.
- If Worktree creation specifies a Project, the enter action must select that Project.
- Outside agent shells, the enter action must include `--session`.
- Without Session context, successful human-readable CLI Worktree creation must print the created root without an enter action.
- With Session context, `worktree create --json` must include the Session-location and created-Worktree fields, including during cross-Project creation.
- The creation result's `target` must describe the caller Session's location, not the selected management Project's location.
- Without Session context, `worktree create --json` must omit the Session-location field.
- Outside agent shells, `kent worktree leave` without `--session` must fail with "This command makes no sense outside agent shells. Try supplying --session if you want to move an agent out of its worktree forcibly".
- Outside agent shells, `kent worktree leave --session <id>` must apply the ordinary leave operation to the specified Session without bypassing navigation safety or timing.
- Worktree enter and leave for an Active Session Runtime return the Worktree Operation acknowledgement before an active Agent Step or the transition finishes.
- Human-readable `worktree enter` and `worktree leave` confirm acceptance without printing the Worktree Operation ID.
- Worktree `--json` includes the Worktree Operation ID.
- Worktree JSON responses must use snake_case field names, including `operation_id` for enter and leave acknowledgements.
- Worktree JSON must use lowercase kind values and the explicit topology `variant` discriminator.
- Worktree JSON field structure and absent, null, and default-value behavior must be independent of the server API encoding.

## Task Observation

- `kent task wait <task>` and `kent task watch <task>` must follow [existing Task selection](#existing-task-selection) and observe the selected Task through server-owned event notification.
- Both commands must accept `--force` for the [possible-cycle override](shared-resource-leases.md#possible-deadlocks).
- Task observation never polls read commands or mutates the Task.
- Task wait ignores Questions, access requests, and successful intermediate Node completion.
- Task wait must ignore Workflow Transition Approvals by default. With `--include-approvals`, Task wait must use the same current-projection rule for Workflow Transition Approvals as Task watch.
- Task wait returns for a current-work Interrupted outcome, a current Session or Script Execution error, or Task done.
- Task done is durable. Task wait must return for Task done independently of transient outcomes.
- Task watch subscribes before its first Task projection.
- The initial projection and each matching Task event trigger a new Task projection.
- Task watch returns an eligible Task Question or access request, current-work Interrupted outcome, or current Session or Script Execution error only when that projection contains the outcome.
- A transient Question, access request, Interrupted outcome, or Execution error that disappears before projection is not guaranteed to be returned.
- Task watch returns when a projection reports that the Task is done.
- Task watch must return a Workflow Transition Approval if its initial Task projection or a later Task projection contains the pending Approval. A new watch must not report an Approval that has already been applied.
- With `--ignore-approvals`, Task watch must ignore Workflow Transition Approvals and Session access requests without changing how it handles Questions.
- Task watch ignores successful intermediate Node completion.
- Typed stream, cancellation, and observation failures must be reported as failures.
- Without JSON mode, Task observation uses the human output and exit behavior specified above.
- The human Workflow Transition Approval outcome must show the available source and target Node names and keys and list the Transition output fields and their values. It must omit the Task title, Task Short ID, and example commands.
- Human Workflow Transition Approval output values and completion commentary must be rendered verbatim.
- When completion commentary is present, the human Workflow Transition Approval outcome must list it under Outputs as `commentary`.
- If a pending Approval's choice is unavailable, both output formats must mark it unavailable and show the source Node and saved output values. They must omit missing Transition Keys and targets.
- Task observation must not expose Workflow Transition Approval IDs in either output format.

## Observation Prompt Filters

- `kent task watch` and `kent run watch` must accept `--ignore-questions` to exclude Questions.
- `kent run watch` must accept `--ignore-approvals` to exclude Session access requests. Run callers may use either flag alone or both together.
- The corresponding wait commands must not accept these prompt-filter flags.
- Watch must apply its prompt-filter exclusions independently to each Session prompt before choosing an outcome from the initial or any later projection.
- Watch must preserve the order and output of eligible outcomes except for the human prompt hint below. Excluding a prompt must not prevent watch from returning another eligible outcome.
- If the projection contains only excluded prompts and watch can still observe eligible outcomes, it must continue waiting for them through its existing event notifications.
- Excluding an outcome must not answer or dismiss it.
- When Task watch or Run watch shows an eligible Session prompt in human output after its Session prompt exclusions apply, it must direct the caller to review pending prompts in the Session. Exact answer targeting must use the prompt ID in JSON.

## Observation Command Help

- The wait and watch `--help` pages for each command pair must explain their default return conditions, human and JSON output, and exit behavior. Each page must explain how its command differs from its sibling and refer to the sibling rather than repeat shared guidance.
- Wait help must explain that wait already ignores prompts and show an example of waiting through them.
- Watch help must explain that its filters affect observation only. It must show an example of watching for prompts and point to wait for waiting through them.

## Observation JSON

- `kent run wait --output-mode=json <session-id>`, `kent run watch --output-mode=json <session-id>`, `kent task wait <task> --json`, and `kent task watch <task> --json` use the same observation envelope.
- Run wait JSON omits `continue_id`, rendered continuation commands, and compatibility fields.
- Headless `kent run --output-mode=json` has a separate contract.
- JSON mode is recognizable only when the authoritative flag parser has accepted the command's JSON-enabling flag before a parse failure, or after parsing succeeds with that mode enabled.
- A flag-shaped token consumed as another flag's value cannot enable JSON mode.
- Once JSON mode is recognizable, the command writes exactly one JSON object to stdout and writes no human text to stderr for success, usage failure, target resolution failure, connection or startup failure, observation failure, or observer cancellation.
- A successful observed result contains `status`, `target`, and an always-present non-empty `outcomes` array.
- An observation envelope may contain top-level `warnings` only for a remote-close failure after the command opened a remote.
- Run commands use the parsed requested Session as `target: {"session_id":"…"}` and as a Run Question's `answer_target`. They do not derive either identity from the response's top-level Session field.
- Task commands use the resolved persistent Task as `target: {"task_id":"…"}` and do not derive it from the response or duplicate the Task Short ID.
- A Task Question uses its typed Question Session as `answer_target` because one Task may expose Questions from different Sessions.
- A command that cannot establish a canonical target omits `target`.
- Each outcome is a flat object whose `kind` selects its remaining fields.
- Outcome kinds are `question`, `final_answer`, `execution_error`, `interrupted`, `task_done`, and `workflow_transition_approval`.
- A Question outcome contains `question_id`, `text`, ordered `suggestions`, optional one-based `recommended_option_index`, and `answer_target: {"session_id":"…"}`.
- The `question_id` and `answer_target.session_id` pair must identify the exact pending prompt for `kent question answer`.
- A freeform Question uses an empty `suggestions` array.
- An access-request Question must map the server's ordered typed Approval decisions to locally resolved labels in `suggestions` and omit `recommended_option_index`.
- A Final answer outcome may contain `result`, `session_name`, `warnings`, and `duration_ms`.
- The typed Run no-final-result fact is projected only in JSON as a successful Final answer with omitted `result`. Human output uses the no-final-result presentation and exit code 1.
- Execution error and Interrupted outcomes contain `reason` and optional `diagnostic`.
- A Task Question outcome may contain `node_key`. It must not repeat `answer_target.session_id` as an outcome-level `session_id`.
- Non-Question Task outcomes may contain `node_key`, `session_id`, and `script_path` when those typed facts apply.
- A `task_done` outcome contains only `kind`.
- A `workflow_transition_approval` outcome contains `source_node` and `target_nodes` with each available Node's name and key, and `output_values` keyed by output field name. It must include `transition_key` when the Transition exists.
- When completion commentary is present, a `workflow_transition_approval` outcome must report it as a separate `commentary` field, not inside `output_values`.
- Run observation returns exactly one outcome.
- Task observation reports every returned outcome in server order.
- Any Task Execution error produces `status: "error"` and exit 1.
- Otherwise any Task Interrupted outcome produces `status: "interrupted"` and exit 130.
- Otherwise Task observation produces `status: "success"` and exit 0.
- A Run Question or Final answer produces `status: "success"` and exit 0.
- A Run Execution error produces `status: "error"` and exit 1.
- A Run Interrupted outcome produces `status: "interrupted"` and exit 130.
- An operational failure contains `status: "error"` and top-level `error: {"code":"…","message":"…"}` and omits `outcomes`.
- Stable operational error codes are `usage`, `target_not_found`, `no_active_execution`, `prompts_excluded`, `interrupted`, `timeout`, `unavailable`, `invalid_response`, and `runtime`.
- Run watch uses `prompts_excluded` when there is no active execution and only excluded prompts are pending.
- Numeric server and RPC transport codes are not exposed.
- Usage errors exit 2.
- Other operational errors exit 1.
- Canceling only the observer writes `status: "error"` with top-level `error: {"code":"interrupted","message":"…"}`, omits `outcomes`, and exits 130.
- Observer cancellation must not represent the Session or Task as interrupted or failed.
- For Run wait, a request-canceled result while the observer context is active represents interruption of the target execution. It writes `status: "interrupted"`, the requested Session target, one flat `interrupted` outcome with `reason` and optional `diagnostic`, and exits 130.
- Typed stream or unavailable failures are operational failures even when they also wrap cancellation.
- In JSON mode, the command first determines its primary envelope and exit code, then closes every opened remote exactly once.
- A remote-close failure is appended to that envelope's top-level `warnings` whether the primary result is success, operational failure, timeout, observer cancellation, invalid response, or another observed outcome.
- The cleanup warning must not replace or change the primary `status`, `target`, `outcomes`, `error`, or exit code. JSON mode writes no cleanup text to stderr and emits no second object.

## Workflow And Task Commands

### Workflow selection and discovery

- Workflow selection must follow the [file-path contract](declarative-workflows.md#agent-authoring).
- CLI Workflow Apply must follow the [publication contract](declarative-workflows.md#agent-authoring).
- Workflow authoring must allow operators to omit Node Group names. Optional Group names follow [Workflow rules](workflow-orchestration.md).
- Path-based Workflow commands must use the same path syntax and report their selected file location.
- `kent workflow list` must list only Workflows linked to the resolved Project, using database metadata and remembered source paths without reading Workflow files or scanning directories.
- `--project <project>` must select a Project by Key, canonical UUID, or attached Workspace path. Its default must be the current Workspace's Project, as for `kent task list`.
- If the current Project cannot be resolved, the command must report the failure and require an explicit `--project`.
- Workflow list must be paginated. It must not offer a global listing mode.
- CLI help must explain that Workflow list excludes filesystem files that have not been attached to the Project.
- Workflow list must perform no per-Workflow graph validation.
- Results must be ordered with the Project default first, then by Project-local Task activity, then by Workflow name.
- Human results must use the one-line format and append default/link status plus Execution Target Policy.
- JSON must include the resolved Project ID once and add only the default-link fact to each Workflow record.
- `kent workflow inspect <path>` must inspect only that file. Path inspection must never substitute applied content.
- `kent workflow inspect <uuid>` must inspect only the internal applied definition for that Workflow UUID.
- CLI help must explain the distinct meanings of path and UUID inspection.
- Workflow inspection with `--summary` must return a plaintext summary of Workflow name, file location, description, revision, and Execution Target Policy.
- Full inspection must use plaintext and identify the authored graph and Protected Parameter purposes. Inspection must offer no JSON or YAML output.
- Summary inspection accepts no Project context. Full inspection includes the Workflow graph.
- `kent task show` accepts no Workflow selector and must report the selected Task's Workflow file location.
- Task creation without an explicit Workflow uses the Project default.
- If no default exists and exactly one Workflow is linked, Task creation uses that Workflow.
- Task creation with no linked Workflows explains that a Workflow must be created or linked before retrying.
- Task creation with several linked Workflows and no default omits the candidate enumeration.
- It must direct the operator to paginated Project Workflow discovery, an explicit `--workflow <path>` retry, or default selection.

### GitHub issue import

- `kent task import <URL>...` must recognize GitHub issue URLs and use the same import behavior as `kent task import gh`.
- `kent task import gh` must accept issue URLs, issue numbers, comma-separated references, inclusive number ranges (`1119-1142` or `1119..1142`), and several references per invocation.
- Import must accept explicit Project, Workflow, source Workspace, and `--repo owner/repo` selection without hardcoded repository-to-Project mappings.
- Source repository selection must prefer the supplied issue URL or explicit repository, then the current directory's GitHub remote, then the linked Project's Main Workspace GitHub remote. An explicit URL must identify its own source repository. A conflicting explicit repository must be rejected.
- Destination Project selection must use explicit `--project` or the current directory's Workspace links. When that Workspace belongs to several Projects, import must require explicit Project selection. Import must not infer another destination Project by searching other Workspaces' Git remotes.
- `--project <project>` must accept a Project Key, a canonical Project ID, or a Workspace path. A matching Key takes precedence over a bare path with the same name. When no Key matches and the bare path exists, import resolves it through its enclosing Workspace, just as it does for an explicit path such as `./tools`.
- When several distinct GitHub repositories are possible, import must require `--repo` or an issue URL. Repository and Project inference must be server-owned.
- Import must use the existing Task creation rules for destination Project and Workflow selection.
- Import must read GitHub without modifying GitHub issues.
- Import must retry a GitHub request on network errors and HTTP 5xx responses, up to three total attempts per request. It must not retry other HTTP responses.
- GitHub credential selection must prefer CLI environment, server environment, CLI GitHub login, then server GitHub login. Without credentials, import must use anonymous access.
- Environment credentials must support `GH_TOKEN` and `GITHUB_TOKEN`, including the server environment file.
- Kent must not persist supplied credentials or manage a separate GitHub credential store.
- Kent may use `gh` to obtain an existing login token. GitHub API requests must not depend on `gh`.
- Import output must identify the GitHub account used.
- When an invocation uses one GitHub account, human output must identify that account once. Without credentials, human output must omit account attribution.
- Each credential environment must prefer `GH_TOKEN` over `GITHUB_TOKEN`. Invalid selected credentials must fail rather than silently select another account.
- Imported Tasks must keep the original title, Markdown body, source issue URL, and comments. The description must include the issue number and import date.
- The description must separate the import reminder from issue content with a Markdown horizontal separator and a plain paragraph.
- The description footer must identify the GitHub issue creator as `Created by @username`.
- Kent must include the non-maintainer warning unless the issue author is an owner, member, collaborator, or the authenticated GitHub user. Unknown author association must include the warning.
- Imported Markdown must contain the original attachment and image links. Import must not download attachments.
- By default, import must assign matching existing Project Labels without creating missing Labels. `--labels` must allow creation of missing Labels.
- Import must consider ordinary GitHub labels, issue type, and single-select or multi-select issue fields for Label assignment. It must not create Labels from date, number, or free-text fields.
- Priority values Urgent, High, Medium, and Low must map to P0, P1, P2, and P3. Effort values Low, Medium, and High must map to Small, Medium, and Large.
- For categorical fields, existing Label matching must prefer the mapped name, then `Field: Value`, then the bare value, using normal Project Label comparison. Issue types must match by type name. Ordinary labels must match their literal names.
- When creating missing Labels, import must use the mapped name or bare value. It must not create the `Field: Value` form automatically.
- Import must recognize an existing import by its canonical GitHub issue source URL in the destination Project and skip it by default. Changing or removing that source URL must break the association.
- `--force` must create a new Task even when one with the same source URL exists. Import must not replace existing Tasks, comments, or Label assignments.
- Batch import must continue after individual failures and report created, skipped, and failed items. If a failure occurs after Task creation, it must report that Task's identity.
- Import must exit unsuccessfully when any item fails. It must not roll back completed items or automatically retry failed items.
- Import must add comments page by page to the new Task. A later GitHub fetch failure may leave a partial import and must report the affected Task.

### Common pagination

- Task Search pagination is defined by the Task Search section.
- Every other paginated Workflow and Task command uses zero-based `--offset` and `--limit`.
- These commands expose neither page tokens nor page numbers.
- An omitted offset starts at the beginning. A negative offset is invalid.
- Workflow pagination must accept offsets from 0 through 9,007,199,254,740,991 and reject larger values. Workflow continuation offsets must be within this range.
- Task pagination must accept offsets within the [API-defined Task pagination range](server-api-contract.md#task-requests) and reject larger values.
- `--limit` defaults to 100 and accepts 1 through 100.
- Callers may change the limit between requests.
- An offset at or beyond the current end succeeds with the command's empty-result output and no next offset.
- When more results exist, `next_offset` equals the request offset plus the number of results returned.
- Human output writes ``Next offset: `<n>` `` to stderr only when more results exist.
- Machine-readable request contracts use `offset` and `limit`. Responses use optional `next_offset`.
- An absent next offset is omitted or null and is never zero.
- Each request applies its offset to the current results for that request's Project, Workflow, selectors, filters, and sorting.
- Callers repeat those query choices when continuing.
- An offset is independent of previous queries.
- If items are inserted, removed, or reordered between offset requests, later results may repeat or skip items.

### Workflow and Task mutation

- Agents must edit Workflow files directly under the [agent-authoring contract](declarative-workflows.md#agent-authoring).
- `kent workflow delete <workflow>` reports deletion impact and makes no changes unless `--confirm` is present.
- Workflow deletion must follow the [Project-scoped deletion contract](declarative-workflows.md#deletion).
- If impact changes or deletion has blockers, Kent deletes nothing and reports the blockers.
- Human and JSON `kent task show` expose effective Assignee and thinking for Agent Current Nodes and omit them for non-Agent Current Nodes.
- `kent task move <task> <target-node-key>` must resolve the destination in the Task's Workflow unless `--workflow <path>` selects another Workflow linked to the same Project.
- If the selected Workflow has no exact match for the Node key, Kent must leave the Task unchanged and report the rejected key and Workflow. The error must include a ready-to-run `kent workflow inspect <uuid>` command with that Workflow's UUID.
- Until `kent task move` supports `--workflow <path>`, it must also accept a Node UUID for moves within a Workflow or between linked Workflows. Once path selection is available, it must accept only Node keys as destinations.
- Task move help and usage must show Node keys, not Node UUIDs. Only `--json` output may show destination Node UUIDs.
- `kent task move` accepts an optional Transition Key plus structured values keyed by Node Key and output name through inline JSON or a JSON file.
- Task move selects the Transition automatically when exactly one is usable.
- Flat `name=value` Task move input is unavailable because it cannot distinguish same-named outputs from different Nodes.
- Task start, resume, and move may select a concrete target for an unlocked Task even when the Workflow has a fixed policy.
- Task move and resume must also accept a replacement target when the original Execution Target cannot be safely restored, as defined in [Workflow Orchestration](workflow-orchestration.md#execution-targets-and-worktrees).
- Task creation has no target override.
- Execution Target selection uses `--execution-target none|head|default-branch|ref:<revision>`.
- Custom Git revisions require the explicit `ref:` namespace.
- Task start, move, and resume accept `--branch-name <name>` for initial managed-branch selection or an exact assertion against an existing managed Worktree. The flag is rejected when the operation selects no managed Worktree or when Manual Move is a no-op or requires no Execution Target preparation.
- During Execution Target replacement, Task move and resume must accept `--branch-name <name>` for the new branch without renaming the original branch.
- When a locked original Execution Target is reusable, an explicit replacement must be rejected. Supplying only `--branch-name` must not bypass this restriction or rename the existing branch.
- Task start, resume, approve, and move never prompt interactively.
- `kent task approve <task>` must select the Task's sole pending Workflow Transition Approval when no selector is given. It must accept `--transition <transition-key>` and `--from <source-node-key>` separately or together. If the request does not match exactly one pending Approval, the command must fail without approving anything.
- Each `kent task approve` invocation selects against the Task's current pending Approvals. After an uncertain result, the operator must inspect the current Task before deciding whether to invoke approval again.
- Before matching, Kent trims surrounding whitespace from values supplied to `--transition` and `--from`.
- When the server reports that a Task is already resumed, `kent task resume` must report the no-op and exit successfully without retrying or changing work.
- If an interrupted execution is still stopping and prevents Resume, `kent task resume` must wait for it to finish and then re-evaluate which Current Nodes can resume.
- Selection-required output identifies the reason and concrete rerun flags.
- Task start exposes the same typed outcome in JSON.
- `kent task start`, `kent task resume`, and `kent task move` must report success only after the server completes preparation and commits the action's atomic cutover. They must not wait for Agent or Script execution to finish. If a command stops waiting or loses its connection, the server operation must continue. The CLI must not replay it and must direct the operator to inspect authoritative Task state.
- `kent task edit <task>` changes a Task's title, body, source workspace, or pull request URL.
- Task edit requires at least one of `--title`, `--body`, `--body-file`, `--source-workspace`, or `--pr-url`.
- `kent task edit <task> --pr-url <url>` must set or replace the pull request URL. An explicitly empty `--pr-url` value must clear it. Omitting the option must leave it unchanged.
- Human and JSON `kent task show` output must expose the Task's pull request URL when present.
- When `--title` is absent, Task edit must not change the current title.
- Agents can use Task edit.
- `--json` prints the Task edit result.
- `kent task create` and `kent task edit` accept `--source-workspace` as a Workspace ID or path.
- A path is resolved through its Project binding.
- An omitted source workspace leaves it unchanged on edit.
- Task comment management accepts both `kent task comment ...` and `kent task comments ...`.
- Successful `kent task comment add` must print `Created comment <comment-id>`. Successful `kent task comment replace` and `kent task comment delete` must print `done`.

### Task completion

- `shell_command` Workflow completion instructs an agent to run `kent task complete`.
- In an agent Session, Task complete resolves the assigned Task and Current Node from the current Session and requires the matching Exact Execution Scope and Live Execution's Step ID from the Kent execution environment.
- Outside an agent Session, Task complete requires `--force` plus a Session or Task selector. It must not select an idle completion authority.
- Human `kent task complete --force` composes Workflow operations: Interrupt the selected Task's live execution, wait until that Interrupt completes, then invoke the same Manual Move owner with the selected outgoing Transition, commentary, and Parameter values.
- Forced Task complete may begin while the selected Task is executing. It adds no completion-specific gate, fallback, or lifecycle state.
- The plain-text `kent task complete` acknowledgement must display the same named transition whether or not a Workflow Transition Approval is pending, according to the [Node Completion label rules](workflow-orchestration.md#node-completion).
- Task complete accepts dynamic Parameter flags, repeatable `--param name=value`, and `--json` or `--json-file` completion payload input.
- JSON input modes print JSON responses.
- Live agent completion uses the completion acknowledgement. Forced human completion uses the ordinary Manual Move outcome after its Interrupt phase.
- Task complete must not promise immediate Transition execution or another Agent Turn.
- Neither the plain-text acknowledgement nor JSON completion output may expose Approval state or Approval IDs.
- JSON completion output omits the plain-text acknowledgement.

### Labels and Task listing

- Invoking `kent task label delete` is sufficient confirmation. The command must not prompt or require a separate confirmation flag.
- Every Label catalog and assigned-Label projection uses the Project's authoritative Label sequence, including `kent task label list`.
- `kent task label` has no reorder command.
- Project Label catalog and Task-assignment commands live under `kent task label`. There is no top-level Label command.
- Catalog commands create, list, rename, and delete Labels in the selected Project.
- Human catalog output includes readable names and stable UUIDs.
- Label selectors use repeatable `--label <name-or-uuid>`.
- Task-list negative Label conditions use repeatable `--not-label <name-or-uuid>` with the same selector resolution.
- Canonical UUID v4 text selects by identity.
- Every other selector value is trimmed and matched against the complete Project Label name with the Label catalog's case-insensitive Unicode comparison.
- Label selector values are literal and are never comma-split.
- `kent task label add <task>` and `kent task label remove <task>` require one or more Label selectors and apply all resolved membership changes atomically with idempotent add/remove behavior.
- Label names resolve against the Task's actual Project.
- Label assignment commands must follow [existing Task selection](#existing-task-selection).
- Task creation accepts the same repeatable selector and atomically assigns existing Labels.
- Every catalog and assignment command accepts `--json`.
- Catalog JSON returns Label records for create, rename, and list, and the deleted Label ID for delete.
- Assignment JSON returns the Task ID and authoritative resulting Label IDs.
- Human assignment output is a short acknowledgement.
- Human Task show output adds one `Labels:` line only for assigned Labels and quotes every name.
- Task show JSON exposes assignments through one `label_ids` field, with no duplicate named objects.
- Task-list Label filtering uses repeatable literal `--label` selectors for included conditions and repeatable literal `--not-label` selectors for excluded conditions.
- `--label-match any|all` combines every included and excluded condition and defaults to `any`.
- `--unlabeled` selects Tasks with no assignments and is mutually exclusive with both selector flags and an explicitly supplied match mode.
- An explicit match mode without either selector flag is invalid.
- Every selector in one command must resolve before Task creation, assignment, or listing proceeds.
- Selector-resolution failure reports every unresolved selector and never ignores or partially applies the input.
- `kent task list` is Project-scoped and defaults to the Project attached to the current workspace, including when `--workflow` is supplied.
- A Project-only Task list spans every Workflow linked to that Project.
- An explicit Workflow selector narrows the list and must identify an active link in that Project.
- `--status` filters primary typed Task status.
- `--attention` filters typed attention.
- `--column` filters Workflow Node Keys and requires an explicit Workflow.
- Column sorting requires an explicit Workflow.
- Machine-readable Task-list output exposes the complete enriched Task-list result. It includes Workflow display information, assigned Label display information, dependency progress, and pagination information.
- Project-wide machine-readable Task rows include Workflow display information and omit Workflow-relative Current Node information, including when exactly one Workflow matches.
- Workflow-narrowed machine-readable Task rows omit Workflow display information and include all Current Node Keys in board order, including an empty collection.
- Each human Task row starts with `<SHORT_ID>: <TITLE>.` followed by `Status: <status>`.
- A human Task row includes `Labels: <quoted names>` immediately after Status when Labels are assigned, preserving Project Label order.
- A human Task row includes `Workflow: <workflow_name>` only when the filtered query can return Tasks from several Workflows.
- A Workflow-narrowed human Task row includes `Current nodes: <comma-separated node keys>` after the optional Workflow line. An empty collection renders as `Current nodes: (none)`.
- A human Task row includes `Deps: <satisfied>/<total>` after the optional Current Nodes line only when dependency progress has a positive total and at least one dependency is unsatisfied.
- Human Task rows omit dependency progress when it is absent or fully satisfied.
- Human Task rows have no blank separator.
- `kent task list --unblocked` includes Tasks with zero unsatisfied direct Task Dependencies.
- `kent task list --blocked` includes Tasks with one or more unsatisfied direct Task Dependencies.
- The two dependency flags are mutually exclusive.
- Task list filters and sorts before pagination.
- Multiple values for one filter are ORed. Different filter types are ANDed.
- A Task with several Current Nodes exposes all matching column keys in Workflow order.
- Default ordering is `status:asc,updated:desc`.
- Custom `--sort` accepts up to seven ordered `field:direction` selectors for `created`, `updated`, `status`, `column`, `title`, `labels`, and `short_id`.
- Sort selectors can be comma-separated in one flag and may be supplied by repeated flags.

### Task dependencies

- Task dependency commands use canonical group `kent task dep`.
- `kent task deps`, `kent task dependency`, and `kent task dependencies` invoke the same command group but are not shown in help or documentation.
- `kent task dep add --blocker <task> --blocked <task>` adds one directed relationship.
- `kent task dep remove --blocker <task> --blocked <task>` removes one directed relationship.
- `kent task dep list <task>` inspects both direct relationship directions.
- `kent task dep list <task> --direction blocks|blocked-by` inspects one direction.
- Every dependency command must follow [existing Task selection](#existing-task-selection) for each Task selector and accept `--json` for machine-readable output.
- Dependency add and remove resolve both Task selectors before mutation.
- Plain dependency add and remove output is exactly `done`.
- Dependency add JSON returns Blocker Task ID and Short ID, Blocked Task ID and Short ID, and typed outcome `added` or `already_present`.
- Dependency remove JSON returns the same identities and typed outcome `removed` or `already_absent`.
- Dependency mutation JSON uses `outcome`, `blocker_task_id`, `blocker_short_id`, `blocked_task_id`, and `blocked_short_id`.
- Dependency list JSON uses top-level `task_id`, `short_id`, and `directions`.
- Each direction object uses `direction`, `total_count`, and `items`.
- A compact dependency Task item uses `task_id`, `short_id`, `title`, `workflow_id`, and canonical typed `status`.
- A `blocked-by` direction also uses `unsatisfied_count`.
- Each `blocked-by` item also uses typed `satisfaction`.
- Empty directions are omitted. A Task with no relationships returns `directions: []`.
- The cardinality limit makes every returned direction complete.
- Dependency list output has no continuation token and the command accepts no page token.
- Human dependency-list output omits empty directions and uses this shape:

```text
Blocks <count> tasks:
<short-id>: <title> (<status>)
...
Blocked by:
<short-id>: <title> (<status>)
...
```

- Human `kent task show` uses the same dependency sections and shows every relationship permitted by the cardinality limits.
- Human dependency sections order unfinished related Tasks first and then Task Short ID.
- Human `kent task show` omits dependency output when both directions are empty.
- `kent task show --json` never embeds dependency Task items.
- When at least one relationship exists, `kent task show --json` includes only direct Blocker Task count, direct unsatisfied Blocker Task count, and directly blocked Task count.
- The JSON field is `dependencies` with `blocker_count`, `unsatisfied_blocker_count`, and `blocked_task_count`.
- `kent task show --json` omits dependency summary when all three counts are zero.
- `kent task start` and `kent task move` accept `--ignore-dependencies`.
- Without that flag, an otherwise valid Start or executable Manual Move with unsatisfied dependencies returns a typed `dependency_confirmation_required` outcome containing only the unsatisfied count.
- Dependency-confirmation JSON uses `outcome` and `unsatisfied_dependency_count`.
- Human dependency-confirmation output identifies the count, directs the operator to `kent task show <task>`, and gives the `--ignore-dependencies` rerun.
- Human and JSON dependency-confirmation outcomes exit nonzero because the requested action was not applied.
- `--ignore-dependencies` applies only to that command invocation. It must not remove relationships or suppress later Workflow dependency awareness.

## Task Search Command

- `kent task search` covers every Task in one persistence root.
- With no Project filter, search is global.
- Repeated `--project` selectors search the union of those Projects.
- Every Project selector resolves before search begins.
- Selectors accept a Project ID or any registered primary, secondary, or managed-Workspace path.
- Kent deduplicates resolved Project IDs and makes no partial scoped search when any selector is unresolved.
- Task titles and complete bodies are searchable.
- Comments are excluded by default and `--include-comments` adds them.
- Search includes every Task lifecycle status by default.
- Repeatable or comma-separated typed `--status` filters use the same primary Task-status values as Task listing.
- The default positional query is one literal substring.
- Search operators and punctuation have no special meaning in literal mode.
- Literal hits are non-overlapping occurrences ordered from left to right in their source.
- Default literal matching ignores case and removable diacritics according to the FTS5 trigram search contract.
- Default literal matching promises no universal Unicode case folding or universal diacritic equivalence.
- `--case-sensitive` requires exact original case and diacritics.
- Literal mode also searches Task Short IDs as case-insensitive substrings.
- Short ID matching is independent of `--case-sensitive`.
- `--fts5` interprets the positional query as a raw FTS5 expression with public `title`, `body`, and `comment` columns.
- One raw-mode hit represents one matching title, Task-body, or Comment-body source document with one selected snippet, not one phrase occurrence.
- `--case-sensitive` is invalid with `--fts5`.
- Raw FTS5 snippets use empty highlight and omission markers. Clients do not add raw omission markers.
- Raw boolean terms must match within one source document.
- Literal search requires at least one trigram after search normalization. Kent provides no one-character or two-character fallback.
- `--context` defaults to 20 and accepts 1 through 64.
- Literal mode returns that many Unicode grapheme clusters on each side of an occurrence.
- Raw FTS5 mode uses it as the snippet token budget.
- Literal results separate original `before`, `match`, and `after` text and identify truncation on each side.
- Clients add one `…` on each side where text was omitted.
- A normalized literal match includes every complete original grapheme cluster that contributed to the match, including removed combining marks.
- `match` never splits an original grapheme.
- Case-sensitive mode requires exact original code points. NFC and NFD spellings are distinct.
- Each Task with a matching Short ID contributes exactly one Short ID hit.
- If the query occurs more than once in the Short ID, that hit uses the first left-to-right occurrence.
- A Short ID hit contributes to the Task's total hit count and breadth-first pagination.
- A successful Task or Comment creation, edit, or deletion is reflected in search immediately.
- If Kent cannot update search, the source change fails without being applied.
- In literal mode, a complete Short ID match or a query equal to the canonical decimal form of the Task's Project-local sequence ranks before every partial Short ID match.
- Every partial Short ID match ranks before every Task included only by a title, body, or Comment match.
- Among Tasks without a Short ID match, Search ranks each Task by its strongest matching title, body, or Comment under the requested mode.
- In case-sensitive mode, a case-insensitive text candidate without a case-sensitive occurrence cannot cause a Task to be included or ranked.
- Ranking weights title, body, and Comment sources.
- A strong body match can outrank another Task's weaker title match.
- Within one Task, a Short ID hit precedes title occurrences, title occurrences precede body occurrences, and Task title and body results precede Comment results.
- Remaining ties are deterministic.
- Search pagination is breadth-first by per-Task hit ordinal.
- Every matching Task's first hit precedes any Task's second hit, and later pages may repeat a Task with later hits.
- Each hit ordinal is one-based.
- Each page selects hits in breadth-first order and then groups the selected hits by Task.
- Task groups follow the order of their first selected hit.
- Hits inside a group follow their absolute per-Task order.
- Equal-rank Comment hits use newest-first creation time.
- Equal creation times use persistent Comment ID descending as the final Comment tie-breaker.
- `--page-size` defaults to 100 and accepts 1 through 100.
- `--offset` is a zero-based hit offset and defaults to 0.
- A supplied offset must be non-negative.
- When more hits exist, `next_offset` equals the request offset plus the number of returned hits.
- A continuation repeats the same search choices with that offset.
- When more hits exist, the CLI writes ``Next offset: `<n>` `` to standard error after either plain or JSON output.
- Pagination state exists only within each Search request and is not persisted.
- A changed result set can make a later offset repeat or skip hits.
- Plain output renders `SHORT-ID: title`, unlabeled title/body hit lines, a lowercase `comments:` heading only when the page contains Comment hits for that Task, Comment hit lines, and `[N more hits]` when later hits exist.
- When a page contains a Short ID hit, the `SHORT-ID: title` header represents it without a duplicate fragment line.
- Plain output exposes no line numbers, persistent Comment IDs, status, Workflow, score, author, or date.
- Plain literal hits use `…` only on a side with omitted source text.
- Plain output trims fragment edges, folds Unicode whitespace runs to one ASCII space, never terminal-width-truncates, and emits each hit as one physical terminal line.
- Structured output contains the original segments unchanged.
- A valid empty search prints `No matches.` and succeeds.
- JSON output is an object with `mode`, `groups`, and optional `next_offset`.
- `mode` is `literal` or `fts5`.
- Empty results use `groups: []`.
- An absent next offset is omitted.
- Each JSON group has exactly `project_id`, `project_key`, `task_id`, `short_id`, `workflow_id`, `title`, `status`, `total_hit_count`, and `hits`.
- Each JSON `status` has `kind`, `native_state`, optional `node_ids`, and optional `attention_types`.
- Each JSON hit has exactly `ordinal`, `source`, and one mode payload.
- `source` has `kind` and optional `comment_id`.
- `source.kind` is `short_id`, `title`, `body`, or `comment`.
- Comment hits include `comment_id`. Other hits omit it.
- Literal-mode hits have `literal` and omit `fts5`.
- `literal` has `before`, `match`, `after`, `left_truncated`, and `right_truncated`.
- Raw-mode hits have `fts5` and omit `literal`.
- `fts5` has `snippet`.
- JSON output omits ranking scores and flat duplicate hit lists.
- Query validation trims Unicode whitespace from the edges of the one positional argument and limits it to 4096 Unicode code points. Interior query text is unchanged.
- A literal query must contain at least one searchable trigram after search normalization.
- A raw expression follows FTS5 behavior for shorter terms.
- Command-local validation failures use exit code 2.
- These include missing or extra positional queries, malformed or unknown flags, integer conversion failures, invalid `--status`, and normalized-too-short literal queries.
- Request values rejected by the generated API contract, including blank raw expressions, overlong queries, combining `--case-sensitive` with `--fts5`, and out-of-range `--context`, `--page-size`, and `--offset`, use exit code 1.
- An unresolved Project selector, transport failure, schema or index failure, database busy or interruption, and every raw FTS5 evaluation failure use exit code 1.
- SQLite reports malformed raw FTS5 syntax and some FTS schema or configuration failures through the same runtime error class.
- Kent reports every raw FTS5 SQLite evaluation error as one generic operational failure with exit code 1.
- Search uses the authoritative Task status shared with Task lists and Task detail.
- Persisted Task facts and live Task activity are observed independently.
- Task status and status filtering combine independently loaded durable and live facts.
- A Workflow transition or durable Task mutation overlapping the request may produce fields from different completed moments.
- Short ID candidate selection must not scan every persisted Task.
- Task Search must support Short ID matching in a persistence root with up to 1,000,000 Tasks.
- The supported size boundary promises no numeric response time.
- Search must not hold all matching Tasks, sources, or occurrences in memory.
