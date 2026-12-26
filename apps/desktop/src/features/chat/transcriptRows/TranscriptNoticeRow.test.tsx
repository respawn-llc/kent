import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, expect, it } from "bun:test";

import { EntryVisibility, NoticeMessageType, NoticeReason, NoticeSeverity } from "@/api";
import { committed } from "@/test-support/transcript-window";
import { appI18n, initializeI18n } from "@/i18n";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";

import { TranscriptNoticeRow } from "./TranscriptNoticeRow";

beforeAll(initializeI18n);

it("gives the released preserved message a descriptive summary and keeps its saved text", async () => {
  const user = userEvent.setup();
  const detail = "Last user message before handoff\n\ncarry **this** forward";
  const row = committed(
    1,
    {
      case: "notice",
      value: {
        reason: NoticeReason.RUNTIME_DIAGNOSTIC,
        severity: NoticeSeverity.INFO,
        messageType: NoticeMessageType.COMPACTION_PRESERVED_USER_MESSAGE,
        diagnostic: { code: "manual_compaction_carryover", detail },
      },
    },
    { visibility: EntryVisibility.DETAIL },
  );
  const view = render(
    <TestAppProviders skipAnimations services={createTestServices([])}>
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  expect(view.container.textContent).toBe(appI18n.t("chatTranscript.notice.preservedUserMessage"));
  await user.click(screen.getByRole("button", { name: appI18n.t("app.expand") }));
  await waitFor(() => {
    expect(screen.getByText(detail, { normalizer: (text) => text })).toBeVisible();
  });
  await user.click(screen.getByRole("button", { name: appI18n.t("chatTranscript.copy") }));
  await waitFor(async () => {
    expect(await navigator.clipboard.readText()).toBe(detail);
  });
});

it.each(
  [
    [],
    ["Use the approved fixture.\n\n---\n\nCheck its output."],
    ["Use the approved fixture.", "Keep **this text** literal.\nCheck the final output."],
  ].map((instructions) => ({ instructions })),
)("shows a disclosure only for nonempty preserved instructions: $instructions", async ({ instructions }) => {
  const user = userEvent.setup();
  const row = committed(
    1,
    {
      case: "notice",
      value: {
        reason: NoticeReason.PRESERVED_INSTRUCTIONS,
        severity: NoticeSeverity.INFO,
        preservedInstructions: instructions,
      },
    },
    { visibility: EntryVisibility.ONGOING_COLLAPSED },
  );
  const view = render(
    <TestAppProviders skipAnimations services={createTestServices([])}>
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  if (instructions.length === 0) {
    expect(view.container).toBeEmptyDOMElement();
    return;
  }
  const summary = appI18n.t("chatTranscript.notice.preservedInstructions", { count: instructions.length });
  expect(screen.getByText(summary)).toBeVisible();
  expect(view.container.textContent).toBe(summary);
  await user.click(screen.getByRole("button", { name: appI18n.t("app.expand") }));
  const expanded = instructions.join("\n\n");
  await waitFor(() => {
    expect(view.container.textContent).toContain(expanded);
  });
  await user.click(screen.getByRole("button", { name: appI18n.t("chatTranscript.copy") }));
  await waitFor(async () => {
    expect(await navigator.clipboard.readText()).toBe(expanded);
  });
});

it("keeps the complete connection-switch warning visible without disclosure", async () => {
  const previous = "previous-connection-".repeat(50);
  const current = "replacement-connection-".repeat(50);
  const row = committed(
    1,
    {
      case: "notice",
      value: {
        reason: NoticeReason.CONNECTION_FALLBACK,
        severity: NoticeSeverity.WARNING,
        connectionFallback: { previousId: previous, currentId: current },
      },
    },
    { visibility: EntryVisibility.ONGOING },
  );
  const view = render(
    <TestAppProviders skipAnimations services={createTestServices([])}>
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  await waitFor(() => {
    expect(view.container.textContent).toBe(
      appI18n.t("chatTranscript.notice.connectionFallback", { previous, current }),
    );
  });
  expect(screen.queryByRole("button")).not.toBeInTheDocument();
});

it("collapses structured worktree summaries without touching model-visible details", async () => {
  const user = userEvent.setup();
  const cwd = "/Users/engineer/.kent/worktrees/project/803";
  const detail = `Model-visible context: ${cwd}`;
  const row = committed(
    1,
    {
      case: "notice",
      value: {
        reason: NoticeReason.RUNTIME_DIAGNOSTIC,
        severity: NoticeSeverity.INFO,
        messageType: NoticeMessageType.WORKTREE_MODE,
        diagnostic: { code: "context", detail: detail },
        worktree: {
          branch: "feature",
          effectiveCwd: cwd,
          worktreePath: cwd,
          workspaceRoot: "/Users/engineer/project",
        },
      },
    },
    { visibility: EntryVisibility.ONGOING_COLLAPSED },
  );
  render(
    <TestAppProviders
      skipAnimations
      services={createTestServices([], undefined, { homePath: "/Users/engineer", platform: "macos" })}
    >
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  expect(
    screen.getByText(
      appI18n.t("chatTranscript.notice.worktreeEnterCwd", {
        cwd: "~/.kent/worktrees/project/803",
        name: "feature",
      }),
    ),
  ).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: appI18n.t("app.expand") }));
  await waitFor(() => {
    expect(screen.getByText(detail)).toBeVisible();
  });
  await user.click(screen.getByRole("button", { name: appI18n.t("chatTranscript.copy") }));
  await waitFor(async () => {
    expect(await navigator.clipboard.readText()).toBe(detail);
  });
  expect(row.row.value.worktree?.effectiveCwd).toBe(cwd);
});

it.each(["runtime_diagnostic", "cache_warning"] as const)(
  "shows %s once and truncates display without truncating Copy",
  async (reason) => {
    const user = userEvent.setup();
    const detail = "x".repeat(650);
    const row = committed(
      1,
      {
        case: "notice",
        value: {
          reason: reason === "cache_warning" ? NoticeReason.CACHE_WARNING : NoticeReason.RUNTIME_DIAGNOSTIC,
          severity: reason === "cache_warning" ? NoticeSeverity.WARNING : NoticeSeverity.ERROR,
          diagnostic: { code: "failure", detail: detail },
        },
      },
      { visibility: EntryVisibility.ONGOING_COLLAPSED },
    );
    render(
      <TestAppProviders skipAnimations services={createTestServices([])}>
        <TranscriptNoticeRow row={row} />
      </TestAppProviders>,
    );
    await waitFor(() => {
      expect(screen.getAllByText(`${detail.slice(0, 600)}…`)).toHaveLength(1);
    });
    expect(screen.queryByRole("button", { name: appI18n.t("app.collapse") })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: appI18n.t("app.expand") })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: appI18n.t("chatTranscript.copy") })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: appI18n.t("chatTranscript.copy") }));
    expect(await navigator.clipboard.readText()).toBe(detail);
  },
);

