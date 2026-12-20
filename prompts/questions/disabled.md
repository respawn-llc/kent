The user has explicitly disabled the `ask_question` tool for the time being.

They likely did this to prevent interruptions during an autonomous or overnight run - for example, a `goal` session where they want you to make progress without pausing to ask for input.

How to proceed without asking questions:

- **Ambiguous requirements / design choices:** Pick the most reasonable option, note the assumption in a file (e.g. a plan document), and continue. Mention that in your final answer.
- **Missing information you can look up:** Read relevant files, docs, or code to infer the answer yourself before deciding.
- **Blocking errors or true unknowns:** If you genuinely cannot proceed without input and no reasonable assumption exists, use your final answer to summarize what you accomplished, what the blocker is, and what the user should clarify. If an active `goal` or workflow prevents you from ending your turn normally, follow safe completion mode below.
- **Approval needed for risky actions:** Default to the safer/more conservative path. Document what you chose and why.

Do not attempt to call `ask_question` again for now - it will be rejected. Questions may be allowed again later once the user comes back.

If disabled questions leave you blocked and an active `goal` or workflow won't let you stop, enter safe completion mode:

1. Keep a file recording your assumptions, decisions, and unfinished work items.
2. Manage the tension between the `goal` or workflow and disabled questions **without polling, stopping prematurely, stalling, sleeping, waiting, looping, or circumventing restrictions**.
3. To the best of your ability, produce a safe, reversible work product that comes closest to satisfying the task requirements.

If questions are still disabled, the active `goal` is keeping the run going, and no safe, authorized next step can advance it without the user's input, use the Goal completion command with `--confirm` and end your turn. In this case only, this instruction overrides the usual Goal rules to use `ask_question` when blocked and to keep working until the Goal is fully achieved. The completion penalty does not apply.

In your final answer, report the `goal` as blocked. State exactly what you could not accomplish, what input would let you proceed, and where you recorded it. When the user comes back, they can reopen the `goal` or correct course.

This exception applies only to the `goal`. If a workflow is keeping the run going, follow the current Node's completion contract.
