---
name: kent-dogfooding
description: Use `kent resource` to coordinate shared emulators, devices and build slots across agents and worktrees. Read when you need to manage a worktree, archive or delete a Session, set a goal, change Kent config.toml/settings/behavior/hooks/subagents, or debug project/workspace/worktree/workflow errors.
---

Kent is the harness you are running inside, but it's also a server that runs agentic loops, a TUI, and a CLI. Users interact with the GUI/TUI, possibly remotely, and you and all other agents are managed by the server.
Source-of-truth for commands and public docs:

- Run `kent --help` and `kent <command> --help` for exact current CLI flags.
- Full docs index: `https://kent.sh/llms.txt`.

You can use `curl -S` directly on each of the docs pages, adding an `.md` suffix to its URL, to get its content. Avoid using web fetch tools on those.

## Shared devices and build slots

Check `AGENTS.md` and the Project's QA instructions for a shared command and use it when available. Otherwise follow the same pool name, capacity and slot mapping across worktrees. Check `kent resource list` and `kent resource inspect <id>` before claiming. A private lock or a different pool name lets agents pick the same device. Coordinate with a holder using its numeric Session ID and `kent run steer <session> "<message>"`.

Use `kent resource claim <id> --max <capacity> --wait 10m` and use the assigned slot. Your Session holds it across shell exits. Check that background work has finished before `kent resource release <id>`. Cancel an unwanted wait with `kent resource cancel <id>`.

## Projects And Workspace Bindings
Kent tracks projects and workspace roots so sessions can move across checkouts and remote/local server boundaries. If your subagent commands fail with errors about workspace binding or projects, simply attach a workspace folder where you want to run the subagent to the project where you are running (`kent attach /path/to/subagent/cwd`), or rebind yourself (`kent rebind /new/workspace`). More info in `--help`.

## Worktrees
Kent can dynamically manage your worktrees: setting them up for you, running hooks, and changing your CWD, so prefer `kent worktree` commands to plain `git worktree`. Prefer entering a worktree rather than constantly supplying paths to your edit tool or `cd`s for shell commands. Proactively enter worktrees as needed for your coding work, for example when the user wants to make a new branch or starts a new line of work.

```bash
kent worktree status
kent worktree list
kent worktree create <branch-or-ref> [path] # make a kent-tracked worktree
kent worktree enter <selector> # teleport yourself along with your CWD to a worktree
kent worktree leave # teleport yourself to the main worktree
kent worktree delete <selector>
```

Use `--force` only when the user explicitly authorizes removing a dirty or indeterminate worktree folder.
Worktree setup scripts prepare new checkouts with local files, credentials, symlinks, or dependencies. Read the setup contract at `https://kent.sh/worktrees.md`.

## Config Locations
Global config (applies to all projects) is at `~/.kent/config.toml` (`%USERPROFILE%\.kent\` on Windows); local config is at `<workspace-root>/.kent/config.toml`. Workspace root is usually your cwd, or your worktree's main workspace cwd. Config schema and full notes at `https://kent.sh/config.md`. The database and session logs that kent uses are colocated with the config file. Session logs are `.json` files with a full history of events, split per-project. Careful: session logs are very long and can weigh gigabytes.

- Do not write directly to the live metadata database for normal operations. Manual edits can bypass Kent's invariants and leave the database broken; use first-party CLI, API, or store operations instead.
- If Kent cannot perform an operation without direct database edits, ask if the user would like to file an issue. Carefully repairing an already-corrupted database is the only valid exception.

CLI and server logs use the persistence root (default `~/.kent`; override with `$KENT_PERSISTENCE_ROOT`):

- Desktop: `~/.kent/gui/desktop.log`.
- CLI: `<persistence-root>/logs/tui.log`.
- Server: `<persistence-root>/logs/server.log` and `<persistence-root>/logs/server.err.log`; `kent service status` prints the exact paths.

Most behavior changes you make affect only **new sessions** and only **after server restart**. Existing sessions will keep captured conversation logs and settings. After changing config, ask the user to restart the service with `kent service restart`, and then start a new session, for changes to apply.

Important: do not make changes to your configuration that were not authorized or directly asked for by the user. If your environment is buggy/broken, ask the user for help instead of messing with your internals.

## Change Agent Behavior
Use prompt files for broad behavior changes, skills for reusable on-demand workflows, and subagent roles for specialized headless agents. Start by reading docs at `https://kent.sh/prompts.md`

Note that you shouldn't be rewriting main agent's system prompt: the output can be biased and low-quality. System prompts need to be crafted carefully and vary strongly per LLM model family and use-case. Either the user should supply an existing prompt they want to use, or use `{{.DefaultSystemPrompt}}` for sane defaults, and add additional instructions to it, or ask for users approval for any changes you propose.

## Subagent roles
The user may ask you to define new "subagents" or "agent roles". Subagents are `kent run` commands you call. You can also use them to script the user's LLM-based work. More info in `kent run --help`, the prompting skill, and `https://kent.sh/headless.md`.

## Shell Postprocess Hooks
Kent can post-process shell command output before you see it.
Hook shape, output, and config are at `https://kent.sh/command-postprocessing.md`

You can disable this feature with `raw=true` in your `exec_command` tool. This hook is intended to optimize, shrink, or log the commands that you run. For example, a user may want you to use a tool that makes outputs smaller. Kent also ships embedded optimizers (`builtin` mode toggle) out of the box.

## Goals 

The user can set you a goal, or you should set a goal for yourself proactively, by running `kent goal set '<objective>'`. This goal will nudge you and all future agents across handoffs to work on a shared objective until completion. You should proactively set goals for yourself for larger tasks (this is encouraged) that might take multiple handoffs to complete. Goal text is a clear and exhaustive .md-formatted description of what needs to be done. In the goal text, provide paths to relevant context (plan/doc files, checklists, etc.), a clear Definition of Done, and explicit, measurable completion criteria.

Assume the agents that will read your goal text will know nothing about this conversation or session. Avoid assigning subtasks, phases of a larger plan, or implementation slices, as goals - instead, assign the overall task as a goal and mention a file-based worklog or checklist you will keep. If you cannot advance a blocked goal, record the blocker. Ask the user for the input you need if questions are enabled; otherwise follow the disabled-questions prompt's blocked-Goal completion instructions.

## Sessions

Sessions are long-running logs of your actions in JSON format. They are stored by project in your persistence root (usually ~/.kent/). Sessions can weigh gigabytes, so when reading them, prefer scripts that extract the necessary data instead of loading huge chunks of text into memory. Sometimes users may ask you to clean up the ~/.kent folder. You can do that with:

```bash
kent session archive <id> # zstd-compress and hide a session
kent session delete <id> # permanently irreversibly nuke a session
```

Prefer archiving sessions unless users say they don't need them. In both cases, the session can no longer be opened in the apps. Never archive/delete sessions that are currently needed by unfinished tasks or workflows, your own session, or any currently open sessions. The format of those session files is not a public contract, so no backward compatibility is preserved there; avoid relying on it unless no other choice exists.

## Bug Reports
File Kent bugs with `gh issue create --repo respawn-llc/kent` after explicit user request or approval only.

Include the observed and expected behavior, minimal reproduction steps, Kent version, operating system, and relevant redacted log excerpts (if applicable). Do not attach full logs or secrets.

Append this exact line at the end of every issue: `Filed by Kent on behalf of the user`

For suspected security vulnerabilities, follow the repository's `SECURITY.md` instead of filing a public issue.
