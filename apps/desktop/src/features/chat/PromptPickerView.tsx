import { useCallback, useLayoutEffect, useRef, type KeyboardEvent, type RefObject } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { PendingPrompt } from "@/api";
import {
  GrowingTextArea,
  IconTooltipButton,
  PromptAccessTargets,
  RadioGroup,
  ScrollRegion,
  Spinner,
} from "@/ui";
import { StaticMarkdown, PromptOptionRow } from "@/ui/markdown";
import { usePathFormatter } from "@/app-facade";
import {
  pickerBatch,
  sameSelection,
  type PickerAction,
  type PickerState,
  type PickerDraft,
} from "./promptPickerState";
import { pickerOptions, type PickerOption } from "./promptPickerPresentation";
import { promptPickerKeyboard } from "./promptPickerKeyboard";
import { useQuestionNumberShortcuts } from "@/shared/question-shortcuts";
import "./PromptPickerView.css";
import type { ChatHistoryControlsModel } from "./useChatHistoryControls";

type PromptPickerViewProps = Readonly<{
  prompts: readonly PendingPrompt[];
  state: PickerState;
  isPending: boolean;
  collapsed: boolean;
  dispatch(action: PickerAction, focusField: () => void): void;
  editorRef?: RefObject<HTMLTextAreaElement | null>;
  historyControls?: ChatHistoryControlsModel | undefined;
}>;

export function PromptPickerView(props: PromptPickerViewProps) {
  const batch = pickerBatch(props.prompts);
  const prompt = batch.find((item) => item.toolCallID === props.state.current);
  const draft = props.state.current === null ? undefined : props.state.drafts.get(props.state.current);
  if (prompt === undefined || draft === undefined) return null;
  return <PromptPickerContent {...props} batch={batch} prompt={prompt} draft={draft} />;
}

