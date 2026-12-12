import type { ChatTranscriptPage, ChatTranscriptPayloadByKind } from "@/api";
import { create, decode, encode } from "@app/server-api-contract";
import {
  CommittedRowSchema,
  EntryVisibility,
  RowIntegrity,
  type ReasoningTraceIdentityValid,
} from "@app/server-api-contract/gen/kent/api/transcript/transcript_pb";
export { readWireUser } from "./wireUser";

import type { TranscriptPageRequest, TranscriptWindow } from "@/app-facade";

type Committed = ChatTranscriptPayloadByKind["committed_row"];
type RowInit = NonNullable<Parameters<typeof create<typeof CommittedRowSchema>>[1]>;
type BranchInit = Exclude<NonNullable<RowInit["row"]>, { case: undefined }>;
type RowOf<Case extends Committed["row"]["case"]> = Committed & {
  row: Extract<Committed["row"], { case: Case }>;
};

export function providerReasoningIdentity(itemId: string, summaryIndex = 0n): ReasoningTraceIdentityValid {
  return {
    $typeName: "kent.api.transcript.ReasoningTraceIdentity",
    identity: {
      case: "provider",
      value: { $typeName: "kent.api.transcript.ProviderReasoningTraceIdentity", itemId, summaryIndex },
    },
  };
}

export function kentReasoningIdentity(value: string): ReasoningTraceIdentityValid {
  return {
    $typeName: "kent.api.transcript.ReasoningTraceIdentity",
    identity: { case: "kentTraceId", value },
  };
}

export function committed<const Branch extends BranchInit>(
  sequence: number,
  branch: Branch,
  options: Readonly<{ ordinal?: number; visibility?: EntryVisibility; integrity?: RowIntegrity }> = {},
): RowOf<Branch["case"]> {
  const value = create(CommittedRowSchema, {
    row: branch,
    locator: { eventSequence: BigInt(sequence), rowOrdinal: options.ordinal ?? 1 },
    visibility: options.visibility ?? EntryVisibility.ONGOING,
    integrity: options.integrity ?? RowIntegrity.VALID,
  });
  if (!isFixtureBranch<Branch["case"]>(value, branch.case)) throw new Error("Invalid committed row fixture.");
  return value;
}

function isFixtureBranch<Case extends BranchInit["case"]>(
  value: ReturnType<typeof create<typeof CommittedRowSchema>>,
  branch: Case,
): value is RowOf<Case> {
  return value.locator !== undefined && value.row.case === branch;
}

export function row(
  sequence: number,
  user: Extract<BranchInit, { case: "user" }>["value"] = {},
): RowOf<"user"> {
  return committed(sequence, { case: "user", value: { text: `Message ${String(sequence)}`, ...user } });
}

export function userWithUnknownField(sequence: number, value: number): RowOf<"user"> {
  const bytes = encode(CommittedRowSchema, row(sequence));
  const decoded = decode(CommittedRowSchema, new Uint8Array([...bytes, 0xa0, 0x06, value]));
  if (!isFixtureBranch(decoded, "user")) throw new Error("Expected committed User fixture.");
  return decoded;
}

export function page(
  entries: ChatTranscriptPage["entries"],
  olderCursor: number | null,
  newerCursor: number | null = null,
): ChatTranscriptPage {
  return {
    sessionID: "session",
    latestRollbackCandidate: null,
    entries,
    olderCursor,
    newerCursor,
    hasMoreAbove: olderCursor !== null,
    hasMoreBelow: newerCursor !== null,
  };
}

export function visit(window: TranscriptWindow, direction: "older" | "newer"): TranscriptPageRequest {
  const effect = window.dispatch({ kind: "edge-visit", direction, older: true, newer: true }).effects[0];
  if (effect?.kind !== "page-request") throw new Error("Expected a page request.");
  return effect.request;
}

export function sequences(window: TranscriptWindow): number[] {
  return window.snapshot.items.flatMap((item) =>
    "row" in item ? [Number(item.row.locator.eventSequence)] : [],
  );
}

export const idle: ChatTranscriptPayloadByKind["runtime_read_model_update"]["Activity"] = {
  State: "registered_idle",
  ActiveStep: null,
  Reviewer: "inactive",
  QueueAccepting: true,
};

export function hydration(
  entries: ChatTranscriptPage["entries"],
  count = 0,
  activity = idle,
  compaction: ChatTranscriptPayloadByKind["compaction_status"] | null = null,
): ChatTranscriptPayloadByKind["hydration"] {
  return {
    ConnectionReplacement: null,
    SessionIdentity: {
      Category: "main",
      ShortID: null,
      SessionID: "session",
      SessionName: null,
      ExecutionTarget: null,
    },
    SessionStatus: {
      AutoCompactionEnabled: true,
      CompactionMode: "local",
      CompactionCount: count,
    },
    RuntimeReadModelUpdate: {
      Version: { Epoch: "epoch", Generation: 1, Sequence: 1 },
      Activity: activity,
    },
    TailSegment: { Entries: entries, OlderCursor: 300, HasMoreAbove: true },
    ActiveAssistants: [],
    ActiveThinkingStatus: null,
    ActiveReasoningTraces: [],
    InFlightTools: [],
    ActiveStep: null,
    ActiveCompaction: compaction,
    PendingPrompts: [],
    BackgroundActivities: [],
    ContextUsage: null,
    GoalStatus: null,
  };
}
