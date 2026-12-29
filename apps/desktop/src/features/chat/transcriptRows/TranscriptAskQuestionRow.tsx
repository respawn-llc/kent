import { CornerDownRight, MessageCircleQuestionMark, Star } from "lucide-react";
import { useId } from "react";
import { useTranslation } from "react-i18next";

import { sessionDisplayID, ToolPresentationKind } from "@/api";
import { CopyableValue } from "@/shared/copyable-value";
import { RadioGroup, RadioGroupItem } from "@/ui";
import { StaticMarkdown } from "@/ui/markdown";

import { TranscriptCopyAction } from "./TranscriptCopyAction";
import {
  askQuestionCopyText,
  type TranscriptTool,
  type TranscriptToolPresentation,
} from "./transcriptAskQuestionPolicy";

export function TranscriptAskQuestionRow({ tool }: Readonly<{ tool: TranscriptTool }>) {
  const { t } = useTranslation();
  const presentation = tool.presentation;
  if (presentation?.presentation !== ToolPresentationKind.ASK_QUESTION) return null;
  const copyText = askQuestionCopyText(tool, presentation);
  const answererID =
    tool.answeredBySessionId === undefined
      ? null
      : sessionDisplayID(tool.answeredBySessionId, tool.answeredBySessionShortId ?? null);
  return (
    <div className="chat-transcript-question-row text-sm">
      <MessageCircleQuestionMark
        className={`mt-1 size-4 shrink-0 ${tool.isError ? "text-[var(--color-error)]" : "text-[var(--color-success)]"}`}
      />
      <div className="min-w-0">
        {!tool.isError && tool.questionAnswer === undefined ? (
          <p className="chat-transcript-row-body">{copyText}</p>
        ) : (
          <AskQuestionBody presentation={presentation} tool={tool} />
        )}
        {answererID === null ? null : (
          <CopyableValue
            accessibleLabel={t("chatTranscript.copyAnswererSessionID")}
            className="mt-[var(--space-1)] inline-flex w-fit items-center gap-[var(--space-1)]"
            clipboardValue={answererID}
            copySucceeded={{
              id: "chat-transcript-answerer-copy-succeeded",
              title: t("chatTranscript.answererSessionIDCopied"),
            }}
            copyFailed={{
              id: "chat-transcript-answerer-copy-failed",
              title: t("chatTranscript.answererSessionIDCopyFailed"),
            }}
            size="xs"
          >
            <span>{t("chatTranscript.answeredByAgent")}</span>
            <span className="font-mono">{answererID}</span>
          </CopyableValue>
        )}
      </div>
      <TranscriptCopyAction
        value={copyText}
        copyLabel={t("chatTranscript.copy")}
        copiedLabel={t("app.copied")}
        failureLabel={t("chatTranscript.copyFailed")}
      />
    </div>
  );
}

function AskQuestionBody({
  presentation,
  tool,
}: Readonly<{
  tool: TranscriptTool;
  presentation: TranscriptToolPresentation;
}>) {
  const answer = tool.questionAnswer;
  const selectedOptionNumber = tool.isError ? null : (answer?.selectedOptionNumber ?? null);
  return (
    <div className="chat-transcript-question-body">
      <StaticMarkdown value={presentation.question ?? ""} />
      <QuestionOptions
        isError={tool.isError}
        recommendedOptionIndex={presentation.recommendedOptionIndex}
        selectedOptionNumber={selectedOptionNumber}
        suggestions={presentation.suggestions}
      />
      <QuestionResponse answer={answer} isError={tool.isError} text={tool.text} />
    </div>
  );
}

function QuestionResponse({
  answer,
  isError,
  text,
}: Readonly<{
  answer: TranscriptTool["questionAnswer"];
  isError: boolean;
  text: string;
}>) {
  if (isError) {
    return <p className="chat-transcript-row-body chat-transcript-question-error">{text}</p>;
  }
  if (answer?.freeform === undefined) return null;
  return <QuestionAnswerText text={answer.freeform} />;
}

function QuestionOptions({
  isError,
  recommendedOptionIndex,
  selectedOptionNumber,
  suggestions,
}: Readonly<{
  isError: boolean;
  recommendedOptionIndex: number | undefined;
  selectedOptionNumber: number | null;
  suggestions: readonly string[];
}>) {
  const groupID = useId();
  if ((!isError && selectedOptionNumber === null) || suggestions.length === 0) return null;
  return (
    <RadioGroup
      className="chat-transcript-question-options"
      disabled
      value={selectedOptionNumber?.toString() ?? null}
    >
      {suggestions.map((suggestion, index) => {
        const optionNumber = index + 1;
        const selected = selectedOptionNumber === optionNumber;
        const recommended = recommendedOptionIndex === optionNumber;
        return (
          <div
            className={
              selected
                ? "chat-transcript-question-option chat-transcript-question-option--selected"
                : "chat-transcript-question-option"
            }
            key={`${String(optionNumber)}-${suggestion}`}
          >
            <RadioGroupItem
              aria-labelledby={`${groupID}-${String(optionNumber)}`}
              className="mt-1 disabled:cursor-default disabled:opacity-100"
              value={String(optionNumber)}
            />
            <span className="shrink-0">{optionNumber}.</span>
            <div
              className="chat-transcript-question-option-label markdown-inline-tail"
              id={`${groupID}-${String(optionNumber)}`}
            >
              <StaticMarkdown value={suggestion} />
              {recommended ? (
                <span className="whitespace-nowrap">
                  {"\u00a0"}
                  <Star className="inline size-3 fill-current align-baseline" />
                </span>
              ) : null}
            </div>
          </div>
        );
      })}
    </RadioGroup>
  );
}

function QuestionAnswerText({ text }: Readonly<{ text: string }>) {
  return (
    <div className="chat-transcript-question-answer">
      <CornerDownRight className="mt-0.5 size-4 shrink-0" />
      <span className="whitespace-pre-wrap break-words select-text">{text}</span>
    </div>
  );
}
