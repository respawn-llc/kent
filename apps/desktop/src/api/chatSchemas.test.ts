import { describe, expect, it } from "bun:test";
import { create, decode, encode } from "@app/server-api-contract";
import { toBinary } from "@bufbuild/protobuf";
import * as T from "@app/server-api-contract/gen/kent/api/transcript/transcript_pb";
import {
  PatchChangedLineKind,
  PatchFileChangeSchema,
  ToolPresentationKind,
  ToolRenderKind,
  ToolShellDialect,
} from "@app/server-api-contract/gen/kent/api/transcript/tool_presentation_pb";
import { committedTranscriptRow } from "./chatTranscriptRows";
import { timestampMillis } from "./clientTime";

const stepId = "123e4567-e89b-42d3-a456-426614174000";

it("accepts absent shell dialect and rejects an explicitly unspecified dialect when receiving a tool start", () => {
  const schema = T.ToolStartSchema;
  const tool = (shellDialect?: ToolShellDialect) =>
    create(schema, {
      stepId,
      toolCallId: "shell-call",
      toolName: "exec_command",
      presentation: {
        presentation: ToolPresentationKind.SHELL,
        renderBehavior: ToolPresentationKind.SHELL,
        isShell: true,
        renderHint: { kind: ToolRenderKind.SHELL, shellDialect },
      },
    });
  const absent = decode(schema, toBinary(schema, tool()));
  expect(absent.presentation?.renderHint?.shellDialect).toBeUndefined();
  const present = decode(schema, toBinary(schema, tool(ToolShellDialect.POSIX)));
  expect(present.presentation?.renderHint?.shellDialect).toBe(ToolShellDialect.POSIX);
  const invalid = toBinary(schema, tool(ToolShellDialect.UNSPECIFIED));
  expect(() => decode(schema, invalid)).toThrow();
});

it("preserves server removed-count presence independently of pending deletion", () => {
  for (const pending of [false, true]) {
    for (const removed of [undefined, 3]) {
      const file = create(PatchFileChangeSchema, {
        path: { absolute: "/workspace/a", relative: "a" },
        added: 7,
        ...(removed === undefined ? {} : { removed }),
        operations: [
          pending
            ? { operation: { case: "delete", value: { id: { hunkOrdinal: 0 } } } }
            : { operation: { case: "update", value: {} } },
        ],
      });
      const received = decode(PatchFileChangeSchema, encode(PatchFileChangeSchema, file));
      expect(received.added).toBe(7);
      expect(received.removed).toBe(removed);
    }
  }
});

it("preserves the typed Workspaces notice through the generated contract and Chat adaptation", () => {
  const detail = "Workspace context";
  const row = create(T.CommittedRowSchema, {
    visibility: T.EntryVisibility.DETAIL,
    integrity: T.RowIntegrity.VALID,
    locator: { eventSequence: 1n, rowOrdinal: 1 },
    row: {
      case: "notice",
      value: {
        reason: T.NoticeReason.RUNTIME_DIAGNOSTIC,
        severity: T.NoticeSeverity.INFO,
        messageType: T.NoticeMessageType.WORKSPACES,
        diagnostic: { code: "workspaces", detail },
      },
    },
  });

  const adapted = committedTranscriptRow(decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)));
  expect(adapted.visibility).toBe(T.EntryVisibility.DETAIL);
  expect(notice(adapted)?.messageType).toBe(T.NoticeMessageType.WORKSPACES);
  expect(notice(adapted)?.diagnostic?.detail).toBe(detail);
});

describe("committed Thinking notices", () => {
  it("preserves the selected effort on a detail-visible configuration row", () => {
    const row = committedTranscriptRow(
      decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, thinkingRow("high"))),
    );
    expect(row.visibility).toBe(T.EntryVisibility.DETAIL);
    expect(notice(row)?.thinkingEffort).toBe("high");
  });

  it("rejects Thinking notices without a nonblank selected effort", () => {
    for (const effort of ["", " \t\n", undefined]) {
      expect(() => encode(T.CommittedRowSchema, thinkingRow(effort))).toThrow();
    }
  });

  it("rejects Thinking effort on other notice reasons", () => {
    const notice = create(T.NoticeRowSchema, {
      reason: T.NoticeReason.LEGACY_UNTYPED_NOTICE,
      severity: T.NoticeSeverity.INFO,
      legacyText: "notice",
    });
    expect(() => encode(T.NoticeRowSchema, notice)).not.toThrow();
    notice.thinkingEffort = "high";
    expect(() => encode(T.NoticeRowSchema, notice)).toThrow();
  });

  it.each([
    { severity: T.NoticeSeverity.WARNING },
    { severity: T.NoticeSeverity.ERROR },
    { messageType: T.NoticeMessageType.HEADLESS_MODE },
    { legacyText: "notice" },
    { cacheWarning: { scope: "session", reason: "cache", visibility: T.EntryVisibility.DETAIL } },
    { compaction: { count: 1 } },
    { toolOutputRepair: { kind: "fresh_resource", count: 1 } },
    { providerModelMismatch: { requestedModel: "requested", servedModel: "served" } },
    { background: { activityId: "activity", processId: "process" } },
  ])("rejects competing Thinking notice facts: %o", (payload) => {
    const notice = create(T.NoticeRowSchema, {
      reason: T.NoticeReason.THINKING_UPDATE,
      severity: T.NoticeSeverity.INFO,
      thinkingEffort: "high",
      ...payload,
    });
    expect(() => encode(T.NoticeRowSchema, notice)).toThrow();
  });
});

