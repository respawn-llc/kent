import { describe, expect, it } from "bun:test";

import { EntryVisibility, NoticeMessageType, NoticeReason, NoticeSeverity } from "@/api";
import { committed } from "@/test-support/transcript-window";

import { projectNotice as presentNotice } from "./transcriptNoticePolicy";

describe("Chat notice policy", () => {
  it("uses client prose for the Workspaces collapsed summary", () => {
    const policy = projectNotice(
      noticeRow({
        messageType: NoticeMessageType.WORKSPACES,
        compactLabel: "server label",
        condensedText: "server condensed text",
        diagnostic: { code: "workspaces", detail: "Workspace context" },
      }),
      prose,
    );
    expect(policy?.kind).toBe("disclosure");
    if (policy?.kind !== "disclosure") throw new Error("Expected Workspaces disclosure.");
    expect(policy.summary).toBe(prose.compact);
  });

  it("uses client prose for agent steer summaries and preserves the message body", () => {
    const detail = "message from the sending Session";
    const policy = projectNotice(
      noticeRow({
        messageType: NoticeMessageType.AGENT_STEER,
        compactLabel: "server label",
        diagnostic: { code: "agent_steer", detail: detail },
      }),
      prose,
    );
    expect(policy?.kind).toBe("disclosure");
    if (policy?.kind !== "disclosure") throw new Error("Expected agent steer disclosure.");
    expect(policy.summary).toBe(prose.compact);
    expect(policy.body).toEqual({ kind: "markdown", text: detail });
    expect(policy.copyText).toBe(detail);
  });

  it("keeps notice inclusion, source, and expansion decisions typed", () => {
    const cases: readonly (
      | Readonly<{ name: string; row: ReturnType<typeof noticeRow>; bodyKind: null }>
      | Readonly<{
          name: string;
          row: ReturnType<typeof noticeRow>;
          bodyKind: "markdown" | "plain_text";
          defaultExpanded: boolean;
        }>
    )[] = [
      { name: "hidden", row: noticeRow({ visibility: EntryVisibility.HIDDEN }), bodyKind: null },
      {
        name: "interruption",
        row: noticeRow({ messageType: NoticeMessageType.INTERRUPTION }),
        bodyKind: null,
      },
      {
        name: "reviewer status",
        row: noticeRow({ diagnostic: { code: "reviewer_status", detail: "status" } }),
        bodyKind: null,
      },
      {
        name: "empty known context",
        row: noticeRow({ messageType: NoticeMessageType.AGENTS_MD }),
        bodyKind: null,
      },
      {
        name: "worktree enter with structured facts",
        row: noticeRow({ messageType: NoticeMessageType.WORKTREE_MODE, worktree: worktreeFacts() }),
        bodyKind: "plain_text",
        defaultExpanded: false,
      },
      {
        name: "worktree exit with structured facts",
        row: noticeRow({ messageType: NoticeMessageType.WORKTREE_MODE_EXIT, worktree: worktreeFacts() }),
        bodyKind: "plain_text",
        defaultExpanded: false,
      },
      {
        name: "empty unknown context",
        row: noticeRow({
          visibility: EntryVisibility.DETAIL,
          reason: NoticeReason.RUNTIME_DIAGNOSTIC,
          messageType: NoticeMessageType.CUSTOM_TOOL_CALL_OUTPUT,
          diagnostic: { code: "custom_tool_call_output", detail: "empty developer message" },
        }),
        bodyKind: "plain_text",
        defaultExpanded: true,
      },
      {
        name: "runtime diagnostic",
        row: noticeRow({
          reason: NoticeReason.RUNTIME_DIAGNOSTIC,
          diagnostic: { code: "diagnostic", detail: "diagnostic detail" },
        }),
        bodyKind: "plain_text",
        defaultExpanded: false,
      },
      {
        name: "Markdown context",
        row: noticeRow({
          messageType: NoticeMessageType.AGENTS_MD,
          diagnostic: { code: "agents.md", detail: "Markdown context" },
        }),
        bodyKind: "markdown",
        defaultExpanded: false,
      },
      {
        name: "Workspaces context",
        row: noticeRow({
          messageType: NoticeMessageType.WORKSPACES,
          diagnostic: { code: "workspaces", detail: "Workspace context" },
        }),
        bodyKind: "markdown",
        defaultExpanded: false,
      },
      {
        name: "warning",
        row: noticeRow({ severity: NoticeSeverity.WARNING, legacyText: "warning detail" }),
        bodyKind: "plain_text",
        defaultExpanded: true,
      },
    ];

    for (const testCase of cases) {
      const policy = projectNotice(testCase.row, prose);
      if (testCase.bodyKind === null) {
        expect(policy, testCase.name).toBeNull();
        continue;
      }
      expect(policy, testCase.name).not.toBeNull();
      if (policy === null) throw new Error(`Expected notice policy for ${testCase.name}.`);
      if (policy.kind !== "disclosure") throw new Error(`Expected disclosure for ${testCase.name}.`);
      expect(policy.body.kind, testCase.name).toBe(testCase.bodyKind);
      expect(policy.defaultExpanded, testCase.name).toBe(testCase.defaultExpanded);
    }
  });

  it("renders compaction detail as Markdown and copies the complete detail", () => {
    const detail = "# Summary\n\n- preserve this";
    const policy = projectNotice(
      noticeRow({
        reason: NoticeReason.COMPACTION,
        messageType: NoticeMessageType.COMPACTION_SUMMARY,
        compaction: { count: 2, detail: detail },
      }),
      { expanded: detail, compact: "compaction 2", copyText: detail, sourcePath: null },
    );
    expect(policy).not.toBeNull();
    if (policy === null) throw new Error("Expected compaction policy.");
    if (policy.kind !== "disclosure") throw new Error("Expected compaction disclosure.");
    expect(policy.body).toEqual({ kind: "markdown", text: detail });
    expect(policy.copyText).toBe(detail);
    expect(policy.defaultExpanded).toBe(false);
  });
});

