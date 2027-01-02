import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "bun:test";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { EntryVisibility, type PendingWorkItemID } from "@/api";
import { appI18n } from "@/i18n";
import { approvalDecisionLabel } from "@/shared/prompt-presentation";
import { approval, question } from "@/test-support/chat-prompts";
import { deferred, hydration, runtimeUpdate, target } from "@/test-support/chat-runtime";
import {
  assistant,
  assistantDelta,
  assistantRows,
  chromeID,
  ChromeSurface,
  closeOptions,
  entry,
  expandTool,
  expectOrder,
  focusedElement,
  history,
  menuTrigger,
  mountedChat,
  notice,
  reasoning,
  sessionWithPrompts,
  setCompact,
  setHistoryDetail,
  text,
  tool,
  toolCall,
  userRow,
  visibleAssistantRow,
  historicalQuestion,
  stepID,
  type Chat,
} from "@/test-support/chat-destination";
import { committed, kentReasoningIdentity } from "@/test-support/transcript-window";
import { installChatStorageFixture } from "./chatStorageFixture";

let restoreStorage: () => void;
beforeEach(() => {
  restoreStorage = installChatStorageFixture();
});
afterEach(() => {
  restoreStorage();
});

it("keeps the mode and its six checkboxes local to the open Chat", async () => {
  const first = sessionWithPrompts(undefined, undefined, <ChromeSurface />);
  const second = sessionWithPrompts(undefined, undefined, <ChromeSurface />);
  onTestFinished(() => {
    first.unmount();
    second.unmount();
  });
  await waitFor(() => {
    expect(first.handlers).toHaveLength(1);
    expect(second.handlers).toHaveLength(1);
  });
  const [a, b] = screen.getAllByTestId(chromeID);
  if (a === undefined || b === undefined) throw new Error("Expected two independent Chat chrome surfaces.");
  const toggle = await within(a).findByRole("button", { pressed: false });
  const user = userEvent.setup({ delay: null });
  toggle.focus();
  await user.keyboard("{Enter}");
  expect(within(a).getByRole("button", { pressed: true })).toHaveFocus();
  expect(within(b).getByRole("button", { pressed: false })).toBeVisible();
  await user.tab();
  const trigger = menuTrigger(a);
  expect(trigger).toHaveFocus();
  await user.keyboard("{Enter}{Home}");
  const firstOption = (await screen.findAllByRole("menuitemcheckbox", { checked: false }))[0];
  expect(screen.getAllByRole("menuitemcheckbox", { checked: false })).toHaveLength(6);
  expect(firstOption).toHaveFocus();
  await user.keyboard("{Enter}");
  expect(trigger).toHaveFocus();
  await setCompact(user, false, a);
  await setCompact(user, true, a);
  await user.click(menuTrigger(a));
  expect(await screen.findAllByRole("menuitemcheckbox", { checked: true })).toHaveLength(1);
  await closeOptions(user);
  first.unmount();
  const reopened = sessionWithPrompts(undefined, undefined, <ChromeSurface />);
  onTestFinished(reopened.unmount);
  const reopenedChrome = within(reopened.container).getByTestId(chromeID);
  await setCompact(user, true, reopenedChrome);
  await user.click(menuTrigger(reopenedChrome));
  expect(await screen.findAllByRole("menuitemcheckbox", { checked: false })).toHaveLength(6);
});

it("omits all intermediate rows, including twenty collapsed tools, and restores them in place", async () => {
  const summaries = Array.from({ length: 20 }, (_, i) => `report command ${String(i + 1)}`);
  const detail = tool(24, "report output", "Fixture: total is 420");
  const entries = [
    userRow(1, text.request),
    assistant(2, text.comment, "commentary"),
    assistant(3, text.firstFinal),
    ...summaries.map((summary, i) => tool(i + 4, summary, `fixture output ${String(i + 1)}`)),
    detail,
    reasoning(25, text.reason),
    notice(26, text.carryover, "info", "manual_compaction_carryover"),
    { ...assistant(27, text.hidden), visibility: EntryVisibility.HIDDEN },
    assistant(28, text.final),
  ];
  const { hydrate } = mountedChat(entries, undefined, { height: 5000 });
  await hydrate();
  expect(await history().findByText(text.final)).toBeVisible();
  expectOrder(text.request, text.firstFinal, ...summaries, text.final);
  const disclosable = history().getAllByRole("button", { name: appI18n.t("chat.toolRows.expand") });
  expect(disclosable).toHaveLength(21);
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  const rows = history().getAllByRole("listitem");
  expect(rows[0]).toBe(entry(text.request));
  expect(rows[1]).toBe(entry(text.firstFinal));
  expect(rows[2]).toBe(entry(text.final));
  expect(rows.slice(3).flatMap((item) => within(item).queryAllByRole("button"))).toEqual([]);
  expect(history().queryByRole("button", { name: appI18n.t("chat.toolRows.expand") })).toBeNull();
  for (const marker of [...summaries, text.comment, text.reason, text.carryover, text.hidden]) {
    expect(history().queryByText(marker)).not.toBeInTheDocument();
  }
  await setCompact(user, false);
  expectOrder(text.request, text.firstFinal, ...summaries, text.final);
  expect(history().queryByText(text.hidden)).not.toBeInTheDocument();
  await expandTool(user, "report output", "Fixture: total is 420");
});

