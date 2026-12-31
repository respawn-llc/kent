## Scope

- This spec owns ongoing mode's normal-buffer terminal surface. Alt-screen surfaces, alternate-scroll modes, BEL, and OSC notifications are out of scope.
- These requirements apply to behavior regardless of how Kent implements or names it.

## Frame model

- The ongoing surface is a single normal-buffer frame split by an immutable boundary.
- After the TUI emits content into the Immutable Area, it treats that content as unavailable. It must not store or compare emitted lines, rendered text, entry identities, counts, or terminal bytes to decide future output. Source grouping and unfinished Streaming Message state must remain outside terminal painting. Painting must depend only on prepared new rows and mutable geometry.
- The mutable band is an absolute-positioned viewport anchored to the visible terminal bottom. Every render and erase establishes geometry, resets origin mode and scroll margins, and derives the band top from the submitted frame height. It must not depend on the current cursor position.
- Immutable writes use OSC 133 output semantics. The mutable band is one OSC 133 redrawable semantic-prompt region, so supporting terminals clear it before resize reflow and the resize event repaints it from mutable frame state. Retired mutable rows return to output semantics before erase, so semantic-prompt marking never survives into immutable rows or permits history replay.
- The client resolves one terminal-resize policy at startup. Exact `TERM_PROGRAM=ghostty` or a non-empty `KITTY_WINDOW_ID` selects OSC 133 repaint unless non-empty `TMUX` is present. Tmux, every other identity, and absent identity select debounced resize rehydration for both width and height changes. Terminal identity matching is exact, with no substring inference from `TERM` or process names.
- Each event, streaming update, or status change produces one uninterrupted terminal update: erase only the Mutable Band, append rows that have become stable, and repaint the Mutable Band from current state.
- There is no clock-based repainting. Animations produce state changes and those changes schedule renders. When no state changes exist, the surface stops rendering. Debounced resize rehydration coalesces width and height changes for one second before Scratch Rehydration. It must not act as a repaint timer.

## Mutable band height

- The enforced minimum mutable band is: one in-progress tool call, one commentary line, one queued-or-steered message line plus its more-count line when additional messages exist, the input upper and lower dividers, one input text line, and one status line.
- If the terminal height and current live content cannot fit the enforced minimum, ongoing hides the live area until the terminal is tall enough. This is the only case where input dividers and the status line are not shown. It must not drop committed content, switch to a transcript viewport, or partially remove unshrinkable pieces to make space.
- The mutable band may use the full visible terminal height. Its enforced minimum must count only present tool, commentary, and queued-or-steered content, plus the input dividers, one input text line, and the status line.
- When the complete live content exceeds the terminal height, ongoing must shrink commentary first, queued-or-steered messages second, pending tool calls third, and unsubmitted input text last. Each stage must reach its minimum before the next stage shrinks. The input dividers and status line must not shrink.
- Commentary must show the newest rendered terminal rows, down to one rolling row, without truncation markers. Hidden volatile rows may become visible again when space returns. Visual hiding must not change Markdown Promotion or omit content from the Immutable Area.
- Queued-or-steered messages must use one compact row per message and show as many messages as fit without a fixed message-count limit. Ongoing must display them in their existing order, hide the oldest messages first, and show the more-count row above visible messages only when messages are hidden. Their minimum is one message row plus the more-count row when required.
- Pending tool calls must shrink to one visible call by hiding older calls first. Ongoing must not add summaries, ellipses, or more-count rows for hidden tool calls.
- Unsubmitted input text must shrink to one visible text row between its dividers. The visible input must follow the cursor.
- Prompt-history recall must show the recalled prompt in the editable input without a duplicate preview below input.

## Live-area overlays

