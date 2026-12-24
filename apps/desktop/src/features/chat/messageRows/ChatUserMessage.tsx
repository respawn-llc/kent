import { useTranslation } from "react-i18next";
import { Pencil } from "lucide-react";
import { memo, useEffectEvent, useLayoutEffect, useMemo, useRef } from "react";

import { timestampMillis } from "@/api";
import type { TranscriptRenderItem } from "@/app-facade";
import { AnimatedSize, IconTooltipButton, Island, Spinner } from "@/ui";
import { StaticMarkdown } from "@/ui/markdown";
import type { OutgoingInput } from "../OutgoingInputPresentation";

import "./messageRows.css";
import { MessageFooter } from "./MessageFooter";
import { useChatMessageMotion } from "../ChatMessageMotion";

export type ChatUserMessageItem = Extract<TranscriptRenderItem, { kind: "user" }>;

export type ChatMessageEditControl = Readonly<{ onEdit(item: ChatUserMessageItem): void }>;

export const ChatUserMessage = memo(function ChatUserMessage(
  props: Readonly<{
    previous?: boolean | undefined;
    next?: boolean | undefined;
  }> &
    (
      | Readonly<{
          item: ChatUserMessageItem;
          edit: ChatMessageEditControl;
        }>
      | Readonly<{ preview: OutgoingInput }>
    ),
) {
  const item = "item" in props ? props.item : null;
  const preview = "preview" in props ? props.preview : null;
  const { t } = useTranslation();
  const motion = useChatMessageMotion();
  const text = useRef<HTMLDivElement>(null);
  const row = useRef<HTMLDivElement>(null);
  const previewID = preview?.inputID.toJSONValue() ?? null;
  const sources = useMemo(
    () => (item !== null ? item.value.queueItemIds : previewID === null ? [] : [previewID]),
    [item, previewID],
  );
  const value = "item" in props ? props.item.value.text : props.preview.text;
  useLayoutEffect(() => {
    if (text.current === null) return;
    motion.arrive(sources, text.current);
  }, [motion, sources]);
  const registerPreview = useEffectEvent(() => {
    if (text.current === null) return;
    if (previewID !== null) return motion.register(previewID, text.current);
  });
  useLayoutEffect(() => {
    // Commitment keeps this text mounted; only leaving the row releases its source.
    return registerPreview();
  }, [motion]);
  return (
    <div
      ref={row}
      className="chat-message-row chat-message-user"
      data-previous={props.previous}
      data-next={props.next}
    >
      <div className="chat-message-width">
        <Island className="chat-message-island" level={1} radius="l" unpadded>
          <AnimatedSize className="justify-start" reflowRef={row}>
            <div className="chat-message-content">
              <div ref={text}>
                <StaticMarkdown value={value} />
              </div>
              {item === null ? (
                <footer className="chat-message-footer">
                  {preview?.confirmation === "awaiting" && (
                    <>
                      <Spinner size="sm" />
                      <span>{t("chatComposer.awaitingConfirmation")}</span>
                    </>
                  )}
                </footer>
              ) : (
                <MessageFooter
                  text={item.value.text}
                  committedAt={
                    item.value.committedAt === undefined ? null : timestampMillis(item.value.committedAt)
                  }
                  edit={
                    item.value.rollbackTargetId === undefined ? null : (
                      <IconTooltipButton
                        label={t("chatTranscript.edit")}
                        onClick={() => {
                          if ("edit" in props) props.edit.onEdit(item);
                        }}
                        size="icon-sm"
                      >
                        <Pencil className="size-4" />
                      </IconTooltipButton>
                    )
                  }
                />
              )}
            </div>
          </AnimatedSize>
        </Island>
      </div>
    </div>
  );
});