it("filters a committed tool call and its replacement at the same place in the conversation", async () => {
  const summary = "Read the January ledger";
  const resultMarker = "January ledger is ready";
  const output = "Fixture: January ledger has 15 entries";
  const working = appI18n.t("chatTranscript.working");
  const result = tool(2, resultMarker, output);
  const call = toolCall(result, summary);
  const { hydrate, send } = mountedChat([userRow(1, text.request), call, assistant(3, text.final)]);
  await hydrate();
  expect(await history().findByText(summary)).toBeVisible();
  expect(await history().findByText(working)).toBeVisible();
  expectOrder(text.request, summary, text.final, working);
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  expect(history().queryByText(summary)).not.toBeInTheDocument();
  await setHistoryDetail(user, "tools");
  expect(history().getAllByText(summary)).toHaveLength(1);
  expectOrder(text.request, summary, text.final);
  await setHistoryDetail(user, "tools", false);
  await send({ kind: "committed_row", sequence: 2, payload: result });
  expect(history().queryByText(summary)).not.toBeInTheDocument();
  expect(history().queryByText(resultMarker)).not.toBeInTheDocument();
  const rows = history().getAllByRole("listitem");
  expect(rows).toHaveLength(3);
  expect(rows[0]).toBe(entry(text.request));
  expect(rows[1]).toBe(entry(text.final));
  expect(rows[2]).toBe(entry(working));
  await setHistoryDetail(user, "tools");
  expect(history().queryByText(summary)).not.toBeInTheDocument();
  expect(history().getAllByText(resultMarker)).toHaveLength(1);
  expectOrder(text.request, resultMarker, text.final);
  await expandTool(user, resultMarker, output);
});

it.each(["comments", "reasoning", "tools", "questions", "errors", "events"] as const)(
  "shows only the rows for the selected %s checkbox",
  async (detail) => {
    const markers = {
      comments: text.comment,
      reasoning: text.reason,
      tools: "Read a report file",
      questions: text.question,
      errors: text.error,
      events: text.warning,
    };
    const { hydrate } = mountedChat(
      [
        userRow(1, text.request),
        assistant(2, text.comment, "commentary"),
        reasoning(3, text.reason),
        tool(4, markers.tools, "Fixture: report"),
        historicalQuestion(5, text.question, text.answer),
        notice(6, text.error, "error", "error_feedback"),
        notice(7, text.warning, "warning"),
        assistant(8, text.final),
      ],
      undefined,
      { height: 1500 },
    );
    await hydrate();
    const user = userEvent.setup({ delay: null });
    await setCompact(user, true);
    const visibleDetails = () => {
      const list = within(screen.getByRole("list"));
      return Object.values(markers).filter((marker) => list.queryByText(marker) !== null);
    };
    expect(visibleDetails()).toEqual([]);
    await setHistoryDetail(user, detail);
    expect(visibleDetails()).toEqual([markers[detail]]);
    await setHistoryDetail(user, detail, false);
    expect(visibleDetails()).toEqual([]);
    expectOrder(text.request, text.final);
  },
);

