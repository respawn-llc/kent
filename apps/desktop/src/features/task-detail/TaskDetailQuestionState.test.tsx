import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type ComponentProps, useState } from "react";
import { flushSync } from "react-dom";
import { I18nextProvider } from "react-i18next";
import { beforeAll, beforeEach, describe, expect, it, mock, onTestFinished, vi } from "bun:test";

import type { PendingAsk, QuestionAnswerInput, QuestionAttentionItem } from "@/api";
import { appI18n, initializeI18n } from "@/i18n";
import { createTestServices } from "@/test-support/app-services";
import type { QuestionFormView as QuestionFormViewComponent } from "./TaskDetailQuestionFormView";

type QuestionAnswerMutation = ComponentProps<typeof QuestionFormViewComponent>["answerQuestion"];
type FixtureQuestionAttention = QuestionAttentionItem &
  Readonly<{
    questionID: string;
    recommendedOptionIndex: number | null;
    sessionID: string;
    suggestions: readonly string[];
  }>;
type FixtureApprovalAttention = FixtureQuestionAttention &
  Readonly<{ question: Extract<QuestionAttentionItem["question"], { kind: "approval" }> }>;

let questionAnswerMutation: QuestionAnswerMutation;
let listPendingAsks: (sessionID: string) => Promise<readonly PendingAsk[]>;
let speechPhase: "idle" | "preparing" | "recording" | "transcribing" = "idle";
let finishSpeech: (write: (text: string) => void) => Promise<boolean> = async () => false;

const shortcutServices = createTestServices([], undefined, { platform: "macos" });
const actualAppFacade = await import("@/app-facade");
const { AppServicesProvider } = actualAppFacade;
await mock.module("@/app-facade", () => ({
  ...actualAppFacade,
  queryKeys: {
    ...actualAppFacade.queryKeys,
    pendingAsks: (sessionID: string | null) => ["pending-asks", sessionID],
  },
  useAppServices: () => ({
    ...shortcutServices,
    api: { listPendingAsks },
  }),
}));

await mock.module("@/shared/speech-input", () => ({
  useSpeechField: (binding: { onChange: (text: string) => void }) => ({
    control: undefined,
    busy: speechPhase !== "idle",
    phase: speechPhase,
    finish: async () => finishSpeech(binding.onChange),
  }),
}));
await mock.module("./TaskDetailSpeech", () => ({
  useTaskSpeech: () => ({ questionDraft: () => ({ read: () => null, write: () => undefined }) }),
}));
const { QuestionBox } = await import("./TaskDetailQuestionForm");
const { QuestionFormView } = await import("./TaskDetailQuestionFormView");
const {
  anchorQuestionSelection,
  emptyQuestionSelection,
  questionPresentation,
  withApprovalQuestionDecision,
  withOrdinaryQuestionOption,
} = await import("./TaskDetailQuestionState");

beforeAll(async () => {
  await initializeI18n();
});

beforeEach(() => {
  speechPhase = "idle";
  finishSpeech = async () => false;
});

describe("question number shortcuts", () => {
  it("selects an option without submitting, focuses commentary, and submits with Enter", async () => {
    const attention = ordinaryAttention(["one", "two"], 1);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    const editor = screen.getByRole("textbox");
    positionQuestionForm(editor);

    const user = userEvent.setup({ delay: null });
    await user.keyboard("2");
    expect(screen.getAllByRole("radio")[1]?.getAttribute("aria-checked")).toBe("true");
    expect(editor).toHaveFocus();
    expect(inputs).toHaveLength(0);
    await user.keyboard("120");
    expect(editor).toHaveValue("120");
    expect(screen.getAllByRole("radio")[1]).toBeChecked();
    await user.keyboard("{Enter}");
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      selectedOptionNumber: 2,
      freeformAnswer: "120",
    });
  });

  it.each(["0", "3"])("selects Neither with %s and requires commentary before Enter submits", async (key) => {
    const attention = ordinaryAttention(["one", "two"], 1);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    const editor = screen.getByRole("textbox");
    positionQuestionForm(editor);
    const user = userEvent.setup({ delay: null });
    await user.keyboard(key);
    expect(screen.getAllByRole("radio")[2]).toBeChecked();
    expect(editor).toHaveFocus();
    await user.keyboard("{Enter}");
    expect(inputs).toHaveLength(0);
    await user.keyboard("alternative{Enter}");
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      selectedOptionNumber: null,
      freeformAnswer: "alternative",
    });
  });

  it("selects Approval decisions by number without offering a zero alias", async () => {
    const attention = approvalAttention(["allow_once", "deny", "allow_session"]);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    const editor = screen.getByRole("textbox");
    positionQuestionForm(editor);
    const user = userEvent.setup({ delay: null });
    await user.keyboard("0");
    expect(screen.getAllByRole("radio")).toHaveLength(3);
    expect(screen.getAllByRole("radio")[0]).toBeChecked();
    expect(editor).not.toHaveFocus();
    await user.keyboard("2");
    expect(screen.getAllByRole("radio")[1]).toBeChecked();
    expect(editor).toHaveFocus();
    await user.keyboard("{Enter}");
    expect(inputs).toHaveLength(0);
    await user.keyboard("reason{Enter}");
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({ kind: "approval", decision: "deny", commentary: "reason" });
  });
});

