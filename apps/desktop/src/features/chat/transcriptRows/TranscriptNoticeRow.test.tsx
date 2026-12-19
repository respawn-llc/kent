import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, expect, it } from "bun:test";
import type { ChatTranscriptCommittedRow } from "@/api";
import { appI18n, initializeI18n } from "@/i18n";
import { openCodeRefusalPageRoute, openCodeSwitchPageRoute } from "@/test-support/api";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { target as sessionTarget } from "@/test-support/chat-runtime";

import { TranscriptNoticeRow } from "./TranscriptNoticeRow";
import { TranscriptNoticeReviewerSlot } from "./TranscriptNoticeReviewerSlot";

beforeAll(initializeI18n);

it.each([
  ["different-connection", [0, 1, 4, 5]],
  ["different-window", [0, 1, 4, 5]],
  ["different-retry", [0, 1, 4, 5]],
  ["different-reset", [0, 1, 4, 5]],
  ["ordinary-throttle", [2, 3, 4, 5]],
] as const)(
  "carries OpenCode %s through Reviewer and notice, including the exhausted set",
  async (variant, affected) => {
    const sessionId = crypto.randomUUID();
    const goId = `go-${crypto.randomUUID()}`;
    const consoleId = `console-${crypto.randomUUID()}`;
    const readDisplayedRows = async (version: "baseline" | typeof variant) => {
      const services = createTestServices([
        openCodeRefusalPageRoute(
          sessionId,
          version === "different-connection" ? `renamed-${goId}` : goId,
          consoleId,
          version === "different-connection" ? "baseline" : version,
        ),
      ]);
      const page = await services.api.chat.getTranscriptPage({ ...sessionTarget, sessionID: sessionId });
      expect(page.entries.map((row) => row.Kind)).toEqual([
        "reviewer_error",
        "notice",
        "reviewer_error",
        "notice",
        "reviewer_error",
        "notice",
      ]);
      const view = render(
        <TestAppProviders skipAnimations services={services}>
          {page.entries.map((row) => (
            <article key={`${String(row.Locator.event_sequence)}:${String(row.Locator.row_ordinal)}`}>
              <TranscriptNoticeReviewerSlot row={row} />
            </article>
          ))}
        </TestAppProviders>,
      );
      try {
        return await waitFor(() => {
          const rows = screen.getAllByRole("article");
          expect(rows).toHaveLength(6);
          return rows.map((row) => {
            expect(row).toBeVisible();
            const value = row.textContent.trim();
            expect(value).toBeTruthy();
            return value;
          });
        });
      } finally {
        view.unmount();
      }
    };
    const baseline = await readDisplayedRows("baseline");
    const changed = await readDisplayedRows(variant);
    expect(changed.flatMap((text, index) => (text === baseline[index] ? [] : [index]))).toEqual([
      ...affected,
    ]);
  },
);