it("retains actions and separates failed tools from standalone errors when combining filters", async () => {
  const toolMarker = "failed lookup";
  const toolFailure = "Fixture: missing report file";
  const approvalMarker = "access confirmation result";
  const canceled = "Canceled budget Question";
  const interrupted = "Interrupted forecast Question";
  const feedback = appI18n.t("chatTranscript.reviewerSuggestions", { count: 1 });
  const entries = [
    userRow(1, text.request),
    assistant(2, text.comment, "commentary"),
    reasoning(3, text.reason),
    tool(4, toolMarker, toolFailure, { isError: true }),
    tool(5, approvalMarker, "Fixture: allowed once", { name: "view_image" }),
    historicalQuestion(6, text.question, text.answer),
    historicalQuestion(7, canceled, "Fixture: canceled", true),
    historicalQuestion(8, interrupted, "Fixture: interrupted", true),
    notice(9, text.warning, "warning"),
    notice(10, text.carryover, "info", "manual_compaction_carryover"),
    committed(11, {
      case: "reviewerFeedback",
      value: {
        id: "report-feedback",
        stepId: stepID,
        suggestions: ["Explain the totals"],
        suggestionCount: 1,
      },
    }),
    committed(12, {
      case: "reviewerError",
      value: { id: "report-review-error", stepId: stepID, detail: text.reviewerError },
    }),
    assistant(13, text.final),
    userRow(14, "Export the report as a table"),
    notice(15, text.error, "error", "error_feedback"),
  ];
  const { hydrate } = mountedChat(entries, undefined, { height: 2500 });
  await hydrate();
  expect(await history().findByText(text.error)).toBeVisible();
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  expect(history().queryByText(text.error)).not.toBeInTheDocument();
  expect(history().getByText("Export the report as a table")).toBeVisible();
  await setHistoryDetail(user, "errors");
  expect(
    history().getByText(appI18n.t("chatTranscript.reviewerError", { detail: text.reviewerError })),
  ).toBeVisible();
  expect(history().getByText(text.error)).toBeVisible();
  expect(history().queryByText(toolMarker)).not.toBeInTheDocument();
  await setHistoryDetail(user, "errors", false);
  await setHistoryDetail(user, "tools");
  expect(history().getByText(approvalMarker)).toBeVisible();
  expect(history().queryByText(text.error)).not.toBeInTheDocument();
  await expandTool(user, toolMarker, toolFailure);
  await setHistoryDetail(user, "questions");
  expect(history().getAllByText(text.question)).toHaveLength(1);
  expect(history().getAllByText(text.answer)).toHaveLength(1);
  expect(entry(text.question)).toBe(entry(text.answer));
  expect(history().getByText(canceled)).toBeVisible();
  expect(history().getByText(interrupted)).toBeVisible();
  expectOrder(text.request, toolMarker, approvalMarker, text.question, canceled, interrupted, text.final);
  await setHistoryDetail(user, "events");
  const carried = entry(appI18n.t("chatTranscript.notice.preservedUserMessage"));
  if (carried === undefined) throw new Error("Missing preserved message.");
  await user.click(within(carried).getByRole("button", { name: appI18n.t("app.expand") }));
  expect(await within(carried).findByText(text.carryover)).toBeVisible();
  expect(history().getByText(feedback)).toBeVisible();
  expect(history().queryByText(text.reason)).not.toBeInTheDocument();
  expect(history().queryByText(text.comment)).not.toBeInTheDocument();
  await setCompact(user, false);
  expect(history().getByText(text.error)).toBeVisible();
});