describe("question recording submission", () => {
  it("submits commentary with Enter and keeps Shift+Enter as a newline", async () => {
    const attention = ordinaryAttention(["one"], 1);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    const user = userEvent.setup({ delay: null });
    const editor = screen.getByRole("textbox");
    await user.type(editor, "first{Shift>}{Enter}{/Shift}second");
    expect(editor).toHaveValue("first\nsecond");
    expect(inputs).toHaveLength(0);
    await user.keyboard("{Enter}");
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      selectedOptionNumber: 1,
      freeformAnswer: "first\nsecond",
    });
  });

  it.each(["ordinary", "approval"] as const)(
    "finishes recording before submitting the transcribed %s answer",
    async (kind) => {
      speechPhase = "recording";
      const finished = deferred<boolean>();
      finishSpeech = async (write) => {
        const success = await finished.promise;
        if (success)
          flushSync(() => {
            write("recorded answer");
          });
        return success;
      };
      const attention = kind === "ordinary" ? ordinaryAttention([], null) : approvalAttention(["deny"]);
      const presentation = questionPresentation(attention);
      const inputs: QuestionAnswerInput[] = [];
      renderQuestionForm(
        attention,
        presentation,
        anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
        recordingQuestionAnswerMutation(inputs),
      );
      const user = userEvent.setup({ delay: null });
      const submit = screen.getByRole("button");
      expect(submit).toBeEnabled();
      await user.click(submit);
      expect(inputs).toHaveLength(0);
      finished.resolve(true);
      await waitFor(() => {
        expect(inputs).toHaveLength(1);
      });
      expect(inputs[0]).toMatchObject(
        kind === "ordinary"
          ? { kind, freeformAnswer: "recorded answer" }
          : { kind, decision: "deny", commentary: "recorded answer" },
      );
    },
  );

  it("does not submit a selected answer when transcription fails", async () => {
    speechPhase = "recording";
    const finish = vi.fn(async () => false);
    finishSpeech = finish;
    const attention = ordinaryAttention(["one"], 1);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    await userEvent.setup({ delay: null }).click(screen.getByRole("button"));
    expect(finish).toHaveBeenCalledTimes(1);
    expect(inputs).toHaveLength(0);
  });

  it.each(["preparing", "transcribing"] as const)("keeps Submit disabled while %s", (phase) => {
    speechPhase = phase;
    const attention = ordinaryAttention(["one"], 1);
    const presentation = questionPresentation(attention);
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation([]),
    );
    expect(screen.getByRole("button")).toBeDisabled();
  });

  it("does not submit an empty answer after a successful recording no-op", async () => {
    speechPhase = "recording";
    const finish = vi.fn(async () => true);
    finishSpeech = finish;
    const attention = ordinaryAttention([], null);
    const inputs: QuestionAnswerInput[] = [];
    renderQuestionForm(
      attention,
      questionPresentation(attention),
      emptyQuestionSelection(),
      recordingQuestionAnswerMutation(inputs),
    );
    await userEvent.setup({ delay: null }).click(screen.getByRole("button"));
    expect(finish).toHaveBeenCalledTimes(1);
    expect(inputs).toHaveLength(0);
  });

  it.each(["{Enter}", "{Meta>}{Enter}{/Meta}"])(
    "finishes recording before submitting with %s",
    async (key) => {
      speechPhase = "recording";
      const finish = vi.fn(async (write: (text: string) => void) => {
        flushSync(() => {
          write("spoken commentary");
        });
        return true;
      });
      finishSpeech = finish;
      const attention = ordinaryAttention(["one"], 1);
      const presentation = questionPresentation(attention);
      const inputs: QuestionAnswerInput[] = [];
      renderQuestionForm(
        attention,
        presentation,
        anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
        recordingQuestionAnswerMutation(inputs),
      );
      const user = userEvent.setup({ delay: null });
      await user.click(screen.getByRole("textbox"));
      await user.keyboard(key);
      await waitFor(() => {
        expect(inputs).toHaveLength(1);
      });
      expect(finish).toHaveBeenCalledTimes(1);
      expect(inputs[0]).toMatchObject({
        kind: "ordinary",
        selectedOptionNumber: 1,
        freeformAnswer: "spoken commentary",
      });
    },
  );

  it("does not submit after the question form closes during transcription", async () => {
    speechPhase = "recording";
    const finished = deferred<boolean>();
    const started = deferred<boolean>();
    finishSpeech = async () => {
      started.resolve(true);
      return finished.promise;
    };
    const attention = ordinaryAttention(["one"], 1);
    const presentation = questionPresentation(attention);
    const inputs: QuestionAnswerInput[] = [];
    const view = renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation(inputs),
    );
    await userEvent.setup({ delay: null }).click(screen.getByRole("button"));
    await started.promise;
    view.unmount();
    await act(async () => {
      finished.resolve(true);
      await finished.promise;
    });
    expect(inputs).toHaveLength(0);
  });

  it("does not submit a replacement question while transcription finishes", async () => {
    speechPhase = "recording";
    const finished = deferred<boolean>();
    finishSpeech = async () => finished.promise;
    const attention = ordinaryAttention(["one"], 1);
    const presentation = questionPresentation(attention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = recordingQuestionAnswerMutation(inputs);
    const view = renderQuestionForm(attention, presentation, selection, answerQuestion);
    await userEvent.setup({ delay: null }).click(screen.getByRole("button"));
    const replacement = {
      ...attention,
      id: "replacement-attention",
      question: { ...attention.question, toolCallID: "replacement-question" },
    };
    view.rerender(
      questionFormTree(replacement, questionPresentation(replacement), selection, answerQuestion),
    );
    await act(async () => {
      finished.resolve(true);
      await finished.promise;
    });
    expect(inputs).toHaveLength(0);
  });
});

