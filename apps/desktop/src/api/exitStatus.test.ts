import { expect, it } from "bun:test";
import { create, decode, encode } from "@app/server-api-contract";
import * as T from "@app/server-api-contract/gen/kent/api/transcript/tool_presentation_pb";
import * as R from "@app/server-api-contract/gen/kent/api/transcript/transcript_pb";
import { transcriptHydrationPayload } from "@/test-support/chat-runtime";
import { committedTranscriptRow } from "./chatTranscriptRows";
import { transcriptMessage, transcriptPage } from "./chatTranscript";
import { ContractError } from "./errors";

it.each([-1n, 0n, 255n, 2147483648n, 3221225477n, 4294967295n])(
  "preserves background notice and activity exit status %s",
  (exitCode) => {
    const id = "123e4567-e89b-42d3-a456-426614174000";
    const row = create(R.CommittedRowSchema, {
      visibility: R.EntryVisibility.ONGOING,
      integrity: R.RowIntegrity.VALID,
      locator: { eventSequence: 1n, rowOrdinal: 1 },
      row: {
        case: "notice",
        value: {
          reason: R.NoticeReason.RUNTIME_DIAGNOSTIC,
          severity: R.NoticeSeverity.INFO,
          messageType: R.NoticeMessageType.BACKGROUND_NOTICE,
          diagnostic: { code: "background_completion", detail: "completed" },
          background: { activityId: id, processId: "process-status", exitCode },
        },
      },
    });
    const delivered = committedTranscriptRow(
      decode(R.CommittedRowSchema, encode(R.CommittedRowSchema, row)),
    ).row;
    expect(delivered.case === "notice" ? delivered.value.background?.exitCode : undefined).toBe(exitCode);
    const message = create(R.MessageSchema, {
      sequence: 2n,
      event: {
        payload: {
          case: "backgroundActivity",
          value: {
            activityId: id,
            processId: "process-status",
            ownerStepId: id,
            lifecycle: R.BackgroundLifecycle.COMPLETED,
            command: "child",
            workdir: "/tmp",
            exitCode,
          },
        },
      },
    });
    const adapted = transcriptMessage(decode(R.MessageSchema, encode(R.MessageSchema, message)), "session-1");
    expect(adapted.kind).toBe("background_activity");
    if (adapted.kind === "background_activity") {
      expect(adapted.payload.ExitCode).toBe(Number(exitCode));
    }
  },
);

const sessionID = "123e4567-e89b-42d3-a456-426614174000";

function shellDeliveries(shellExitCode: bigint | undefined) {
  const presentation = create(T.ToolPresentationSchema, {
    presentation: T.ToolPresentationKind.SHELL,
    renderBehavior: T.ToolPresentationKind.SHELL,
    isShell: true,
    shellExitCode,
  });
  const tool = create(R.ToolStartSchema, {
    stepId: sessionID,
    toolName: "exec_command",
    toolCallId: "shell",
    presentation,
  });
  const row = create(R.CommittedRowSchema, {
    visibility: R.EntryVisibility.ONGOING,
    integrity: R.RowIntegrity.VALID,
    locator: { eventSequence: 1n, rowOrdinal: 1 },
    row: {
      case: "tool",
      value: { stepId: sessionID, toolName: tool.toolName, toolCallId: tool.toolCallId, presentation },
    },
  });
  const hydration = transcriptHydrationPayload(sessionID);
  if (hydration.tailSegment === undefined) throw new Error("Missing hydration fixture tail.");
  hydration.tailSegment.entries.push(row);
  const activeHydration = transcriptHydrationPayload(sessionID);
  activeHydration.inFlightTools.push(tool);
  const message = (payload: R.Event["payload"]) => {
    const input = create(R.MessageSchema, {
      sequence: payload.case === "hydration" ? 1n : 2n,
      event: { payload },
    });
    const decoded = decode(R.MessageSchema, encode(R.MessageSchema, input));
    return () => transcriptMessage(decoded, sessionID);
  };
  const page = create(R.PageSchema, { sessionId: sessionID, entries: [row] });
  const decodedPage = decode(R.PageSchema, encode(R.PageSchema, page));
  return {
    page: () => transcriptPage(decodedPage, sessionID),
    committed: message({ case: "committedRow", value: row }),
    start: message({ case: "toolStart", value: tool }),
    hydrate: message({ case: "hydration", value: hydration }),
    hydrateActive: message({ case: "hydration", value: activeHydration }),
  };
}

it.each([undefined, -1n, 0n, 255n, 2147483648n, 3221225477n, 4294967295n])(
  "preserves shell exit status %s in paged, committed, and active tools",
  (code) => {
    const delivery = shellDeliveries(code);
    expectShellRow(delivery.page().entries[0]?.row, code);
    const committed = delivery.committed();
    if (committed.kind !== "committed_row") throw new Error("Missing committed shell row.");
    expectShellRow(committed.payload.row, code);
    expectShellStart(delivery.start(), delivery.hydrateActive(), code);
    const hydration = delivery.hydrate();
    if (hydration.kind !== "hydration") throw new Error("Missing shell hydration.");
    expectShellRow(hydration.payload.TailSegment.Entries[0]?.row, code);
  },
);

function expectShellStart(
  start: ReturnType<typeof transcriptMessage>,
  hydration: ReturnType<typeof transcriptMessage>,
  code: bigint | undefined,
) {
  if (start.kind !== "tool_start" || start.payload.presentation === undefined) {
    throw new Error("Missing shell tool start.");
  }
  expect(start.payload.presentation.shellExitCode).toBe(code);
  if (hydration.kind !== "hydration") throw new Error("Missing shell hydration.");
  const active = hydration.payload.InFlightTools[0]?.presentation;
  if (active === undefined) throw new Error("Missing hydrated shell tool start.");
  expect(active.shellExitCode).toBe(code);
}

function expectShellRow(row: R.CommittedRowValid["row"] | undefined, code: bigint | undefined) {
  if (row?.case !== "tool" || row.value.presentation === undefined) {
    throw new Error("Missing shell transcript payload.");
  }
  expect(row.value.presentation.shellExitCode).toBe(code);
}

it("rejects shell statuses outside the exact desktop integer range at the receiving seam", () => {
  for (const receive of Object.values(shellDeliveries(9_007_199_254_740_992n))) {
    expect(receive).toThrow(ContractError);
  }
});
