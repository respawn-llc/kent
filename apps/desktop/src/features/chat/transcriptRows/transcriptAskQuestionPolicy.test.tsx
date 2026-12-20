import { ToolPresentationKind } from "@/api";
import { committed } from "@/test-support/transcript-window";
import { beforeAll, describe, expect, it } from "bun:test";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { initializeI18n, appI18n } from "@/i18n";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { TranscriptAskQuestionRow } from "./TranscriptAskQuestionRow";

import { askQuestionCopyText, type TranscriptTool } from "./transcriptAskQuestionPolicy";

beforeAll(initializeI18n);

describe("Chat Ask Question policy", () => {
  it("shows a completed question once with immutable radio selection and no collapse control", async () => {
    const row = question();
    render(
      <TestAppProviders services={createTestServices([])}>
        <TranscriptAskQuestionRow tool={row} />
      </TestAppProviders>,
    );
    expect(screen.getAllByText(row.presentation?.question ?? "")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: appI18n.t("app.collapse") })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: appI18n.t("app.expand") })).not.toBeInTheDocument();
    expect(screen.getByRole("radiogroup")).toBeVisible();
    const options = screen.getAllByRole("radio");
    expect(options).toHaveLength(2);
    expect(options[0]).not.toBeChecked();
    expect(options[1]).toBeChecked();
    for (const option of options) expect(option).toBeDisabled();
    await userEvent.click(screen.getByRole("radio", { name: "first" }));
    expect(options[0]).not.toBeChecked();
    expect(options[1]).toBeChecked();
    expect(screen.getByText("commentary")).toBeVisible();
  });

  it("shows failed questions and their suggestions without inventing an answer", async () => {
    const row = question(true, null, "diagnostic");
    render(
      <TestAppProviders services={createTestServices([])}>
        <TranscriptAskQuestionRow tool={row} />
      </TestAppProviders>,
    );
    expect(screen.getAllByText(row.presentation?.question ?? "")).toHaveLength(1);
    expect(await screen.findByText(row.text)).toBeVisible();
    for (const option of screen.getAllByRole("radio")) {
      expect(option).not.toBeChecked();
      expect(option).toBeDisabled();
    }
  });

  it("copies freeform, selected-option, and failed Question content in display order", () => {
    expect(copy(question(false, 2, "commentary"))).toBe("question\n\nsecond\n\ncommentary");
    expect(copy(question(false, null, "freeform"))).toBe("question\n\nfreeform");
    expect(copy(question(true, null, "failed Question"))).toBe("question\n\nfailed Question");
    const historical = question();
    expect(
      copy({ ...historical, text: "**stored answer**\nwithout structured facts", questionAnswer: undefined }),
    ).toBe("question\n\n**stored answer**\nwithout structured facts");
  });
});

function question(
  isError = false,
  selectedOptionNumber: number | null = 2,
  freeform: string | null = "commentary",
) {
  const row = committed(1, {
    case: "tool",
    value: {
      toolCallId: "question-call",
      toolName: "ask_question",
      isError,
      text: isError ? (freeform ?? "failed Question") : "answered",
      presentation: {
        presentation: ToolPresentationKind.ASK_QUESTION,
        renderBehavior: ToolPresentationKind.ASK_QUESTION,
        question: "question",
        suggestions: ["first", "second"],
        recommendedOptionIndex: 2,
      },
      questionAnswer: isError
        ? undefined
        : { selectedOptionNumber: selectedOptionNumber ?? undefined, freeform: freeform ?? undefined },
    },
  });
  return row.row.value;
}

function copy(tool: TranscriptTool) {
  if (tool.presentation === undefined) throw new Error("Expected Question presentation.");
  return askQuestionCopyText(tool, tool.presentation);
}
