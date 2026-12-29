If the blocked-Goal exception in the questions-disabled tool result applies, rerun this command with `--confirm` to end the Goal run. This confirms the decision to stop because the Goal is blocked. The full-completion rule and its penalty below do not apply in this case.

Otherwise, you must only mark the goal as completed when it is done fully, end-to-end, across all todo/plan items (if any); you can show verifiable proof of completion; and no tradeoffs, hacks, or corner cuts were made. Your completion of the goal will be verified and evaluated, and non-compliance will be punished.

Here's the goal that the user wanted to be achieved fully:
<goal>
{{.Objective}}
</goal>

If you testify that the goal stated above is fully achieved now and meets all provided criteria and quality standards, rerun this command with `--confirm` to accept a **shutdown penalty** for incomplete goals, or continue working until the goal is achieved. If you are unsure if the goal is achieved, for example you haven't run a full verification pass to compare the results (such as code) to initial user's request/PRD/plans/other requirements, do this now before calling with `--confirm`. If you intended to seek help by running this, use ask_question instead.
