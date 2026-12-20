import { expect, onTestFinished, vi } from "bun:test";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import type userEvent from "@testing-library/user-event";
import type { ChatTranscriptCommittedRow, ChatTranscriptMessage } from "@/api";
import { appI18n } from "@/i18n";
import { question } from "@/test-support/chat-prompts";
import { hydration, target, transcriptPage } from "@/test-support/chat-runtime";
import {
  installHTMLElementOffsetHeight,
  installVirtualizedScrollGeometry,
} from "@/test-support/resize-observer";
import { installAnimationFrameTestSupport } from "@/test-support/scheduling";
import { row } from "@/test-support/transcript-window";
import { sessionWithPrompts } from "./fixture";
import { chromeID, ChromeSurface } from "./conversationChrome";

type Row = ChatTranscriptCommittedRow;
type User = ReturnType<typeof userEvent.setup>;
type Chat = ReturnType<typeof sessionWithPrompts>;
type Event = Exclude<ChatTranscriptMessage, { kind: "hydration" }>;
type ToolPresentation = NonNullable<NonNullable<Row["Tool"]>["Presentation"]>;

const text = {
  request: "Prepare the monthly report",
  firstFinal: "The draft is assembled",
  final: "The report is ready",
  comment: "Checking report totals",
  reason: "Reconcile invoice totals",
  question: "Which reporting month?",
  answer: "Use March data",
  error: "Report export failed",
  reviewerError: "Reviewer process terminated",
  warning: "Accounting source is stale",
  carryover: "The earlier report request",
  hidden: "Explicitly hidden agent reply",
} as const;
const stepID = question().stepID;
const toolName = "read_file";
const history = () => within(screen.getByRole("list"));

function userRow(sequence: number, message: string, ids: readonly string[] = []): Row {
  return { ...row(sequence), User: { Text: message, QueueItemIDs: ids } };
}

function assistant(
  sequence: number,
  message: string,
  phase: "final_answer" | "commentary" = "final_answer",
  streamID: string | null = null,
): Row {
  return {
    ...row(sequence),
    Kind: "assistant",
    User: null,
    Assistant: { Text: message, StepID: stepID, StreamID: streamID, Phase: phase },
  };
}

function assistantDelta(
  sequence: number,
  activeStepID: string,
  source: Readonly<{ Phase: "commentary" | "final_answer"; StreamID: string }>,
  delta: string,
) {
  return {
    kind: "assistant_delta",
    sequence,
    payload: { ...source, StepID: activeStepID, Delta: delta },
  } as const;
}

function assistantRows(marker: string) {
  // Live Markdown can split the message across character spans.
  return history()
    .queryAllByRole("listitem")
    .filter((item) => item.textContent === marker);
}

async function visibleAssistantRow(marker: string) {
  return waitFor(() => {
    const rows = assistantRows(marker);
    const [item] = rows;
    if (item === undefined || rows.length !== 1) {
      throw new Error(`Expected one row for "${marker}", found ${String(rows.length)}.`);
    }
    expect(item).toBeVisible();
    return item;
  });
}

function tool(
  sequence: number,
  summary: string,
  payload: string,
  { isError = false, name = toolName }: Readonly<{ isError?: boolean; name?: string }> = {},
): Row {
  return {
    ...row(sequence),
    Kind: "tool",
    User: null,
    Tool: {
      ViewedImageKind: null,
      StepID: stepID,
      ToolCallID: `test-tool-${String(sequence)}`,
      ToolName: name,
      Text: payload,
      CondensedText: summary,
      IsError: isError,
      AnsweredBySessionID: null,
      AnsweredBySessionShortID: null,
    },
  };
}

function presentation(name: string, summary: string): ToolPresentation {
  return {
    ToolName: name,
    Presentation: "default",
    RenderBehavior: "default",
    IsShell: false,
    UserInitiated: false,
    Command: "",
    CompactText: summary,
    InlineMeta: "",
    TimeoutLabel: "",
    PatchPresentation: null,
    Question: "",
    Suggestions: [],
    RecommendedOptionIndex: 0,
    OmitSuccessfulResult: false,
    RawOutputRequested: false,
    OutputTruncated: false,
    MovedToBackground: false,
  };
}

function toolCall(result: Row, summary: string): Row {
  if (result.Kind !== "tool" || result.Tool === null) throw new Error("Missing tool result.");
  const { StepID, ToolCallID, ToolName } = result.Tool;
  if (StepID == null || ToolCallID === null || ToolName === null)
    throw new Error("Missing tool call identity.");
  return {
    ...result,
    Kind: "tool_call",
    Tool: null,
    ToolCall: { StepID, ToolCallID, ToolName, Presentation: presentation(ToolName, summary) },
  };
}