it.each(["question", "approval"] as const)(
  "keeps the active %s keyboard-operable while the same Chat's transcript options change",
  async (kind) => {
    const active = kind === "question" ? question("report-month") : approval("report-access");
    const { chat, hydrate, send } = mountedChat([userRow(1, text.request)]);
    await hydrate();
    expect(await history().findByText(text.request)).toBeVisible();
    const user = userEvent.setup({ delay: null });
    const editor = screen.getByRole("textbox");
    fireEvent.change(editor, { target: { value: "Next report draft" } });
    await send({ kind: "prompt", sequence: 2, payload: { state: "pending", prompt: active } });
    const option = await screen.findByRole("radio", {
      name: kind === "question" ? "two" : approvalDecisionLabel("allow_session", appI18n.t),
    });
    const comment = screen.getByRole("textbox", { name: appI18n.t("task.commentary") });
    const answerArea = focusedElement();
    expect(answerArea).toContainElement(option);
    expect(answerArea).not.toBe(comment);
    await user.tab();
    expect(comment).toHaveFocus();
    await user.tab({ shift: true });
    expect(answerArea).toHaveFocus();
    const chrome = within(screen.getByTestId(chromeID));
    const toggle = await chrome.findByRole("button", { pressed: false });
    await user.keyboard("{F6}");
    expect(toggle).toHaveFocus();
    await user.keyboard("[Space]");
    expect(chrome.getByRole("button", { pressed: true })).toHaveFocus();
    await user.tab();
    expect(menuTrigger()).toHaveFocus();
    await user.keyboard("{Enter}");
    expect(await screen.findAllByRole("menuitemcheckbox", { checked: false })).toHaveLength(6);
    await user.keyboard("{Escape}");
    expect(menuTrigger()).toHaveFocus();
    await user.keyboard("{F6}");
    expect(answerArea).toHaveFocus();
    const promptGeometry = vi
      .spyOn(HTMLElement.prototype, "getBoundingClientRect")
      .mockReturnValue(new DOMRect(0, 20, 300, 100));
    onTestFinished(() => {
      promptGeometry.mockRestore();
    });
    await user.keyboard("2");
    expect(option).toBeChecked();
    expect(comment).toHaveFocus();
    fireEvent.change(comment, { target: { value: "Preserved prompt response" } });
    await user.keyboard("{F6}");
    expect(chrome.getByRole("button", { pressed: true })).toHaveFocus();
    await user.keyboard("{Enter}{Enter}");
    await user.tab();
    expect(menuTrigger()).toHaveFocus();
    await user.keyboard("{Enter}{Home}");
    expect(await screen.findAllByRole("menuitemcheckbox", { checked: false })).toHaveLength(6);
    await user.keyboard("{Enter}");
    expect(menuTrigger()).toHaveFocus();
    await user.keyboard("{F6}");
    expect(comment).toHaveFocus();
    expect(comment).toHaveValue("Preserved prompt response");
    expect(option).toBeChecked();
    expect(chat.answer).not.toHaveBeenCalled();
    await user.keyboard("{Enter}");
    expect(chat.answer).toHaveBeenCalledTimes(1);
    expect(chat.answer.mock.calls[0]?.[0].entries).toEqual([
      kind === "question"
        ? {
            kind: "question",
            toolCallID: active.toolCallID,
            selectedOptionNumber: 2,
            freeform: "Preserved prompt response",
          }
        : {
            kind: "approval",
            toolCallID: active.toolCallID,
            decision: "allow_session",
            commentary: "Preserved prompt response",
          },
    ]);
    await act(async () => {
      chat.response.resolve({ results: [{ toolCallID: active.toolCallID, outcome: "resolved" }] });
    });
    await send(
      { kind: "prompt", sequence: 3, payload: { state: "resolved", toolCallID: active.toolCallID } },
      runtimeUpdate(4, 1, "running"),
    );
    expect(await history().findByText(appI18n.t("chatTranscript.working"))).toBeVisible();
    expect(await screen.findByDisplayValue("Next report draft")).toBeVisible();
    expect(chat.handlers).toHaveLength(1);
    expect(chat.answer).toHaveBeenCalledTimes(1);
  },
);

const firstDelta = "There are";
const secondDelta = " 45 invoices";
const finalAnswer = firstDelta + secondDelta;
const liveCommentary = "Now summing the columns";
const reportCommentary = { Phase: "commentary", StreamID: "report-comment" } as const;
const reportFinal = { Phase: "final_answer", StreamID: "live-report-answer" } as const;

it("reads complete message text from live Markdown rows in the detailed view", async () => {
  const { hydrate, send } = mountedChat([userRow(1, text.request)]);
  await hydrate();
  const outputStep = hydration().RuntimeReadModelUpdate.Activity.ActiveStep?.StepID ?? stepID;
  await send(
    assistantDelta(2, outputStep, reportCommentary, liveCommentary),
    assistantDelta(3, outputStep, reportFinal, firstDelta),
  );
  await visibleAssistantRow(liveCommentary);
  const streaming = await visibleAssistantRow(firstDelta);
  await send(assistantDelta(4, outputStep, reportFinal, secondDelta));
  expect(await visibleAssistantRow(finalAnswer)).toBe(streaming);
  expect(assistantRows(firstDelta)).toEqual([]);
});