describe("questionPresentation", () => {
  it("anchors the valid recommendation and falls back to option one for absent metadata", () => {
    expect(
      anchorQuestionSelection(
        emptyQuestionSelection(),
        questionPresentation(ordinaryAttention(["one", "two"], 2)).defaultSelection,
      ),
    ).toMatchObject({
      provenance: "anchored-default",
      selectedOption: 2,
    });

    expect(
      anchorQuestionSelection(
        emptyQuestionSelection(),
        questionPresentation(ordinaryAttention(["one", "two"], null)).defaultSelection,
      ),
    ).toMatchObject({
      provenance: "anchored-default",
      selectedOption: 1,
    });
  });

  it("anchors a complete freeform-only Question without pending-ask hydration", () => {
    const attention = ordinaryAttention([], null);
    const uninitialized = emptyQuestionSelection();
    const presentation = questionPresentation(attention);
    expect(anchorQuestionSelection(uninitialized, presentation.defaultSelection)).toMatchObject({
      provenance: "anchored-default",
      selectedOption: null,
    });
  });

  it("does not hydrate a complete freeform-only prompt from pending asks", async () => {
    await expectCompleteAttentionDoesNotLookupPendingAsks(ordinaryAttention([], null));
  });

  it("does not look up pending asks when attention already supplies options", async () => {
    await expectCompleteAttentionDoesNotLookupPendingAsks(ordinaryAttention(["one", "two"], 2));
  });

  it("anchors a settled freeform-only question without an option", () => {
    const attention = ordinaryAttention([], null);
    expect(
      anchorQuestionSelection(emptyQuestionSelection(), questionPresentation(attention).defaultSelection),
    ).toMatchObject({
      provenance: "anchored-default",
      selectedOption: null,
    });
  });

  it("submits the displayed anchored option without a radio change", async () => {
    const attention = ordinaryAttention(["one", "two"], 2);
    const presentation = questionPresentation(attention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = {
      submit(input: QuestionAnswerInput): void {
        inputs.push(input);
      },
    } satisfies QuestionAnswerMutation;
    const user = userEvent.setup({ delay: null });

    renderQuestionForm(attention, presentation, selection, answerQuestion);

    const radios = screen.getAllByRole("radio");
    expect(radios[1]).toBeChecked();
    await user.click(screen.getByRole("button"));
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      selectedOptionNumber: 2,
    });
  });

  it("activates an option but not Streamdown link descendants", async () => {
    const open = vi.spyOn(shortcutServices.nativeBridge.links, "openExternal").mockResolvedValue();
    onTestFinished(() => {
      open.mockRestore();
    });
    const attention = ordinaryAttention(["ordinary option", "[safe](https://example.com)"], null);
    const presentation = questionPresentation(attention);
    const user = userEvent.setup({ delay: null });

    renderQuestionForm(
      attention,
      presentation,
      emptyQuestionSelection(),
      recordingQuestionAnswerMutation([]),
    );

    const plainOption = screen.getByRole("radio", { name: "ordinary option" });
    await user.click(plainOption);
    expect(plainOption).toBeChecked();

    await user.click(screen.getByRole("link", { name: "safe" }));
    expect(screen.getAllByRole("radio")[1]).not.toBeChecked();
    expect(open).toHaveBeenCalledWith("https://example.com/");
  });

  it.each([null])("submits option one when recommendation metadata is %s", async (recommendation) => {
    const attention = ordinaryAttention(["one", "two"], recommendation);
    const presentation = questionPresentation(attention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = recordingQuestionAnswerMutation(inputs);
    const user = userEvent.setup({ delay: null });

    renderQuestionForm(attention, presentation, selection, answerQuestion);

    expect(screen.getAllByRole("radio")[0]).toBeChecked();
    await user.click(screen.getByRole("button"));
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      selectedOptionNumber: 1,
    });
  });

  it("submits a settled freeform-only answer without an option", async () => {
    const attention = ordinaryAttention([], null);
    const presentation = questionPresentation(attention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = recordingQuestionAnswerMutation(inputs);
    const user = userEvent.setup({ delay: null });

    renderQuestionForm(attention, presentation, selection, answerQuestion);

    expect(screen.queryByRole("radio")).not.toBeInTheDocument();
    await user.type(screen.getByRole("textbox"), "freeform");
    await user.click(screen.getByRole("button"));
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
    });
    expect(inputs[0]).toMatchObject({
      kind: "ordinary",
      freeformAnswer: "freeform",
      selectedOptionNumber: null,
    });
  });

  it("anchors reordered approval decisions to allow once or the first decision", () => {
    expect(
      anchorQuestionSelection(
        emptyQuestionSelection(),
        questionPresentation(approvalAttention(["deny", "allow_session", "allow_once"])).defaultSelection,
      ),
    ).toMatchObject({
      approvalDecision: "allow_once",
      provenance: "anchored-default",
    });
    expect(
      anchorQuestionSelection(
        emptyQuestionSelection(),
        questionPresentation(approvalAttention(["allow_session", "deny"])).defaultSelection,
      ),
    ).toMatchObject({
      approvalDecision: "allow_session",
      provenance: "anchored-default",
    });
  });

  it("does not rederive an anchored or explicit choice on refresh", () => {
    const ordinarySelection = anchorQuestionSelection(
      emptyQuestionSelection(),
      questionPresentation(ordinaryAttention(["one", "two", "three"], 2)).defaultSelection,
    );
    const refreshedOrdinary = questionPresentation(
      ordinaryAttention(["three", "one", "two"], 1),
    ).defaultSelection;
    expect(anchorQuestionSelection(ordinarySelection, refreshedOrdinary)).toBe(ordinarySelection);
    expect(
      anchorQuestionSelection(withOrdinaryQuestionOption(ordinarySelection, 3), refreshedOrdinary),
    ).toMatchObject({
      provenance: "explicit",
      selectedOption: 3,
    });

    const approvalSelection = anchorQuestionSelection(
      emptyQuestionSelection(),
      questionPresentation(approvalAttention(["deny", "allow_session", "allow_once"])).defaultSelection,
    );
    const refreshedApproval = questionPresentation(
      approvalAttention(["deny", "allow_once", "allow_session"]),
    ).defaultSelection;
    expect(anchorQuestionSelection(approvalSelection, refreshedApproval)).toBe(approvalSelection);
    expect(
      anchorQuestionSelection(withApprovalQuestionDecision(approvalSelection, "deny"), refreshedApproval),
    ).toMatchObject({
      approvalDecision: "deny",
      provenance: "explicit",
    });
  });

  it("renders typed Approval targets verbatim before controls", () => {
    const approval = approvalAttention(["allow_once", "deny"]);
    const attention = {
      ...approval,
      question: {
        ...approval.question,
        question: null,
        accessTargets: [
          { requestedPath: "/alias/a", resolvedPath: "/real/file" },
          { requestedPath: "/alias/b", resolvedPath: "/real/file" },
          { requestedPath: "/real/other", resolvedPath: "/real/other" },
        ],
      },
    };
    const presentation = questionPresentation(attention);
    renderQuestionForm(
      attention,
      presentation,
      anchorQuestionSelection(emptyQuestionSelection(), presentation.defaultSelection),
      recordingQuestionAnswerMutation([]),
    );

    const intro = screen.getByText(appI18n.t("task.accessApprovalIntro", { count: 3 }));
    const aliasA = screen.getByText("- /alias/a → /real/file");
    const aliasB = screen.getByText("- /alias/b → /real/file");
    const realOther = screen.getByText("- /real/other");
    const finalQuestion = screen.getByText(appI18n.t("task.accessApprovalQuestion"));
    const firstControl = screen.getAllByRole("radio")[0];
    if (firstControl === undefined) {
      throw new Error("Approval controls are required");
    }
    expect(intro.compareDocumentPosition(aliasA) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(aliasA.compareDocumentPosition(aliasB) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(aliasB.compareDocumentPosition(realOther) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(realOther.compareDocumentPosition(finalQuestion) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(finalQuestion.compareDocumentPosition(firstControl) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(
      0,
    );
  });

  it("retains an ordinary anchored choice across refresh and repeated submissions", async () => {
    const initialAttention = ordinaryAttention(["one", "two", "three"], 2);
    const initialPresentation = questionPresentation(initialAttention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), initialPresentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = recordingQuestionAnswerMutation(inputs);
    const user = userEvent.setup({ delay: null });
    const view = renderQuestionForm(initialAttention, initialPresentation, selection, answerQuestion);

    await user.type(screen.getByRole("textbox"), "commentary");
    const refreshedAttention = ordinaryAttention(["three", "one", "two"], 1);
    view.rerender(
      questionFormTree(
        refreshedAttention,
        questionPresentation(refreshedAttention),
        selection,
        answerQuestion,
      ),
    );
    expect(screen.getAllByRole("radio")[1]).toBeChecked();

    const submit = screen.getByRole("button");
    await user.click(submit);
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
      expect(submit).toBeEnabled();
    });

    const retriedAttention = ordinaryAttention(["two", "three", "one"], 3);
    view.rerender(
      questionFormTree(retriedAttention, questionPresentation(retriedAttention), selection, answerQuestion),
    );
    expect(screen.getAllByRole("radio")[1]).toBeChecked();
    await user.click(submit);
    await waitFor(() => {
      expect(inputs).toHaveLength(2);
    });

    const firstAnswer = inputs[0];
    const secondAnswer = inputs[1];
    if (firstAnswer === undefined || secondAnswer === undefined) {
      throw new Error("Expected both Question answers.");
    }
    expect(firstAnswer).toMatchObject({
      freeformAnswer: "commentary",
      kind: "ordinary",
      selectedOptionNumber: 2,
    });
    expect(secondAnswer).toMatchObject({
      freeformAnswer: "commentary",
      kind: "ordinary",
      selectedOptionNumber: 2,
    });
  });

  it("preserves an Approval selection while updating commentary between deliberate submissions", async () => {
    const initialAttention = approvalAttention(["deny", "allow_session", "allow_once"]);
    const initialPresentation = questionPresentation(initialAttention);
    const selection = anchorQuestionSelection(emptyQuestionSelection(), initialPresentation.defaultSelection);
    const inputs: QuestionAnswerInput[] = [];
    const answerQuestion = recordingQuestionAnswerMutation(inputs);
    const user = userEvent.setup({ delay: null });
    const view = renderQuestionForm(initialAttention, initialPresentation, selection, answerQuestion);

    expect(screen.getAllByRole("radio")[2]).toBeChecked();
    await user.type(screen.getByRole("textbox"), "commentary");
    const refreshedAttention = approvalAttention(["allow_once", "deny", "allow_session"]);
    view.rerender(
      questionFormTree(
        refreshedAttention,
        questionPresentation(refreshedAttention),
        selection,
        answerQuestion,
      ),
    );
    expect(screen.getAllByRole("radio")[0]).toBeChecked();

    const submit = screen.getByRole("button");
    await user.click(submit);
    await waitFor(() => {
      expect(inputs).toHaveLength(1);
      expect(submit).toBeEnabled();
    });
    await user.type(screen.getByRole("textbox"), " after first");

    const retriedAttention = approvalAttention(["deny", "allow_once", "allow_session"]);
    view.rerender(
      questionFormTree(retriedAttention, questionPresentation(retriedAttention), selection, answerQuestion),
    );
    expect(screen.getAllByRole("radio")[1]).toBeChecked();
    await user.click(submit);
    await waitFor(() => {
      expect(inputs).toHaveLength(2);
      expect(submit).toBeEnabled();
    });
    await user.type(screen.getByRole("textbox"), " after second");
    await user.click(submit);
    await waitFor(() => {
      expect(inputs).toHaveLength(3);
    });

    expect(inputs.map((input) => (input.kind === "approval" ? input.commentary : null))).toEqual([
      "commentary",
      "commentary after first",
      "commentary after first after second",
    ]);
  });
});

function positionQuestionForm(editor: HTMLElement): void {
  if (!(editor instanceof HTMLTextAreaElement)) throw new Error("Expected Question commentary editor");
  const form = editor.form;
  if (form === null) throw new Error("Expected Question form");
  Object.defineProperty(form, "getBoundingClientRect", {
    configurable: true,
    value: () => new DOMRect(0, 20, 300, 200),
  });
}

async function expectCompleteAttentionDoesNotLookupPendingAsks(
  attention: FixtureQuestionAttention,
): Promise<void> {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
        staleTime: 4_000,
      },
    },
  });
  const lookup = deferred<readonly PendingAsk[]>();
  const requestedSessionIDs: string[] = [];
  listPendingAsks = async (sessionID) => {
    requestedSessionIDs.push(sessionID);
    return lookup.promise;
  };
  questionAnswerMutation = recordingQuestionAnswerMutation([]);

  const view = render(
    questionBoxTree(attention, queryClient, () => {
      return;
    }),
  );
  try {
    if (attention.question.kind === "ordinary" && attention.question.suggestions.length > 0) {
      await waitFor(() => {
        expect(screen.getAllByRole("radio")[1]).toBeChecked();
      });
    } else {
      expect(screen.queryByRole("radio")).toBeNull();
      expect(screen.getByRole("textbox")).toBeInTheDocument();
    }
    await waitFor(() => {
      expect(queryClient.isFetching()).toBe(0);
    });
    expect(requestedSessionIDs).toEqual([]);
  } finally {
    lookup.resolve([]);
    view.unmount();
    queryClient.clear();
  }
}

