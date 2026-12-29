import { beforeAll, expect, it, vi } from "bun:test";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { ToolPresentationKind } from "@/api";
import { appI18n, initializeI18n } from "@/i18n";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { committed } from "@/test-support/transcript-window";
import { TranscriptToolSlot } from "./TranscriptToolSlot";
import type { TranscriptToolSlotItem } from "./toolSlotTypes";

beforeAll(initializeI18n);

function shellInputItem(input: string | undefined, output: string): TranscriptToolSlotItem {
  const summary = "server-supplied target summary";
  const saved = committed(1, {
    case: "tool",
    value: {
      toolName: "write_stdin",
      toolCallId: "stdin-call",
      text: output,
      presentation: {
        presentation: ToolPresentationKind.SHELL,
        renderBehavior: ToolPresentationKind.SHELL,
        isShell: true,
        command: summary,
        compactText: summary,
        shellSessionId: 12n,
        shellPollMs: input === undefined ? 0n : undefined,
        shellInput: input,
      },
    },
  });
  return { kind: "committed", locator: saved.locator, tool: saved.row.value };
}

it("shows exact Shell input before output and copies the complete result only", async () => {
  const user = userEvent.setup({ delay: null });
  const input = "  first line\nsecond line  ";
  const output = "process id: 12\nwall time: 1s\nterminal output";
  const copiedValues: string[] = [];
  const writeText = vi.fn(async (value: string) => {
    copiedValues.push(value);
  });
  const baseServices = createTestServices([]);
  const nativeBridge = {
    ...baseServices.nativeBridge,
    capabilities: {
      ...baseServices.nativeBridge.capabilities,
      clipboard: { ...baseServices.nativeBridge.capabilities.clipboard, writeText: true },
    },
    clipboard: { ...baseServices.nativeBridge.clipboard, writeText },
  };
  const services = { ...baseServices, nativeBridge };
  render(
    <TestAppProviders services={services} skipAnimations>
      <TranscriptToolSlot
        item={shellInputItem(input, output)}
        target={{ projectID: "project", sessionID: "session" }}
        effectiveWorkdir={null}
      />
    </TestAppProviders>,
  );

  expect(
    screen.getByText(appI18n.t("chat.toolRows.sentToShell", { id: "12", input }), {
      normalizer: (value) => value,
    }),
  ).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.toolRows.expand") }));
  const exactText = (value: string) => value;
  expect(screen.getByText(appI18n.t("chat.toolRows.input"))).toBeInTheDocument();
  expect(screen.getByText(appI18n.t("chat.toolRows.output"))).toBeInTheDocument();
  const inputText = screen.getByText(input, { exact: true, normalizer: exactText });
  const outputText = screen.getByText(output, { exact: true, normalizer: exactText });
  expect(inputText).toBeInTheDocument();
  expect(outputText).toBeInTheDocument();
  expect(inputText.compareDocumentPosition(outputText) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);

  await user.click(screen.getByRole("button", { name: appI18n.t("chat.toolRows.copy") }));
  await waitFor(() => {
    expect(writeText).toHaveBeenCalledWith(output);
  });
  expect(copiedValues).toEqual([output]);
});

it("omits the Input section for a Shell poll", async () => {
  const user = userEvent.setup({ delay: null });
  render(
    <TestAppProviders services={createTestServices([])} skipAnimations>
      <TranscriptToolSlot
        item={shellInputItem(undefined, "poll output")}
        target={{ projectID: "project", sessionID: "session" }}
        effectiveWorkdir={null}
      />
    </TestAppProviders>,
  );

  expect(screen.getByText(appI18n.t("chat.toolRows.polledShell", { id: "12" }))).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.toolRows.expand") }));
  expect(screen.queryByText(appI18n.t("chat.toolRows.input"))).not.toBeInTheDocument();
  expect(screen.getByText(appI18n.t("chat.toolRows.output"))).toBeInTheDocument();
});

it("keeps whitespace-only Shell input in the Input section", async () => {
  const user = userEvent.setup({ delay: null });
  const input = " \t\n ";
  render(
    <TestAppProviders services={createTestServices([])} skipAnimations>
      <TranscriptToolSlot
        item={shellInputItem(input, "poll output")}
        target={{ projectID: "project", sessionID: "session" }}
        effectiveWorkdir={null}
      />
    </TestAppProviders>,
  );

  await user.click(screen.getByRole("button", { name: appI18n.t("chat.toolRows.expand") }));
  expect(screen.getByText(appI18n.t("chat.toolRows.input"))).toBeInTheDocument();
  expect(screen.getByText(input, { exact: true, normalizer: (value) => value })).toBeInTheDocument();
});