function thinkingRow(effort: string | undefined) {
  return create(T.CommittedRowSchema, {
    visibility: T.EntryVisibility.DETAIL,
    integrity: T.RowIntegrity.VALID,
    locator: { eventSequence: 1n, rowOrdinal: 1 },
    row: {
      case: "notice",
      value: {
        reason: T.NoticeReason.THINKING_UPDATE,
        severity: T.NoticeSeverity.INFO,
        ...(effort === undefined ? {} : { thinkingEffort: effort }),
      },
    },
  });
}

it("carries hosted search facts through the generated boundary and Chat adaptation", () => {
  for (const webSearch of [
    undefined,
    {
      action: { case: "search" as const, value: { queries: ["first", "second"] } },
      results: [{ kind: T.WebSearchResultKind.IMAGE, destination: "https://example.com/image" }],
      sources: ["https://example.com", "https://example.com"],
    },
  ]) {
    const row = create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.ONGOING_COLLAPSED,
      integrity: T.RowIntegrity.VALID,
      locator: { eventSequence: 1n, rowOrdinal: 1 },
      row: {
        case: "tool",
        value: {
          toolCallId: "search-1",
          toolName: "provider-display-name",
          presentation: {
            presentation: ToolPresentationKind.WEB_SEARCH,
            renderBehavior: ToolPresentationKind.DEFAULT,
          },
          webSearch,
        },
      },
    });
    const adapted = committedTranscriptRow(decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)));
    expect(tool(adapted)?.presentation?.presentation).toBe(ToolPresentationKind.WEB_SEARCH);
    if (webSearch === undefined) expect(tool(adapted)?.webSearch).toBeUndefined();
    else expect(tool(adapted)?.webSearch).toMatchObject(webSearch);
  }
});