it("keeps user shell output hidden until expanded and displays it as unparsed text", async () => {
  const services = createTestServices([]);
  const command = "echo '**literal**'";
  const fullText = `${command}\n**literal**\n<result>raw output</result>`;
  const row = committed(
    1,
    {
      case: "notice",
      value: {
        reason: NoticeReason.RUNTIME_DIAGNOSTIC,
        severity: NoticeSeverity.INFO,
        messageType: NoticeMessageType.USER_SHELL_COMMAND,
        compactLabel: command,
        condensedText: command,
        diagnostic: { code: "user_shell_command", detail: fullText },
      },
    },
    { visibility: EntryVisibility.ONGOING_COLLAPSED },
  );
  render(
    <TestAppProviders skipAnimations services={services}>
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  expect(screen.getByText(command)).toBeVisible();
  expect(screen.queryByText(fullText, { normalizer: (text) => text })).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: appI18n.t("app.expand") }));
  await waitFor(() => {
    expect(screen.getByText(fullText, { normalizer: (text) => text })).toBeVisible();
  });
  await userEvent.click(screen.getByRole("button", { name: appI18n.t("app.collapse") }));
  await waitFor(() => {
    expect(screen.queryByText(fullText, { normalizer: (text) => text })).not.toBeInTheDocument();
  });
});

it("shows a detail-visible Thinking update once without disclosure or actions", async () => {
  const services = createTestServices([]);
  const effort = "high";
  const row = committed(
    1,
    {
      case: "notice",
      value: { reason: NoticeReason.THINKING_UPDATE, severity: NoticeSeverity.INFO, thinkingEffort: effort },
    },
    { visibility: EntryVisibility.DETAIL },
  );
  const view = render(
    <TestAppProviders skipAnimations services={services}>
      <TranscriptNoticeRow row={row} />
    </TestAppProviders>,
  );
  await waitFor(() => {
    expect(view.container.textContent).toBe(appI18n.t("chatTranscript.notice.thinkingSet", { effort }));
  });
  expect(screen.queryByRole("button")).not.toBeInTheDocument();

  view.rerender(
    <TestAppProviders skipAnimations services={services}>
      <TranscriptNoticeRow row={{ ...row, visibility: EntryVisibility.HIDDEN }} />
    </TestAppProviders>,
  );
  expect(view.container).toBeEmptyDOMElement();
});