it("keeps the complete connection-switch warning visible without disclosure", async () => {
  const previous = "previous-connection-".repeat(50);
  const current = "replacement-connection-".repeat(50);
  const row = {
    Visibility: "ongoing",
    Integrity: 0,
    Kind: "notice",
    Locator: { event_sequence: 1, row_ordinal: 1 },
    User: null,
    Assistant: null,
    ToolCall: null,
    Tool: null,
    ReasoningTrace: null,
    Notice: {
      Reason: "connection_fallback",
      Severity: "warning",
      ConnectionFallback: { previous_id: previous, current_id: current },
    },
    ReviewerFeedback: null,
    ReviewerError: null,
  } satisfies ChatTranscriptCommittedRow;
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

it("shows OpenCode credit exhaustion on the visible connection switch notice", async () => {
  const sessionId = crypto.randomUUID();
  const previous = "fixturegosubscription";
  const current = "fixtureconsolebalance";
  const services = createTestServices([openCodeSwitchPageRoute(sessionId, previous, current)]);
  const page = await services.api.chat.getTranscriptPage({ ...sessionTarget, sessionID: sessionId });
  render(
    <TestAppProviders skipAnimations services={services}>
      {page.entries.map((row) => (
        <article key={String(row.Locator.event_sequence)}>
          <TranscriptNoticeRow row={row} />
        </article>
      ))}
    </TestAppProviders>,
  );
  const segmenter = new Intl.Segmenter(undefined, { granularity: "word" });
  const [unqualified, quota, credit] = await waitFor(() => {
    const articles = screen.getAllByRole("article");
    expect(articles).toHaveLength(3);
    return articles.map((article) => {
      expect(article).toBeVisible();
      const text = article.innerText.trim();
      const words = Array.from(segmenter.segment(text), ({ segment }) => segment);
      expect(words).toContain(previous);
      expect(words).toContain(current);
      return text;
    });
  });
  expect(credit).not.toBe(unqualified);
  expect(credit).not.toBe(quota);
});

it("collapses structured worktree summaries without touching model-visible details", async () => {
  const user = userEvent.setup();
  const cwd = "/Users/engineer/.kent/worktrees/project/803";
  const detail = `Model-visible context: ${cwd}`;
  const row = {
    Visibility: "ongoing_collapsed",
    Integrity: 0,
    Kind: "notice",
    Locator: { event_sequence: 1, row_ordinal: 1 },
    User: null,
    Assistant: null,
    ToolCall: null,
    Tool: null,
    ReasoningTrace: null,
    ReviewerFeedback: null,
    ReviewerError: null,
    Notice: {
      Reason: "runtime_diagnostic",
      Severity: "info",
      MessageType: "worktree_mode",
      Diagnostic: { Code: "context", Detail: detail },
      Worktree: {
        Branch: "feature",
        EffectiveCwd: cwd,
        WorktreePath: cwd,
        WorkspaceRoot: "/Users/engineer/project",
      },
    },
  } satisfies ChatTranscriptCommittedRow;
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
  expect(row.Notice.Worktree.EffectiveCwd).toBe(cwd);
});

it.each(["runtime_diagnostic", "cache_warning"] as const)(
  "shows %s once and truncates display without truncating Copy",
  async (reason) => {
    const user = userEvent.setup();
    const detail = "x".repeat(650);
    const row = {
      Visibility: "ongoing_collapsed",
      Integrity: 0,
      Kind: "notice",
      Locator: { event_sequence: 1, row_ordinal: 1 },
      User: null,
      Assistant: null,
      ToolCall: null,
      Tool: null,
      ReasoningTrace: null,
      ReviewerFeedback: null,
      ReviewerError: null,
      Notice: {
        Reason: reason,
        Severity: reason === "cache_warning" ? "warning" : "error",
        Diagnostic: { Code: "failure", Detail: detail },
      },
    } satisfies ChatTranscriptCommittedRow;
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
  const row = {
    Visibility: "ongoing_collapsed",
    Integrity: 0,
    Kind: "notice",
    Locator: { event_sequence: 1, row_ordinal: 1 },
    User: null,
    Assistant: null,
    ToolCall: null,
    Tool: null,
    ReasoningTrace: null,
    Notice: {
      Reason: "runtime_diagnostic",
      Severity: "info",
      MessageType: "user_shell_command",
      CompactLabel: command,
      CondensedText: command,
      Diagnostic: { Code: "user_shell_command", Detail: fullText },
    },
    ReviewerFeedback: null,
    ReviewerError: null,
  } satisfies ChatTranscriptCommittedRow;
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
  const row = {
    Visibility: "detail",
    Integrity: 0,
    Kind: "notice",
    Locator: { event_sequence: 1, row_ordinal: 1 },
    User: null,
    Assistant: null,
    ToolCall: null,
    Tool: null,
    ReasoningTrace: null,
    Notice: { Reason: "thinking_update", Severity: "info", ThinkingEffort: effort },
    ReviewerFeedback: null,
    ReviewerError: null,
  } satisfies ChatTranscriptCommittedRow;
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
      <TranscriptNoticeRow row={{ ...row, Visibility: "hidden" }} />
    </TestAppProviders>,
  );
  expect(view.container).toBeEmptyDOMElement();
});