function deferred<T>(): Readonly<{
  promise: Promise<T>;
  resolve(value: T): void;
}> {
  let resolve: ((value: T) => void) | null = null;
  const promise = new Promise<T>((nextResolve) => {
    resolve = nextResolve;
  });
  return {
    promise,
    resolve(value): void {
      resolve?.(value);
    },
  };
}

function ordinaryAttention(
  suggestions: readonly string[],
  recommendedOptionIndex: number | null,
): FixtureQuestionAttention {
  return {
    questionID: "ask-1",
    id: "attention-1",
    kind: "question",
    occurredAt: 0,
    projectID: "project-1",
    question: {
      toolCallID: "ask-1",
      sessionID: "33333333-3333-4333-8333-333333333333",
      stepID: "22222222-2222-4222-8222-222222222222",
      question: "Choose an option",
      createdAt: "2026-11-08T00:00:00.000Z",
      kind: "ordinary",
      recommendedOptionIndex,
      suggestions,
    },
    recommendedOptionIndex,
    currentNode: {
      effectiveAssignee: null,
      effectiveThinking: null,
      nodeID: "node-1",
      transitionBranchKey: null,
      sessionID: "33333333-3333-4333-8333-333333333333",
    },
    sessionID: "33333333-3333-4333-8333-333333333333",
    sessionName: "Session one",
    suggestions,
    taskID: "00000000-0000-4000-8000-000000000001",
    taskShortID: "TASK-1",
    taskTitle: "Task",
    workflowID: "11111111-1111-4111-8111-111111111111",
  };
}