function PromptPickerContent({
  batch,
  prompt,
  draft,
  state,
  isPending,
  collapsed,
  dispatch,
  editorRef,
  historyControls,
}: PromptPickerViewProps &
  Readonly<{ batch: readonly PendingPrompt[]; prompt: PendingPrompt; draft: PickerDraft }>) {
  const { t } = useTranslation();
  const answerArea = useRef<HTMLDivElement | null>(null);
  const questionRef = useRef<HTMLDivElement | null>(null);
  const form = useRef<HTMLDivElement | null>(null);
  const localField = useRef<HTMLTextAreaElement | null>(null);
  const focusedAnswerElement = useRef<HTMLElement | null>(null);
  const previousCurrent = useRef(state.current);
  const field = editorRef ?? localField;
  const registerAnswerArea = useCallback(
    (element: HTMLDivElement | null) => {
      answerArea.current = element;
      historyControls?.setPicker(collapsed ? null : element);
    },
    [collapsed, historyControls],
  );
  useLayoutEffect(() => {
    answerArea.current?.focus({ preventScroll: true });
  }, []);
  useLayoutEffect(() => {
    if (!collapsed) return;
    const active = document.activeElement;
    if (active instanceof HTMLElement && form.current?.contains(active)) active.blur();
  }, [collapsed]);
  useLayoutEffect(() => {
    if (previousCurrent.current !== state.current) {
      const focusWasLost =
        document.activeElement === document.body || document.activeElement === document.documentElement;
      const removedAnswerFocus =
        focusedAnswerElement.current !== null && !focusedAnswerElement.current.isConnected && focusWasLost;
      previousCurrent.current = state.current;
      focusedAnswerElement.current = null;
      if (removedAnswerFocus) answerArea.current?.focus({ preventScroll: true });
    }
  }, [state]);
  const disabled = isPending || draft.status === "declined";
  const materializing = batch.some((item) => (item.batch?.unmaterializedCount ?? 0) > 0);
  const navigationDisabled = batch.length < 2;
  const options = pickerOptions(prompt, t);
  const selected = options.find((option) => sameSelection(option.selection, draft.selection));
  const act = (action: PickerAction) => {
    const originatedAction =
      action.kind === "select" || action.kind === "activate" || action.kind === "pointer-confirm"
        ? { ...action, originToolCallID: prompt.toolCallID }
        : action;
    dispatch(originatedAction, () => field.current?.focus());
  };
  usePickerNumberShortcuts({ questionRef, editorRef: field, options, disabled, act });
  const pointerConfirmationProtected = state.batchToolCallIDs.length === 1 || draft.commentary.length > 0;
  const keyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    historyControls?.moveFocus(event, "picker");
    if (event.defaultPrevented) return;
    promptPickerKeyboard(event, { answerArea, field, options, selected, disabled, act });
  };
  return (
    <div className="chat-prompt-picker" onKeyDownCapture={keyDown}>
      <div className="chat-prompt-picker-layout" ref={form} inert={collapsed}>
        <ScrollRegion className="chat-prompt-picker-scroll-region flex-1">
          <div className="grid min-w-0 gap-[var(--space-3)]">
            <div
              className="animate-[surface-reveal_var(--motion-fast)]"
              key={prompt.toolCallID}
              ref={questionRef}
              data-question-number-shortcuts
            >
              <PromptQuestion prompt={prompt} />
            </div>
            <div className="grid min-w-0 gap-[var(--space-3)]">
              {state.batchToolCallIDs.length > 1 && (
                <div className="flex items-center gap-[var(--space-1)]">
                  <IconTooltipButton
                    label={t("chat.picker.previous")}
                    disabled={navigationDisabled}
                    onClick={() => {
                      act({ kind: "navigate", direction: -1 });
                    }}
                    size="icon-sm"
                  >
                    <ChevronLeft size={16} />
                  </IconTooltipButton>
                  <span className="min-w-0 text-sm">
                    {t("chat.picker.position", {
                      current: state.batchToolCallIDs.indexOf(prompt.toolCallID) + 1,
                      count: state.batchToolCallIDs.length,
                    })}
                  </span>
                  <IconTooltipButton
                    label={t("chat.picker.next")}
                    disabled={navigationDisabled}
                    onClick={() => {
                      act({ kind: "navigate", direction: 1 });
                    }}
                    size="icon-sm"
                  >
                    <ChevronRight size={16} />
                  </IconTooltipButton>
                </div>
              )}
              <div
                ref={registerAnswerArea}
                tabIndex={0}
                className="min-w-0 outline-none"
                onFocusCapture={(event) => {
                  if (event.target instanceof HTMLElement) focusedAnswerElement.current = event.target;
                }}
              >
                <RadioGroup
                  key={prompt.toolCallID}
                  className="gap-[var(--space-1)]"
                  disabled={disabled}
                  value={selected?.value ?? null}
                  onValueChange={(value) => {
                    const option = options.find((item) => item.value === value);
                    if (option !== undefined) act({ kind: "select", selection: option.selection });
                  }}
                >
                  {options.map((option, optionIndex) => (
                    <PromptOptionRow
                      key={option.value}
                      {...option}
                      shortcutNumber={optionIndex + 1}
                      neitherShortcut={option.selection.kind === "neither"}
                      disabled={disabled}
                      selected={option === selected}
                      appearance="picker"
                      className={
                        option.selection.kind !== "neither" && !disabled
                          ? "hover:bg-[color-mix(in_srgb,var(--color-island-2)_50%,transparent)]"
                          : undefined
                      }
                      onActivate={() => {
                        act({ kind: "activate", selection: option.selection });
                      }}
                      {...(pointerConfirmationProtected &&
                      option.selection.kind !== "neither" &&
                      option.selection.kind !== "freeform"
                        ? {
                            onDoubleActivate: () => {
                              act({
                                kind: "pointer-confirm",
                                selection: option.selection,
                                originToolCallID: prompt.toolCallID,
                              });
                            },
                          }
                        : {})}
                    />
                  ))}
                </RadioGroup>
              </div>
            </div>
          </div>
        </ScrollRegion>
        {historyControls !== undefined && (
          <p className="text-xs text-[var(--color-muted)]">{t("chat.picker.transcriptShortcut")}</p>
        )}
        <GrowingTextArea
          aria-label={t("task.commentary")}
          placeholder={t("task.answerPlaceholder")}
          ref={field}
          readOnly={disabled}
          className={disabled ? "opacity-60" : undefined}
          value={draft.commentary}
          onChange={(event) => {
            act({ kind: "commentary", text: event.target.value });
          }}
        />
      </div>
      {materializing && (
        <span className="chat-prompt-picker-loading">
          <Spinner size="sm" tone="inherit" />
        </span>
      )}
    </div>
  );
}

function usePickerNumberShortcuts({
  questionRef,
  editorRef,
  options,
  disabled,
  act,
}: Readonly<{
  questionRef: RefObject<HTMLDivElement | null>;
  editorRef: RefObject<HTMLTextAreaElement | null>;
  options: readonly PickerOption[];
  disabled: boolean;
  act: (action: PickerAction) => void;
}>): void {
  const neitherIndex = options.findIndex((option) => option.selection.kind === "neither");
  useQuestionNumberShortcuts({
    questionRef,
    editorRef,
    optionCount: options.length,
    neitherIndex: neitherIndex < 0 ? undefined : neitherIndex,
    enabled: !disabled,
    onSelect: (index) => {
      const option = options[index];
      if (option !== undefined) act({ kind: "select", selection: option.selection });
    },
  });
}

function PromptQuestion({ prompt }: Readonly<{ prompt: PendingPrompt }>) {
  const formatPath = usePathFormatter();
  if (prompt.kind === "approval" && prompt.accessTargets.length > 0)
    return <PromptAccessTargets targets={prompt.accessTargets} formatPath={formatPath} />;
  return prompt.question === null ? null : <StaticMarkdown value={prompt.question} />;
}
