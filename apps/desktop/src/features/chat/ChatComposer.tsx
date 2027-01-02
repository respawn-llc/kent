import { AnimatePresence } from "motion/react";
import { ChevronDown, ChevronUp } from "lucide-react";
import {
  useImperativeHandle,
  useLayoutEffect,
  useRef,
  type CSSProperties,
  type RefObject,
  type ReactNode,
} from "react";
import { useTranslation } from "react-i18next";
import { useAppServices } from "@/app-facade";

import {
  AnimatedFold,
  AnimatedReveal,
  AnimatedSize,
  ErrorState,
  IconTooltipButton,
  Island,
  PeekingSurface,
  Spinner,
  cx,
  fieldInputClassName,
} from "@/ui";
import { ComposerPendingSheet } from "./ComposerPendingSheet";
import { ChatPromptPicker } from "./ChatPromptPicker";
import { ComposerSendButton } from "./ComposerSendButton";
import { ComposerStopButton } from "./ComposerStopButton";
import { SessionChatContext } from "./SessionChatContext";
import { useComposerSurface } from "./ChatComposerSurface";
import type { useChatComposer } from "./useChatComposer";
import type { ChatSettingsFeature } from "./useChatSettings";
import "./chatComposer.css";
import { useChatClipboard } from "./ChatClipboard";
import type { ChatHistoryControlsModel } from "./useChatHistoryControls";

export type ChatComposerProps = Readonly<{
  settings: ChatSettingsFeature;
  settingsChip?: ReactNode;
  controls?: ReactNode;
  availableHeight: number | null;
  onHeightChange(height: number): void;
  editorRef?: RefObject<HTMLTextAreaElement | null>;
  historyControls?: ChatHistoryControlsModel;
}>;

export function ChatComposer({
  settings,
  settingsChip,
  controls,
  availableHeight,
  onHeightChange,
  editorRef,
  historyControls,
}: ChatComposerProps) {
  const { t } = useTranslation();
  const { nativeBridge } = useAppServices();
  const clipboard = useChatClipboard();
  const { composer, activity, stoppable, promptPicker, pickerCollapsed, speech, onEditorKeyDown } =
    useComposerSurface();
  const root = useRef<HTMLDivElement>(null);
  const localEditor = useRef<HTMLTextAreaElement>(null);
  const editor = editorRef ?? localEditor;
  useImperativeHandle(
    speech.editorRef,
    () => {
      if (editor.current === null) throw new Error("Composer editor is not mounted.");
      return editor.current;
    },
    [editor],
  );
  const pickerOpen = composer.pickerOpen;
  const outgoingPending = composer.outgoing.filter((input) => input.placement === "pending");
  const hasPending = composer.pending.items.length + outgoingPending.length > 0;
  const promptVisible = promptPicker?.state.current != null;
  const heightStyle: CSSProperties & { "--chat-composer-available-height"?: string } =
    availableHeight === null ? {} : { "--chat-composer-available-height": `${availableHeight.toString()}px` };
  useLayoutEffect(() => {
    const element = editor.current;
    if (element === null) return;
    function resize() {
      if (element === null) return;
      element.style.height = "0px";
      element.style.height = `${element.scrollHeight.toString()}px`;
    }
    resize();
    const observer = new ResizeObserver(resize);
    const parent = element.parentElement;
    if (parent !== null) observer.observe(parent);
    return () => {
      observer.disconnect();
    };
  }, [composer.text, composer.draft.kind, availableHeight, editor]);
  useLayoutEffect(() => {
    const element = root.current;
    if (element === null) return;
    let previous: number | null = null;
    function measure() {
      if (element === null) return;
      const height = element.getBoundingClientRect().height;
      if (height === previous) return;
      previous = height;
      onHeightChange(height);
    }
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => {
      observer.disconnect();
    };
  }, [onHeightChange, composer.draft.kind]);
  const editorRegion = (
    <textarea
      ref={editor}
      autoFocus
      className={cx(fieldInputClassName, "chat-composer-editor")}
      rows={1}
      value={composer.text}
      readOnly={composer.interactionRestricted}
      onChange={(event) => {
        composer.edit(event.target.value);
      }}
      onKeyDown={onEditorKeyDown}
      placeholder={
        stoppable && activity?.queueAccepting
          ? t("chatComposer.queuePlaceholder", { context: nativeBridge.capabilities.platform })
          : undefined
      }
    />
  );
  const footer = (
    <ComposerControls
      composer={composer}
      settings={settings}
      settingsChip={settingsChip}
      controls={controls}
    />
  );
  return (
    <div
      className="chat-composer"
      ref={root}
      style={heightStyle}
      onKeyDownCapture={(event) => {
        if (
          !clipboard.supported ||
          promptVisible ||
          event.key.toLowerCase() !== "v" ||
          !(event.metaKey || event.ctrlKey) ||
          event.altKey
        )
          return;
        if (editor.current === null || composer.interactionRestricted) return;
        event.preventDefault();
        clipboard.paste(editor.current);
      }}
      onPaste={(event) => {
        if (
          !clipboard.supported ||
          promptVisible ||
          editor.current === null ||
          composer.interactionRestricted
        )
          return;
        event.preventDefault();
        clipboard.paste(editor.current);
      }}
    >
      <AnimatePresence initial={false}>
        {(pickerOpen || hasPending) && (
          <AnimatedReveal key="peeking-surface">
            <PeekingSurface>
              <ComposerPendingSheet
                pending={composer.pending}
                outgoing={outgoingPending}
                visible={!pickerOpen}
              />
              {pickerOpen && <ComposerSuggestions composer={composer} />}
            </PeekingSurface>
          </AnimatedReveal>
        )}
      </AnimatePresence>
      <Island className="chat-composer-island" unpadded>
        <div hidden={promptVisible}>
          <AnimatedSize>
            <div className="chat-composer-input">
              <div className="flex min-h-0 flex-col">
                {editorRegion}
                <div hidden={!clipboard.pending}>
                  <Spinner size="sm" />
                </div>
              </div>
              {!promptVisible && footer}
            </div>
          </AnimatedSize>
        </div>
        {promptVisible && (
          <>
            <AnimatedFold className="chat-composer-input" collapsed={pickerCollapsed} footer={footer}>
              <ChatPromptPicker picker={promptPicker} historyControls={historyControls} />
            </AnimatedFold>
            <PromptPickerFoldButton />
          </>
        )}
      </Island>
    </div>
  );
}