function approvalAttention(
  decisions: readonly ("allow_once" | "allow_session" | "deny")[],
): FixtureApprovalAttention {
  return {
    ...ordinaryAttention([], null),
    question: {
      toolCallID: "ask-1",
      sessionID: "33333333-3333-4333-8333-333333333333",
      stepID: "22222222-2222-4222-8222-222222222222",
      question: "Choose an option",
      createdAt: "2026-11-08T00:00:00.000Z",
      approvalDecisions: decisions,
      accessTargets: [],
      kind: "approval",
    },
  };
}

function QuestionFormHarness({
  answerQuestion,
  attention,
  initialSelection,
  presentation,
}: Readonly<{
  answerQuestion: QuestionAnswerMutation;
  attention: QuestionAttentionItem;
  initialSelection: ReturnType<typeof emptyQuestionSelection>;
  presentation: ReturnType<typeof questionPresentation>;
}>) {
  const [selection, setSelection] = useState(initialSelection);
  return (
    <QuestionFormView
      answerQuestion={answerQuestion}
      attention={attention}
      onSelectionStateChange={setSelection}
      presentation={presentation}
      selectionState={selection}
    />
  );
}

function recordingQuestionAnswerMutation(inputs: QuestionAnswerInput[]): QuestionAnswerMutation {
  return {
    submit(input: QuestionAnswerInput): void {
      inputs.push(input);
    },
  };
}