it("projects live tool and reasoning activity independently and preserves one user echo and one final stream", async () => {
  let submittedID: PendingWorkItemID | undefined;
  const toolProbe = "previous data lookup";
  const action = deferred<Awaited<ReturnType<Chat["services"]["api"]["chat"]["steer"]>>>();
  const entries = [
    userRow(1, text.request),
    tool(2, toolProbe, "Fixture: earlier result"),
    reasoning(3, text.reason),
  ];
  const { chat, hydrate, send } = mountedChat(entries, (services) => {
    vi.spyOn(services.api.chat, "steer").mockImplementation(async (_, __, id) => {
      submittedID = id;
      return action.promise;
    });
  });
  const initial = hydration().RuntimeReadModelUpdate;
  await hydrate({
    RuntimeReadModelUpdate: {
      ...initial,
      Activity: { ...initial.Activity, State: "registered_idle", ActiveStep: null },
    },
  });
  expect(await history().findByText(toolProbe)).toBeVisible();
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  const next = "Check next month's totals";
  await user.type(screen.getByRole("textbox"), next);
  await user.click(screen.getByRole("button", { name: appI18n.t("chatComposer.send") }));
  await waitFor(() => {
    expect(chat.services.api.chat.steer).toHaveBeenCalledTimes(1);
  });
  const queueID = submittedID;
  if (queueID === undefined) throw new Error("Missing submitted identity");
  await act(async () => {
    action.resolve({
      sessionID: target.sessionID,
      outcome: { kind: "accepted", disposition: "started_turn", queueItemID: queueID, diagnostic: null },
    });
  });
  expect(await history().findByText(next)).toBeVisible();
  await send(
    {
      kind: "queued_message_state",
      sequence: 2,
      payload: { QueueItemID: queueID.toJSONValue(), Status: "submitted", Text: next },
    },
    { kind: "committed_row", sequence: 3, payload: userRow(4, next, [queueID.toJSONValue()]) },
    runtimeUpdate(4, 1, "running"),
  );
  expect(history().getAllByText(next)).toHaveLength(1);
  expect(await history().findByText(appI18n.t("chatTranscript.working"))).toBeVisible();
  const progress = "Calculating totals from the ledger";
  const runningTool = "count_invoice_rows";
  const outputStep = initial.Activity.ActiveStep?.StepID ?? stepID;
  await send(
    assistantDelta(5, outputStep, reportCommentary, liveCommentary),
    { kind: "thinking_status_update", sequence: 6, payload: { StepID: outputStep, Text: progress } },
    {
      kind: "tool_start",
      sequence: 7,
      payload: committed(5, {
        case: "toolCall",
        value: { stepId: outputStep, toolCallId: "live-count", toolName: runningTool },
      }).row.value,
    },
    {
      kind: "reasoning_trace_update",
      sequence: 8,
      payload: {
        StepID: outputStep,
        Identity: kentReasoningIdentity("live-reason"),
        CompactText: "Counted rows",
        Text: "Ledger count",
      },
    },
  );
  expect(await history().findByText(progress)).toBeVisible();
  expect(assistantRows(liveCommentary)).toEqual([]);
  expect(history().queryByText(runningTool)).not.toBeInTheDocument();
  expect(history().queryByText(appI18n.t("chatTranscript.thinking"))).not.toBeInTheDocument();
  await setHistoryDetail(user, "tools");
  expect(history().getByText(runningTool)).toBeVisible();
  await setHistoryDetail(user, "reasoning");
  expect(history().getByText(appI18n.t("chatTranscript.thinking"))).toBeVisible();
  await setHistoryDetail(user, "tools", false);
  expect(history().queryByText(runningTool)).not.toBeInTheDocument();
  await send(assistantDelta(9, outputStep, reportFinal, firstDelta));
  const streaming = await visibleAssistantRow(firstDelta);
  expect(assistantRows(liveCommentary)).toEqual([]);
  await setCompact(user, false);
  expect(await visibleAssistantRow(firstDelta)).toBe(streaming);
  await visibleAssistantRow(liveCommentary);
  await setCompact(user, true);
  expect(await visibleAssistantRow(firstDelta)).toBe(streaming);
  expect(assistantRows(liveCommentary)).toEqual([]);
  await send(assistantDelta(10, outputStep, reportFinal, secondDelta));
  expect(await visibleAssistantRow(finalAnswer)).toBe(streaming);
  expect(assistantRows(firstDelta)).toEqual([]);
  const copy = { name: appI18n.t("chatTranscript.copy") };
  expect(within(streaming).queryByRole("button", copy)).toBeNull();
  await send(
    {
      kind: "assistant_source_complete",
      sequence: 11,
      payload: { ...reportFinal, StepID: outputStep, Text: finalAnswer, SourceState: "complete" },
    },
    {
      kind: "committed_row",
      sequence: 12,
      payload: assistant(5, finalAnswer, reportFinal.Phase, reportFinal.StreamID),
    },
  );
  expect(history().getAllByText(next)).toHaveLength(1);
  expect(await visibleAssistantRow(finalAnswer)).toBe(streaming);
  expect(within(streaming).getByRole("button", copy)).toBeInTheDocument();
  expectOrder(next, finalAnswer);
  expect(chat.handlers).toHaveLength(1);
});
