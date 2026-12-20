import { useMemo } from "react";
import { ToolPresentationKind, type ChatSessionTarget } from "@/api";
import { useOptionalChatRuntimeSnapshot, type TranscriptRenderItem } from "@/app-facade";
import { useStableCallback } from "@/ui";
import { useComposerSurface } from "./ChatComposerSurface";
import { ChatTranscriptTail } from "./ChatTailSurface";
import type { ChatNotificationIntent } from "./ChatDestination";
import { ChatUserMessage, type ChatMessageEditControl } from "./messageRows/ChatUserMessage";
import { ChatAssistantMessage } from "./messageRows/ChatAssistantMessage";
import { messageNeighbors } from "./messageRows/messageNeighbors";
import {
  TranscriptAskQuestionSlot,
  TranscriptNoticeReviewerSlot,
  TranscriptReasoningSlot,
  TranscriptThinkingStatus,
} from "./transcriptRows";
import { TranscriptToolSlot, type TranscriptToolSlotItem } from "./toolRows";

const estimateSize = () => 120;

export function ChatTranscriptContent({
  edit,
  openingVisible,
  bottomInset,
  target,
  notification,
  effectiveWorkdir,
}: Readonly<{
  edit: ChatMessageEditControl;
  openingVisible: boolean;
  bottomInset: number;
  target: ChatSessionTarget | null;
  notification: ChatNotificationIntent | null;
  effectiveWorkdir: string | null;
}>) {
  const snapshot = useOptionalChatRuntimeSnapshot();
  const { composer } = useComposerSurface();
  const onEdit = useStableCallback(edit.onEdit);
  const editControl = useMemo(() => ({ onEdit }), [onEdit]);
  const items = snapshot?.transcript.items;
  const neighbors = useMemo(() => messageNeighbors(items ?? []), [items]);
  const localMessages = useMemo(
    () =>
      composer.outgoing
        .filter((input) => input.placement === "bubble")
        .map((input) => ({
          inputID: input.inputID.toJSONValue(),
          content: <ChatUserMessage preview={input} />,
        })),
    [composer.outgoing],
  );
  return (
    <ChatTranscriptTail
      bottomInset={bottomInset}
      notification={notification}
      openingVisible={openingVisible}
      estimateSize={estimateSize}
      localMessages={localMessages}
      slots={{
        user: (item) => <ChatUserMessage item={item} {...neighbors.get(item.key)} edit={editControl} />,
        assistant: (item, enter) => (
          <ChatAssistantMessage item={item} enter={enter} {...neighbors.get(item.key)} />
        ),
        tool: (item) => {
          if (target === null) throw new Error("Transcript tool requires a Session.");
          return <Tool item={item} target={target} effectiveWorkdir={effectiveWorkdir} />;
        },
        reasoning: (item) => <TranscriptReasoningSlot item={item} />,
        notice: (item) => <TranscriptNoticeReviewerSlot row={item.row} />,
        thinkingStatus: (presentation) => <TranscriptThinkingStatus presentation={presentation} />,
      }}
    />
  );
}

function Tool({
  item,
  target,
  effectiveWorkdir,
}: Readonly<{
  item: Extract<TranscriptRenderItem, { kind: "tool" | "tool_call" }>;
  target: ChatSessionTarget;
  effectiveWorkdir: string | null;
}>) {
  const tool = item.kind === "tool_call" ? item.value.Call : item.value;
  if (tool.presentation?.presentation === ToolPresentationKind.ASK_QUESTION) {
    return item.state === "committed" && item.kind === "tool" ? (
      <TranscriptAskQuestionSlot tool={item.value} />
    ) : null;
  }
  let slotItem: TranscriptToolSlotItem;
  if (item.kind === "tool_call") {
    slotItem = {
      kind: "call",
      tool: item.value.Call,
      activity: item.value.Activity === null ? "inactive" : "active",
    };
  } else if (item.state === "live") {
    slotItem = { kind: "call", tool: item.value, activity: "active" };
  } else {
    slotItem = {
      kind: "committed",
      locator: item.row.locator,
      tool: item.value,
    };
  }
  return <TranscriptToolSlot target={target} effectiveWorkdir={effectiveWorkdir} item={slotItem} />;
}