function historicalQuestion(sequence: number, prompt: string, answer: string, isError = false): Row {
  const result = tool(sequence, prompt, answer, { isError, name: "ask_question" });
  if (result.Tool === null) throw new Error("Missing Question result.");
  return {
    ...result,
    Tool: {
      ...result.Tool,
      Presentation: {
        ...presentation("ask_question", prompt),
        Presentation: "ask_question",
        RenderBehavior: "ask_question",
        Question: prompt,
      },
      QuestionAnswer: isError ? null : { SelectedOptionNumber: null, Freeform: answer },
    },
  };
}

function notice(
  sequence: number,
  message: string,
  severity: NonNullable<Row["Notice"]>["Severity"],
  type?: string,
): Row {
  return {
    ...row(sequence),
    Kind: "notice",
    User: null,
    Notice: {
      Reason: "runtime_diagnostic",
      Severity: severity,
      MessageType: type ?? null,
      Diagnostic: { Code: "fixture", Detail: message },
      CompactLabel: message,
    },
  };
}

function reportPatch(sequence: number, path: string, added: string): Row {
  const result = tool(sequence, path, added, { name: "patch" });
  if (result.Tool === null) throw new Error("Missing Patch result.");
  return {
    ...result,
    Tool: {
      ...result.Tool,
      Presentation: {
        ...presentation("patch", path),
        PatchPresentation: {
          Variant: "changes",
          InvalidInput: null,
          Files: [
            {
              Path: { Absolute: `/workspace/${path}`, Relative: path },
              Added: 1,
              Removed: 0,
              Operations: [
                {
                  Kind: "update",
                  Source: null,
                  Deletion: null,
                  Groups: [{ Lines: [{ Kind: "added", Content: added }] }],
                },
              ],
            },
          ],
        },
      },
    },
  };
}

function reasoning(sequence: number, summary: string): Row {
  return {
    ...row(sequence),
    Kind: "reasoning_trace",
    User: null,
    ReasoningTrace: { StepID: stepID, Text: summary, CompactText: summary },
  };
}

function mountedChat(
  entries: readonly Row[],
  configure?: Parameters<typeof sessionWithPrompts>[0],
  {
    olderCursor = null,
    height = 600,
    measureObservedHeight,
  }: Readonly<{
    olderCursor?: number | null;
    height?: number;
    measureObservedHeight?: Parameters<typeof installVirtualizedScrollGeometry>[1];
  }> = {},
) {
  const restoreFrame = installAnimationFrameTestSupport();
  const geometry = installVirtualizedScrollGeometry(height, measureObservedHeight);
  const page = { ...transcriptPage(olderCursor), entries };
  const chat = sessionWithPrompts(
    (services) => {
      vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(page);
      configure?.(services);
    },
    { kind: "session", ...target },
    <ChromeSurface />,
  );
  onTestFinished(() => {
    chat.unmount();
    geometry.restore();
    restoreFrame();
  });
  let sequence = 0;
  const send = async (...events: readonly Event[]) => {
    await act(async () => {
      for (const event of events) handler(chat).onEvent(event);
    });
    sequence = Math.max(sequence, ...events.map((event) => event.sequence));
  };
  const hydrate = async (overrides: Partial<ReturnType<typeof hydration>> = {}) => {
    await waitFor(() => {
      expect(chat.handlers).toHaveLength(1);
      expect(chat.services.api.chat.getTranscriptPage).toHaveBeenCalledWith(target);
    });
    await act(async () => {
      handler(chat).onEvent({
        kind: "hydration",
        sequence: ++sequence,
        payload: {
          ...hydration(),
          TailSegment: { Entries: entries, OlderCursor: olderCursor, HasMoreAbove: olderCursor !== null },
          ...overrides,
        },
      });
    });
    const list = screen.queryByRole("list");
    if (list !== null)
      act(() => {
        geometry.resize(list, height);
      });
  };
  return { chat, hydrate, send, geometry };
}

function handler(chat: Chat) {
  const current = chat.handlers.at(-1);
  if (current === undefined) throw new Error("Expected an open transcript observation.");
  return current;
}

async function setCompact(user: User, enabled: boolean, chrome = screen.getByTestId(chromeID)) {
  const button = await within(chrome).findByRole("button", { pressed: !enabled });
  await user.click(button);
  expect(within(chrome).getByRole("button", { pressed: enabled })).toBeVisible();
}

function menuTrigger(chrome = screen.getByTestId(chromeID)) {
  const trigger = within(chrome)
    .getAllByRole("button")
    .find((button) => button.getAttribute("aria-haspopup") === "menu");
  if (trigger === undefined) throw new Error("Expected the transcript additions menu beside the toggle.");
  return trigger;
}

async function openOptions(user: User) {
  await user.click(menuTrigger());
  const options = await screen.findAllByRole("menuitemcheckbox");
  expect(options).toHaveLength(6);
  return options;
}

async function closeOptions(user: User) {
  if (screen.queryByRole("menu") !== null) await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("menu")).not.toBeInTheDocument());
}

function entry(marker: string) {
  return history()
    .getAllByRole("listitem")
    .find((item) => within(item).queryAllByText(marker).length > 0);
}