type Composer = ReturnType<typeof useChatComposer>;

function PromptPickerFoldButton() {
  const { t } = useTranslation();
  const { pickerCollapsed, togglePromptPicker } = useComposerSurface();
  return (
    <div className="chat-prompt-picker-toggle">
      <IconTooltipButton
        label={t(pickerCollapsed ? "app.expand" : "app.collapse")}
        onClick={togglePromptPicker}
        size="icon-sm"
        variant="secondary"
      >
        {pickerCollapsed ? <ChevronUp size={16} /> : <ChevronDown size={16} />}
      </IconTooltipButton>
    </div>
  );
}

function ComposerSuggestions({ composer }: Readonly<{ composer: Composer }>) {
  const { t } = useTranslation();
  return (
    <div className="chat-composer-sheet">
      {composer.catalog?.isFetching === true && (
        <div className="flex items-center gap-[var(--space-2)] text-[var(--color-muted)]">
          <Spinner size="sm" />
        </div>
      )}
      {composer.catalog?.isError === true && (
        <ErrorState
          fullPage={false}
          title={t("chatComposer.rejections.prompt_catalog_read")}
          {...(composer.retryCatalog === undefined ? {} : { onRetry: composer.retryCatalog })}
          retryLabel={t("app.retry")}
        />
      )}
      {composer.suggestions.map((command) => (
        <button
          key={command.token}
          type="button"
          className={cx(
            "chat-composer-command",
            composer.selectedCommand?.token === command.token && "bg-[var(--color-island-2)]",
          )}
          onMouseDown={(event) => {
            event.preventDefault();
          }}
          onClick={() => {
            composer.edit(`${command.token} `);
          }}
        >
          <span className="font-mono">{command.token}</span>
          {command.description !== null && (
            <span className="line-clamp-1 text-[var(--color-muted)]">{command.description}</span>
          )}
          {command.preview !== null && (
            <span className="line-clamp-2 text-[var(--color-muted)]">{command.preview}</span>
          )}
        </button>
      ))}
    </div>
  );
}

function ComposerControls({
  composer,
  settings,
  settingsChip,
  controls,
}: Readonly<{
  composer: Composer;
  settings: ChatSettingsFeature;
  settingsChip?: ReactNode;
  controls?: ReactNode;
}>) {
  const { speech } = useComposerSurface();
  return (
    <div className="chat-composer-controls">
      <div className="chat-composer-settings">
        {settingsChip ?? ("settingsChip" in settings ? settings.settingsChip : null)}
      </div>
      {controls}
      <div className="chat-composer-actions">
        {composer.target?.kind === "session" && <SessionChatContext compact={composer.compact} />}
        <ComposerStopButton />
        {speech.control}
        <ComposerSendButton />
      </div>
    </div>
  );
}
