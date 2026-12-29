import type { ChatCommittedValue, ChatTranscriptCommittedRow, ChatTranscriptPayloadByKind } from "@/api";

type TranscriptToolStart = ChatTranscriptPayloadByKind["tool_start"];
export type TranscriptCommittedTool = ChatCommittedValue<"tool">;

export type TranscriptToolSlotItem =
  | Readonly<{ kind: "call"; tool: TranscriptToolStart; activity: "active" | "inactive" }>
  | Readonly<{
      kind: "committed";
      locator: ChatTranscriptCommittedRow["locator"];
      tool: TranscriptCommittedTool;
    }>;