function expectOrder(...markers: string[]) {
  const displayed = history().getAllByRole("listitem");
  const indexes = markers.map((marker) => {
    const item = entry(marker);
    if (item === undefined) throw new Error(`Missing transcript fixture row: ${marker}`);
    return displayed.indexOf(item);
  });
  expect(indexes).toEqual([...new Set(indexes)].sort((a, b) => a - b));
}

async function choose(user: User, index: number, checked: boolean) {
  const options = await openOptions(user);
  const option = options[index];
  if (option === undefined) throw new Error(`Expected option ${String(index)}.`);
  expect(option).toHaveAttribute("aria-checked", String(!checked));
  await user.click(option);
  await closeOptions(user);
}

// Associate each checkbox with the data it admits, independently of display order or copy.
async function identifyOptions(user: User, probes: readonly string[]) {
  const options = await openOptions(user);
  for (const option of options) expect(option).toHaveAttribute("aria-checked", "false");
  await closeOptions(user);
  const indexes = new Map<string, number>();
  for (const index of options.keys()) {
    await choose(user, index, true);
    const visible = probes.filter((probe) => entry(probe) !== undefined);
    expect(visible.length).toBeLessThanOrEqual(1);
    for (const probe of visible) indexes.set(probe, index);
    await choose(user, index, false);
    for (const probe of probes) expect(history().queryByText(probe)).not.toBeInTheDocument();
  }
  expect(indexes.size).toBe(probes.length);
  return (probe: string) => {
    const index = indexes.get(probe);
    if (index === undefined) throw new Error(`No transcript option admitted ${probe}.`);
    return index;
  };
}

async function expandTool(user: User, marker: string, payload: string) {
  const item = entry(marker);
  if (item === undefined) throw new Error(`Expected a tool row for ${marker}.`);
  expect(within(item).queryByText(payload)).not.toBeInTheDocument();
  await user.click(within(item).getByRole("button", { name: appI18n.t("chat.toolRows.expand") }));
  expect(await within(item).findByText(payload)).toBeVisible();
}

function scroll(list: HTMLElement, offset: number, direction: "older" | "newer") {
  fireEvent.wheel(list, { deltaY: direction === "older" ? -100 : 100 });
  list.scrollTop = offset;
  fireEvent.scroll(list);
}

// Happy DOM supplies measurement sizes without laying out CSS. Apply the rendered
// translations and the measurements of normal-flow siblings to read a row's position.
function rowStart(list: HTMLElement, marker: string | HTMLElement) {
  const item = marker instanceof HTMLElement ? marker : entry(marker);
  if (!(item instanceof HTMLElement) || item.parentElement === null) {
    throw new Error("Cannot measure the transcript row.");
  }
  const translateY = (element: HTMLElement) => new window.DOMMatrixReadOnly(element.style.transform).m42;
  const parent = item.parentElement;
  if (parent === list.firstElementChild) return translateY(item);
  const siblings = Array.from(parent.children).slice(0, Array.from(parent.children).indexOf(item));
  const precedingHeight = siblings.reduce(
    (sum, preceding) =>
      sum +
      (preceding instanceof HTMLElement && preceding.style.transform === "" ? preceding.offsetHeight : 0),
    0,
  );
  return translateY(parent) + (item.style.transform === "" ? precedingHeight : translateY(item));
}

function rowTop(list: HTMLElement, marker: string | HTMLElement) {
  return rowStart(list, marker) - list.scrollTop;
}

async function settleLayout() {
  return act(async () => {
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() =>
        requestAnimationFrame(() => {
          resolve();
        }),
      );
    });
  });
}

function reduceMotion() {
  const root = document.documentElement;
  const previous = root.dataset.reducedMotion;
  root.dataset.reducedMotion = "true";
  onTestFinished(() => {
    if (previous === undefined) delete root.dataset.reducedMotion;
    else root.dataset.reducedMotion = previous;
  });
}

function measureOffsets(height: (element: HTMLElement) => number | undefined) {
  const originalHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  if (originalHeight?.get === undefined) throw new Error("Missing test height.");
  const geometry = installHTMLElementOffsetHeight(function () {
    return height(this) ?? Number(originalHeight.get?.call(this));
  });
  onTestFinished(() => {
    geometry.restore();
  });
}

function focusedElement() {
  return document.activeElement;
}

export {
  assistant,
  assistantDelta,
  assistantRows,
  choose,
  closeOptions,
  entry,
  expandTool,
  expectOrder,
  focusedElement,
  handler,
  history,
  identifyOptions,
  menuTrigger,
  measureOffsets,
  mountedChat,
  notice,
  reasoning,
  reduceMotion,
  reportPatch,
  rowStart,
  rowTop,
  scroll,
  setCompact,
  settleLayout,
  text,
  tool,
  toolCall,
  userRow,
  visibleAssistantRow,
  historicalQuestion,
  stepID,
};
export type { Chat, Row, User };