const prose = {
  expanded: "structured notice",
  copyText: "structured notice",
  sourcePath: null,
  compact: "localized notice",
};

it("collapses a structured source-path fallback without changing Copy or arbitrary context text", () => {
  const path = "/Users/engineer/AGENTS.md";
  const pathProse = { ...prose, sourcePath: "~/AGENTS.md", copyText: path };
  const sourceRow = noticeRow({ sourcePath: path, messageType: NoticeMessageType.AGENTS_MD });
  const sourcePolicy = projectNotice(sourceRow, pathProse);
  expect(sourcePolicy?.kind).toBe("disclosure");
  if (sourcePolicy?.kind !== "disclosure") throw new Error("Expected source-path disclosure.");
  expect(sourcePolicy.summary).toBe("~/AGENTS.md");
  expect(sourcePolicy.body.text).toBe("~/AGENTS.md");
  expect(sourcePolicy.copyText).toBe(path);

  const context = projectNotice(
    noticeRow({
      sourcePath: path,
      messageType: NoticeMessageType.AGENTS_MD,
      diagnostic: { code: "context", detail: path },
      compactLabel: path,
    }),
    pathProse,
  );
  if (context?.kind !== "disclosure") throw new Error("Expected context disclosure.");
  expect(context.summary).toBe(path);
  expect(context.body.text).toBe(path);
  expect(context.copyText).toBe(path);
});

type NoticeInit = Extract<Parameters<typeof committed>[1], { case: "notice" }>["value"];

function noticeRow({
  visibility = EntryVisibility.ONGOING,
  ...value
}: NoticeInit & { visibility?: EntryVisibility } = {}) {
  return committed(
    1,
    {
      case: "notice",
      value: { reason: NoticeReason.LEGACY_UNTYPED_NOTICE, severity: NoticeSeverity.INFO, ...value },
    },
    { visibility },
  );
}

function worktreeFacts() {
  return {
    branch: "feature",
    worktreePath: "/workspace/.worktrees/feature",
    workspaceRoot: "/workspace",
    effectiveCwd: "/workspace/.worktrees/feature",
  };
}

function projectNotice(row: ReturnType<typeof noticeRow>, prose: Parameters<typeof presentNotice>[2]) {
  return presentNotice(row.visibility, row.row.value, prose);
}
