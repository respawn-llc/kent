These docs are the authoritative, searchable product-decision source for Kent agents. When product behavior and a specification disagree, the specification governs.

Before writing, rewriting, reviewing, or validating a spec, follow the [spec-writing skill](../../../.kent/skills/spec-writing/SKILL.md).

Area specs:

- `developer-tooling.md`: test execution, executable reuse, and full-project test disk-write requirements.
- `speech-input.md`: Desktop speech capture, provider selection, final insertion, and recording recovery.
- `core-runtime-tools.md`: product scope, sessions, authentication, configuration, tools, runtime control, and compaction.
- `shared-resource-leases.md`: server-wide resource claims, ownership, waits, completion, reminders, and Task reacquisition.
- `idle-resume-reminder.md`: idle timing, reminder eligibility, configuration, and conversation placement.
- `provider-connections.md`: named provider access, connection selection, credentials, Session binding, terminal login, and configuration cutover.
- `nano-inference.md`: small-model inference configuration, invocation, concurrency, and feature switches.
- `decision-models.md`: typed decisions, Decision configuration, and Nano fallback.
- `runtime-steering-loop.md`: Active Session Runtime mutation ownership, accepted mutation order, protected Agent Steps, Step Boundaries, and next-Step selection.
- `cli-commands.md`: CLI command behavior, accepted inputs, human output, machine-readable output, and exit codes.
- `project-workspaces.md`: Project-workspace relationships, detach safety, and API selection.
- `tui-transcript.md`: terminal modes, transcript visibility, rendering, input, slash commands, worktrees, notifications.
- `tui-startup.md`: interactive TUI launch, authentication, project binding, session selection, and attach behavior.
- `tui-chat-core.md`: main-input composer — editing model, prompt history, path autocomplete UX, queue/steering pane, interrupts, clipboard paste.
- `tui-status-line.md`: main-surface status bar — space-priority ladder, activity indicator, segments, notice system.
- `tui-slash-overlays.md`: overlay surfaces — shared conventions, `/status`, `/goal`, `/ps`, `/worktree` UX, rollback picker.
- `tui-onboarding.md`: first-time setup wizard, navigation, completion, and cancellation.
- `tui-terminal-environment.md`: resize, too-small guard, theming, color roles, terminal control modes.
- `tui-ask-prompts.md`: agent question/approval prompt UI — lifecycle, prompt kinds, keys.
- `workflow-orchestration.md`: Workflow behavior, Task lifecycle, execution, concurrency, and worktrees.
- `desktop-gui.md`: desktop navigation, projects, workflow boards, task detail, connection loss, and native capabilities.
- `desktop-onboarding.md`: Desktop first-run setup, Provider Connection management, defaults, and replay.
- `mobile.md`: mobile connection setup, adaptive layouts, attention notifications, and crash reporting.
- `workflow-editor.md`: workflow editor, draft editing, library/linking, sidebar, and save/conflict decisions.
- `declarative-workflows.md`: Workflow files, discovery, Project attachment, schema compatibility, editing, and explicit Apply.
- `release-distribution.md`: supported releases, installers, update channels, and compatibility behavior.
- `bug-reporting.md`: the stable Kent bug-report address and its destination.
- `server-api-contract.md`: Protobuf API authority, transport framing, operation identity, validation, errors, and protocol compatibility.
- `terminology.md`: domain terms used consistently across specs, product surfaces, and public contracts.
