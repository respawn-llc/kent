import type { ChatTranscriptCommittedRow, ChatTranscriptPayloadByKind } from "@/api";
import type { TranscriptNonQuestionToolPresentation } from "@/app-facade";

export type { TranscriptNonQuestionToolPresentation } from "@/app-facade";

type TranscriptToolStart = ChatTranscriptPayloadByKind["tool_start"];
type TranscriptTool = NonNullable<ChatTranscriptCommittedRow["Tool"]>;

export type TranscriptToolCall = Omit<TranscriptToolStart, "Presentation"> &
  Readonly<{ Presentation?: TranscriptNonQuestionToolPresentation | null }>;

export type TranscriptCommittedToolRow = Omit<ChatTranscriptCommittedRow, "Kind" | "Tool"> &
  Readonly<{
    Kind: "tool";
    Tool: Omit<TranscriptTool, "Presentation"> &
      Readonly<{ Presentation?: TranscriptNonQuestionToolPresentation | null }>;
  }>;

export type TranscriptToolSlotItem =
  | Readonly<{ kind: "call"; tool: TranscriptToolCall; activity: "active" | "inactive" }>
  | Readonly<{ kind: "committed"; row: TranscriptCommittedToolRow }>;
