import { expect, it } from "bun:test";

import { ToolPresentationKind } from "@/api";
import { committed } from "@/test-support/transcript-window";
import { resolveToolPresentation, type ToolPresentationStrings } from "./toolPresentation";
import type { TranscriptToolSlotItem } from "./toolSlotTypes";

const strings: ToolPresentationStrings = {
  backgrounded: "backgrounded",
  editFailed: "edit failed",
  exitCode: (code) => String(code),
  moreLines: (count) => String(count),
  patchFailed: "patch failed",
  searchedWeb: (query) => query,
  openedWebPage: (url) => url,
  foundInWebPage: (url, pattern) => `${url} ${pattern}`,
  webActivity: "web activity",
  searchingWeb: "searching",
  input: "Input",
  output: "Output",
  viewedImage: (path) => path,
  formatPath: (path) => path,
};

it("projects supplied Shell input before output while keeping Copy output-only", () => {
  const input = "  first line\nsecond line  ";
  const output = "process details\nterminal output";
  const saved = committed(1, {
    case: "tool",
    value: {
      toolName: "write_stdin",
      toolCallId: "stdin-call",
      text: output,
      presentation: {
        presentation: ToolPresentationKind.SHELL,
        renderBehavior: ToolPresentationKind.SHELL,
        command: "server-supplied target summary",
        compactText: "server-supplied target summary",
        shellInput: input,
      },
    },
  });
  const item: TranscriptToolSlotItem = {
    kind: "committed",
    locator: saved.locator,
    tool: saved.row.value,
  };

  const presentation = resolveToolPresentation(item, strings);
  if (presentation.kind !== "shell-input") throw new Error("Expected Shell input presentation.");
  expect(presentation.body.map(({ id }) => id)).toEqual(["input", "output"]);
  expect(presentation.body.map(({ content }) => content)).toEqual([input, output]);
  expect(presentation.copyPayload).toBe(output);
});