describe("committed Ask Question rows", () => {
  it("preserves typed answers and absent or one-based recommendations", () => {
    for (const recommendedOptionIndex of [undefined, 1, 2]) {
      const row = askQuestionRow({
        recommendedOptionIndex,
        questionAnswer: { selectedOptionNumber: 2, freeform: "keep the split" },
      });
      const product = committedTranscriptRow(decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)));
      expect(tool(product)?.questionAnswer).toMatchObject({
        selectedOptionNumber: 2,
        freeform: "keep the split",
      });
      expect(tool(product)?.presentation?.recommendedOptionIndex).toBe(recommendedOptionIndex);
    }
  });

  it("preserves a stored successful Question without typed answer facts", () => {
    const row = decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, askQuestionRow({})));
    expect(tool(committedTranscriptRow(row))?.questionAnswer).toBeUndefined();
  });

  it("preserves unknown fields and rejects undeclared enum values", () => {
    const row = askQuestionRow({});
    const unknown = new Uint8Array([0xb8, 0x3e, 17]);
    const known = encode(T.CommittedRowSchema, row);
    const wire = new Uint8Array([...known, ...unknown]);
    expect(encode(T.CommittedRowSchema, decode(T.CommittedRowSchema, wire))).toEqual(wire);
    const invalidEnum = new Uint8Array([...known, 0x08, 0x7f]);
    expect(() => decode(T.CommittedRowSchema, invalidEnum)).toThrow();
  });

  it("preserves absent tool identities on malformed history while requiring them on valid rows", () => {
    const row = create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.DETAIL,
      integrity: T.RowIntegrity.RECOVERABLE_MALFORMED,
      locator: { eventSequence: 1n, rowOrdinal: 1 },
      row: { case: "tool", value: { text: "retained output" } },
    });
    expect(
      tool(committedTranscriptRow(decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)))),
    ).toMatchObject({
      text: "retained output",
    });
    row.integrity = T.RowIntegrity.VALID;
    expect(() => encode(T.CommittedRowSchema, row)).toThrow();
  });

  it("rejects recommendations outside the offered option range", () => {
    for (const recommendedOptionIndex of [-1, 0, 3]) {
      expect(() =>
        encode(
          T.CommittedRowSchema,
          askQuestionRow({
            recommendedOptionIndex,
            questionAnswer: { freeform: "answer" },
          }),
        ),
      ).toThrow();
    }
  });

  it("requires nonblank failure detail for failed Questions", () => {
    for (const text of ["canceled", " canceled "])
      expect(() => encode(T.CommittedRowSchema, askQuestionRow({ isError: true, text }))).not.toThrow();
    for (const text of ["", " \t\n"])
      expect(() => encode(T.CommittedRowSchema, askQuestionRow({ isError: true, text }))).toThrow();
  });

  it("preserves zero elapsed time and historical commit instants without conflating absence", () => {
    const base = {
      visibility: T.EntryVisibility.ONGOING,
      integrity: T.RowIntegrity.VALID,
      locator: { eventSequence: 1n, rowOrdinal: 1 },
    };
    for (const [seconds, nanos] of [
      [-1n, 0],
      [0n, 0],
      [1n, 123_456_789],
    ] as const) {
      const row = create(T.CommittedRowSchema, {
        ...base,
        row: { case: "user", value: { text: "hello", committedAt: { seconds, nanos } } },
      });
      const delivered = committedTranscriptRow(
        decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)),
      ).row;
      if (delivered.case !== "user" || delivered.value.committedAt === undefined)
        throw new Error("Missing User time.");
      expect(delivered.value.committedAt).toMatchObject({ seconds, nanos });
    }
    const trace = create(T.CommittedRowSchema, {
      ...base,
      row: {
        case: "reasoningTrace",
        value: { stepId, compactText: "thought", text: "full thought", duration: { seconds: 0n, nanos: 0 } },
      },
    });
    const delivered = committedTranscriptRow(
      decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, trace)),
    ).row;
    if (delivered.case !== "reasoningTrace" || delivered.value.duration === undefined)
      throw new Error("Missing Reasoning duration.");
    expect(timestampMillis(delivered.value.duration)).toBe(0);
    expect(delivered.value).toMatchObject({ text: "full thought", compactText: "thought" });
  });

  it("preserves structured patch lines, pending deletion identity, and displayed content", () => {
    const row = create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.ONGOING_COLLAPSED,
      integrity: T.RowIntegrity.VALID,
      locator: { eventSequence: 2n, rowOrdinal: 1 },
      row: {
        case: "tool",
        value: {
          toolCallId: "patch-call",
          toolName: "patch",
          text: "",
          resultSummary: "Two files",
          condensedText: "patch summary",
          presentation: {
            presentation: ToolPresentationKind.DEFAULT,
            renderBehavior: ToolPresentationKind.DEFAULT,
            compactText: "Update files",
            patchPresentation: {
              presentation: {
                case: "changes",
                value: {
                  files: [
                    {
                      path: { absolute: "/workspace/a", relative: "a" },
                      added: 1,
                      removed: 0,
                      operations: [
                        {
                          operation: {
                            case: "add",
                            value: {
                              groups: [{ lines: [{ kind: PatchChangedLineKind.ADDED, content: "" }] }],
                            },
                          },
                        },
                      ],
                    },
                    {
                      path: { absolute: "/workspace/b", relative: "b" },
                      added: 0,
                      operations: [{ operation: { case: "delete", value: { id: { hunkOrdinal: 0 } } } }],
                    },
                  ],
                },
              },
            },
          },
        },
      },
    });
    const product = committedTranscriptRow(decode(T.CommittedRowSchema, encode(T.CommittedRowSchema, row)));
    const received = tool(product);
    expect(received).toMatchObject({ text: "", resultSummary: "Two files", condensedText: "patch summary" });
    const patch = received?.presentation?.patchPresentation?.presentation;
    if (patch?.case !== "changes") throw new Error("Missing patch changes.");
    expect(patch.value.files).toMatchObject([
      {
        added: 1,
        removed: 0,
        operations: [
          {
            operation: {
              case: "add",
              value: { groups: [{ lines: [{ kind: PatchChangedLineKind.ADDED, content: "" }] }] },
            },
          },
        ],
      },
      { added: 0, operations: [{ operation: { case: "delete", value: { id: { hunkOrdinal: 0 } } } }] },
    ]);
    expect(patch.value.files[1]?.removed).toBeUndefined();
  });
});

function askQuestionRow(input: {
  isError?: boolean;
  text?: string;
  recommendedOptionIndex?: number | undefined;
  questionAnswer?: { selectedOptionNumber?: number; freeform?: string };
}) {
  return create(T.CommittedRowSchema, {
    visibility: T.EntryVisibility.ONGOING_COLLAPSED,
    integrity: T.RowIntegrity.VALID,
    locator: { eventSequence: 1n, rowOrdinal: 1 },
    row: {
      case: "tool",
      value: {
        stepId,
        toolCallId: "call-question",
        toolName: "ask_question",
        text: input.text ?? "answered",
        isError: input.isError ?? false,
        ...(input.questionAnswer === undefined ? {} : { questionAnswer: input.questionAnswer }),
        presentation: {
          presentation: ToolPresentationKind.ASK_QUESTION,
          renderBehavior: ToolPresentationKind.ASK_QUESTION,
          question: "Which option?",
          suggestions: ["first", "second"],
          ...(input.recommendedOptionIndex === undefined
            ? {}
            : { recommendedOptionIndex: input.recommendedOptionIndex }),
        },
      },
    },
  });
}

function notice({ row }: ReturnType<typeof committedTranscriptRow>) {
  return row.case === "notice" ? row.value : undefined;
}

function tool({ row }: ReturnType<typeof committedTranscriptRow>) {
  return row.case === "tool" ? row.value : undefined;
}