- File-search and slash-command completion pickers must overlay mutable live content directly above the input upper divider in the normal buffer. They must not cover immutable transcript rows.
- Completion pickers must size independently from the regular mutable-band allocation, using terminal height above the current input area. An overlay may grow the mutable band upward, moving committed output into native scrollback without painting over it. Opening a picker must not shrink the underlying commentary, queue, tools, or input to create space.
- Completion pickers must show at most seven rows and keep the selected result visible as the operator navigates. With one available row, the picker must show the selected result. With no available rows, the picker must hide without clearing its selection.
- Keyboard help must use the same independent overlay placement above input, retaining its existing formatting and clipping. Help must hide when fewer than three mutable rows are available above input.
- When several live-area overlays are active, ongoing must select help first, slash-command completion second, and file-search completion third. It must not stack them.

## Delivery consumption

- Ongoing Mode consumes one ordered, sequence-numbered transcript subscription. Opening the subscription delivers hydration first. Every later received event has the next per-subscription sequence number. Each event is complete and committed assistant entries identify the Streaming Message that they finalize.
- Each received event has one outcome: render it immediately, hold it in arrival order while another surface owns the terminal, start Scratch Rehydration after a sequence gap, or surface a developer error.
- No other outcome exists. A received event must never be skipped, dropped, deduplicated, merged with another event, reordered relative to arrival order, partially applied, or held back to await a matching or confirming event.
- A prompt admitted concurrently with Session resource draining may be absent from the closing subscription. Scratch Rehydration reissues the pending-prompt read after reopening.
- Committed tool lines join the open group in server emission order. There is no client-side reordering or frontier between parallel tool calls. Visual grouping follows the Grouping And Separators section and never changes arrival order.
- During live operation the client must not issue transcript reads of any kind: no page requests, tail requests, gap fills, refreshes, recovery reads, or committed-advance re-reads. The ongoing surface reads from the server through exactly one mechanism: opening the subscription, which is also the scratch-rehydration mechanism. Detail-mode history paging is a separate surface and is not available to ongoing rendering.

## Bounded TUI state

- Ongoing Mode may hold only:
  - The last received event sequence number: one integer.
  - The active assistant stream: source text, its stream/step identity, its rendered rows, and the promotion boundary within them.
  - Mutable-band frame state: pending tool-call rows, spinner/animation state, input field, status line.
  - One temporary active prompt-answer delivery, including the immutable submitted answer and cancellation ownership. The operator owns the visible prompt editor's draft state, which may diverge from that submitted answer for a future retry. Approval commentary creates no separate client-owned queue state.
  - The arrival-order queue of received-but-unrendered typed events, used only while another surface owns the normal buffer, plus its rehydration-required marker after overflow.
  - Operator-owned UI-local state: input draft, editor cursor state, and prompt history capped at the 100 latest recorded entries. Persisted prompt history is complete. The independent history read on Session opening supplies only its 100 newest entries by server recording order. The client stores that bounded result locally and must not request prompt history after every submission. A locally accepted recorded prompt that would exceed the local cap discards the oldest local entry. The local entries are in server recording order, from the oldest local prompt to the newest.
  - A history-read response containing more than 100 prompt-history entries is a developer error. Debug mode panics. Release mode keeps only the newest 100 entries.
  - One logical source group used only to derive separators from incoming typed content and unfinished Streaming Message state. Terminal painting must not consult it.
- Ongoing Mode must not store committed transcript entries after rendering, transcript totals or offsets, emitted-output records, before/after transcript copies, optimistic transcript rows, or a rendered-output cache for the Immutable Area.
- No transcript row is ever rendered before the server commits it. A committed-append failure on the server surfaces as an error. The client has no local fallback row path.

## Terminal updates

- Ongoing Mode serializes terminal updates. Background work never writes to the terminal directly.
- Blocking I/O, process waits, sleeps, and expensive computation never block terminal input or rendering.
- When a Mutable Band exists, each Immutable Area append erases the band, appends the stable content, and repaints the band as one uninterrupted update.

## Assistant streaming

