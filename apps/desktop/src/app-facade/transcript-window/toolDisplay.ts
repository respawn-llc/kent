import { ContractError, type ChatTranscriptCommittedRow } from "@/api";

type Tool = NonNullable<ChatTranscriptCommittedRow["Tool"]>;
type Presentation = NonNullable<Tool["Presentation"]>;
type PresentationOf<Kind extends Presentation["Presentation"]> = Omit<Presentation, "Presentation"> &
  Readonly<{ Presentation: Kind }>;
export type TranscriptNonQuestionToolPresentation = PresentationOf<
  Exclude<Presentation["Presentation"], "ask_question">
>;
export type TranscriptAskQuestionToolRow = Omit<ChatTranscriptCommittedRow, "Kind" | "Tool"> &
  Readonly<{
    Kind: "tool";
    Tool: Omit<Tool, "Presentation"> & { Presentation: PresentationOf<"ask_question"> };
  }>;

type RegularToolDisplay = Readonly<{
  kind: "tool";
  presentation: TranscriptNonQuestionToolPresentation | null;
}>;
export type UnfinishedToolDisplay = RegularToolDisplay | Readonly<{ kind: "prompt" }>;
export type CommittedToolDisplay =
  RegularToolDisplay | Readonly<{ kind: "question"; row: TranscriptAskQuestionToolRow }>;

export function isAskQuestionToolRow(row: ChatTranscriptCommittedRow): row is TranscriptAskQuestionToolRow {
  return row.Kind === "tool" && questionPresentation(row.Tool?.Presentation);
}

function questionPresentation(
  presentation: Presentation | null | undefined,
): presentation is PresentationOf<"ask_question"> {
  return presentation?.Presentation === "ask_question";
}

export function toolDisplay(presentation: Presentation | null | undefined): UnfinishedToolDisplay;
export function toolDisplay(
  presentation: Presentation | null | undefined,
  row: ChatTranscriptCommittedRow,
): CommittedToolDisplay;
export function toolDisplay(
  presentation: Presentation | null | undefined,
  row?: ChatTranscriptCommittedRow,
): UnfinishedToolDisplay | CommittedToolDisplay {
  if (presentation == null) return { kind: "tool", presentation: null };
  const typed: PresentationOf<"ask_question"> | TranscriptNonQuestionToolPresentation = presentation;
  if (!questionPresentation(typed)) return { kind: "tool", presentation: typed };
  if (row === undefined) return { kind: "prompt" };
  if (isAskQuestionToolRow(row)) return { kind: "question", row };
  throw new ContractError("Committed question display requires its matching tool row.");
}