function renderQuestionForm(
  attention: QuestionAttentionItem,
  presentation: ReturnType<typeof questionPresentation>,
  selection: ReturnType<typeof emptyQuestionSelection>,
  answerQuestion: QuestionAnswerMutation,
): ReturnType<typeof render> {
  return render(questionFormTree(attention, presentation, selection, answerQuestion));
}

function questionFormTree(
  attention: QuestionAttentionItem,
  presentation: ReturnType<typeof questionPresentation>,
  selection: ReturnType<typeof emptyQuestionSelection>,
  answerQuestion: QuestionAnswerMutation,
) {
  return (
    <I18nextProvider i18n={appI18n}>
      <AppServicesProvider services={shortcutServices}>
        <QuestionFormHarness
          answerQuestion={answerQuestion}
          attention={attention}
          initialSelection={selection}
          presentation={presentation}
        />
      </AppServicesProvider>
    </I18nextProvider>
  );
}

function questionBoxTree(
  attention: QuestionAttentionItem,
  queryClient: QueryClient,
  onSelectionChange: (selection: ReturnType<typeof emptyQuestionSelection>) => void,
) {
  return (
    <I18nextProvider i18n={appI18n}>
      <QueryClientProvider client={queryClient}>
        <AppServicesProvider services={shortcutServices}>
          <QuestionBoxHarness attention={attention} onSelectionChange={onSelectionChange} />
        </AppServicesProvider>
      </QueryClientProvider>
    </I18nextProvider>
  );
}

function QuestionBoxHarness({
  attention,
  onSelectionChange,
}: Readonly<{
  attention: QuestionAttentionItem;
  onSelectionChange: (selection: ReturnType<typeof emptyQuestionSelection>) => void;
}>) {
  const [selection, setSelection] = useState(emptyQuestionSelection());
  return (
    <QuestionBox
      attention={attention}
      answerQuestion={questionAnswerMutation}
      onSelectionStateChange={(nextSelection) => {
        setSelection(nextSelection);
        onSelectionChange(nextSelection);
      }}
      selectionState={selection}
    />
  );
}
