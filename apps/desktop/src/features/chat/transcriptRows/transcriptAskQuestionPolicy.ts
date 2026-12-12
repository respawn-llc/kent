import type { ChatCommittedValue } from "@/api";

export type TranscriptTool = ChatCommittedValue<"tool">;
export type TranscriptToolPresentation = NonNullable<TranscriptTool["presentation"]>;
export function askQuestionCopyText(
  tool: TranscriptTool,
  presentation: Pick<TranscriptToolPresentation, "question" | "suggestions">,
): string {
  const answer = tool.questionAnswer;
  const question = presentation.question ?? "";
  if (tool.isError || answer === undefined) {
    return [question, tool.text].join("\n\n");
  }
  const sections = [question];
  if (answer.selectedOptionNumber !== undefined) {
    const selected = presentation.suggestions[answer.selectedOptionNumber - 1];
    if (selected !== undefined) sections.push(selected);
  }
  if (answer.freeform !== undefined) sections.push(answer.freeform);
  return sections.join("\n\n");
}
