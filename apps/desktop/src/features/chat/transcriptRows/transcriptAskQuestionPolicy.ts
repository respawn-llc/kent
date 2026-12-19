import type { TranscriptAskQuestionToolRow } from "@/app-facade";
import type { ChatTranscriptCommittedRow } from "@/api";

export { isAskQuestionToolRow, type TranscriptAskQuestionToolRow } from "@/app-facade";
export type TranscriptTool = NonNullable<ChatTranscriptCommittedRow["Tool"]>;
export type TranscriptToolPresentation = NonNullable<TranscriptTool["Presentation"]>;

export function askQuestionCopyText(row: TranscriptAskQuestionToolRow): string {
  const tool = row.Tool;
  const presentation = tool.Presentation;
  const answer = tool.QuestionAnswer;
  if (tool.IsError || answer === undefined || answer === null) {
    return [presentation.Question, tool.Text].join("\n\n");
  }
  const sections = [presentation.Question];
  if (answer.SelectedOptionNumber !== undefined && answer.SelectedOptionNumber !== null) {
    const selected = presentation.Suggestions[answer.SelectedOptionNumber - 1];
    if (selected !== undefined) sections.push(selected);
  }
  if (answer.Freeform !== undefined && answer.Freeform !== null) sections.push(answer.Freeform);
  return sections.join("\n\n");
}