- Streaming Markdown uses the complete assistant source received so far. The width-aware volatile tail is in the Mutable Band. Closed blocks that cannot change become stable Logical Lines and promote into the Immutable Area.
- Committed emission and hydration must render every received character of assistant commentary and final output into the Immutable Area. Streaming may hide volatile preview rows under the mutable-band height rules, but it must use the complete assistant source for Markdown Promotion and finalization. Terminal wrapping and stable Markdown promotion may change row boundaries, but they never replace, truncate, ellipsize, or omit assistant source content from immutable output.
- Markdown Promotion accounts for constructs that can restyle or reflow preceding rows. The active source line and any open construct whose visible rows can change are volatile until Kent proves them stable. A table can wait for its closing row.
- Promotion is monotonic. The promotion boundary never moves backward past rows already appended to the immutable area. If re-rendering the source would change an already-promoted row, Kent must report a developer error. It must not rewrite, restyle, or re-emit that row.
- Stable prose contains no line breaks generated from terminal width. Authored line breaks follow the [TUI Markdown rendering rules](tui-transcript.md#rendering). Authored preformatted line boundaries are logical line boundaries. GFM tables are the width-formatted Markdown exception and use the terminal width at promotion.
- Raw deltas never enter the Immutable Area. Kent promotes only stable Markdown lines.
- Finalization matches the committed assistant entry to the active Streaming Message identity.
- If committed text equals the streamed source, Kent finalizes without another write.
- If committed text extends the streamed source, Kent emits only the missing suffix and then finalizes.
- Any other relationship is a developer error. Kent never matches finalization by scanning transcript entries or comparing text similarity.

## Grouping and separators

- Every committed row has one visual group kind: user input, assistant output, tool activity, or notice. Only typed transcript facts determine the kind. A background shell completion is a notice entry with the tool-activity visual group.
- Consecutive promoted rows of the same kind form one group. A row of a different kind closes the open group and opens a new one. Group close has exactly one trigger: arrival of a row of a different kind. Nothing detects, waits for, or confirms a group end.
- A separator is one blank line emitted into the immutable area immediately before the first row of a new group. The blank line below a group and the blank line above the next group are the same single separator. Separators are never emitted retroactively, never inserted above existing content, and never emitted between rows of the same kind.
- Source formatting must derive separator placement from the logical source group. A different incoming kind emits one blank line before the row. The same incoming kind appends without a separator. Grouping must not delay eligible output or govern terminal painting.
- Pending tool activity renders in the mutable band and repaints freely there until the server emits a committed tool row or abort for that call. A committed tool row appends to the immutable area immediately in server order and must not be held for delayed group promotion, reordering, or batching.
- Compact tool and notice rows are one-line width-bound summaries and may ellipsize at emission. This compacting contract is separate from full user/assistant Markdown flow and the warning and error exceptions below.
- Error-severity notices are a renderer-owned exception to compact notice layout regardless of the selected Ongoing render mode. The renderer emits the complete typed reason payload, including complete runtime-diagnostic detail and complete untyped-notice text, wrapped without ellipsis. Cache-warning, compaction, and tool-output-repair errors use their complete typed reason text.
- Warning-severity notices use full-content wrapping without ellipsis in every render mode. Kent must use each notice's specified text selection and typed content.
- The dedicated Reviewer generation failure row is a compact warning and follows the one-line presentation in [TUI Transcript](tui-transcript.md#transcript-visibility), not the full-content warning notice rule.
- Every other non-error tool and notice row follows its specified compact or full policy. Agent Steer notices and verbose Reviewer Suggestions use the full Ongoing presentation.
- Assistant output groups promote progressively through stream promotion. The blank separator for the group is emitted before its first promoted row.

## Queueing while not owning the normal buffer

- While detail mode, alt-screen overlays, or other surfaces own the terminal, received events accumulate in the arrival-order queue.
- The queue stores typed events only. It must not store rendered lines, ANSI bytes, page snapshots, diffs, or projections of emitted output.
- Drain applies each queued event in order through the same single event path. Drain performs no filtering, merging, deduplication, or reordering.
- If the queue exceeds 1000 events, the surface drops queued events beyond the cap to prevent unbounded memory growth and records that scratch rehydration is required. When ongoing regains the normal buffer, it clears the queued buffer and runs scratch rehydration. Partial drains of an overflowed queue are banned.

## Scratch rehydration

- Scratch rehydration is the only path that re-issues already-shown content. The trigger list is exhaustive:
  - The received event seq is discontiguous with the last received seq, or the connection/subscription was lost. The emitted history may misrepresent the conversation and appending cannot repair it.
  - The arrival-order queue exceeded 1000 events.
  - A width or height change under debounced resize rehydration, after the one-second debounce.
- Width and height changes use OSC 133 repaint only for exact Ghostty or kitty capability evidence outside tmux. Under that seamless-repaint policy, resize must repaint only the Mutable Band without reopening the transcript subscription or re-emitting history. All other environments must start a visually separated rehydrated view after resizing settles. This is an explicit resize exception to the no-replay contract.
- Terminals without effective native redraw support can move mutable input, divider, Question, or steering rows into native Scrollback during resizing, before Kent can update the screen. A later repaint or cursor report cannot reliably recover the old mutable boundary or remove fragments already in Scrollback. The compromise is a coherent rehydrated conversation below a clear boundary, rather than a torn continuation. Recent messages may repeat across that boundary. Fragments before the boundary are accepted.
- Resize rehydration must leave existing Scrollback untouched and must not guess which rows are safe to erase. It must not attempt to reconstruct or repair old Scrollback. Ongoing Mode must not switch to Alternate Screen, enable Mouse Capture, or exit the production TUI because resize positioning cannot be established.
- Never triggers. Each of these is an ordinary append or a bug to fix at its cause, and re-emitting in response to any of them is banned:
  - New content arrived: a delta, a tool call, a notice, any addition.
  - The needed change is addition-only.
  - Internal or app data changed without changing what is correctly shown on screen.
  - A client-side bug lost or corrupted local state.
  - Received data mismatched client expectations.
  - Compaction occurred. Compaction appends rows without rewriting shown history.
  - Correct concurrency is inconvenient to implement.
  - The cursor is not where erasing would be convenient.
  - A large paste filled the screen.
- Outside the exhaustive trigger list, a bug is never resolved by re-emitting committed state, in any code path, under any severity.
- Rehydration reopens the Session and appends the received active segment below Scrollback. Resize rehydration must start its separated view below the previous viewport without erasing an inferred old Mutable Band. Other rehydration erases only the Mutable Band. Rehydration never clears Scrollback, changes emitted content, or compares the received segment with terminal output. Duplicate-looking output after rehydration is acceptable.
- Only the operator's local input and navigation state survives rehydration. Kent reopens the ordered transcript subscription and independently reloads the latest completed server-owned projections for RuntimeActivity, Session identity and status, execution target, active execution, reasoning, Reviewer, compaction, tool, Queue, prompt, background-process, context-usage, and Goal state. Those non-transcript projections may be stale or represent different completed moments. A runtime transport failure keeps the TUI open under the connection-loss contract while Kent retries reopening the subscription. Any other rehydration failure exits the TUI with a clear error without fabricating empty state.

## Errors

- Developer errors in this surface (banned-outcome attempts, renderer prefix instability, geometry violations, invalid frames, finalization mismatches without a delivery gap) are logged with diagnostics and then panic in every mode, including production. Diagnostics include attempted operation, terminal geometry, quoted payload or frame content, and stack trace.
- In debug mode, unclear developer failures are logged with the same diagnostics and then panic. In normal operation, Kent logs them and proceeds when possible.
- No error or recovery path may drop, skip, or defer rendering of received committed content, drop or disable the native surface, hand the ongoing transcript to an app-managed viewport, trigger scratch rehydration, store content for later comparison, or re-emit. An error path that cannot satisfy these constraints exits the TUI with a clear message.
- Immediate terminal write failures surface synchronously and follow the same debug and normal-operation recovery rules.
- When an ongoing transcript subscription cannot open because of a runtime transport failure, the TUI keeps the visible transcript, shows the persistent connection-loss status-line notice, and retries without exposing low-level transport details. A successful hydration clears the notice. Other failures while opening or rehydrating Chat use the clear-error and debug-diagnostic path.
