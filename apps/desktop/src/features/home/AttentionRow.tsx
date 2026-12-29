import { MessageCircle } from "lucide-react";
import { memo } from "react";
import { useTranslation } from "react-i18next";

import type { AttentionItem } from "@/api";
import {
  formatRelativeTime,
  useAppServices,
  useNativeChatOpening,
  type SessionChatTarget,
} from "@/app-facade";
import {
  attentionFileApproval,
  attentionTaskInterrupted,
  attentionTaskTitle,
  attentionWorkflowApproval,
} from "@/i18n";
import { IconTooltipButton, Item, ItemContent } from "@/ui";
import { attentionChatTarget } from "./attentionChatTarget";

export const AttentionRow = memo(function AttentionRow({
  item,
  onTaskDetail,
  onSessionChat,
}: AttentionRowProps) {
  const { t } = useTranslation();
  const { nativeBridge } = useAppServices();
  const nativeChat = useNativeChatOpening();
  const subtitle = attentionSubtitle(item, t);
  const chatTarget = attentionChatTarget(item);
  const nativeWindowsAvailable = nativeBridge.capabilities.dialogWindows;
  const nativeOpening = chatTarget !== null && nativeChat.pendingSessionID === chatTarget.sessionID;
  const chatLabel = t("task.openChat", { name: item.taskTitle });
  const chatTooltip = nativeWindowsAvailable
    ? t("app.shiftClickToOpenInNewWindow", { action: chatLabel })
    : chatLabel;
  return (
    <div className="group/attention relative min-w-0" data-testid="attention-row">
      <Item
        className="absolute inset-0 h-full group-hover/attention:bg-[var(--color-island-1)]"
        aria-label={attentionTaskTitle(t, item.taskShortID, item.taskTitle)}
        onClick={() => {
          onTaskDetail(item);
        }}
      />
      <ItemContent className="pointer-events-none relative min-w-0 px-[var(--space-2)] py-[var(--space-3)]">
        <div className="flex min-w-0 items-center gap-[var(--space-2)]">
          <AttentionHeader item={item} />
          {chatTarget === null ? null : (
            <span className="pointer-events-auto shrink-0">
              <IconTooltipButton
                className="text-[var(--color-muted)]"
                size="icon-sm"
                label={chatLabel}
                tooltip={chatTooltip}
                loading={nativeOpening}
                disabled={nativeOpening}
                onClick={(event) => {
                  if (event.shiftKey && nativeWindowsAvailable) {
                    nativeChat.open(chatTarget);
                    return;
                  }
                  onSessionChat(chatTarget);
                }}
              >
                <MessageCircle className="size-4" strokeWidth={1.5} />
              </IconTooltipButton>
            </span>
          )}
        </div>
        <span className="min-w-0 line-clamp-2 break-words text-sm text-[var(--color-muted)]">{subtitle}</span>
        <span className="text-xs text-[var(--color-muted)]">{formatRelativeTime(item.occurredAt)}</span>
      </ItemContent>
    </div>
  );
});

type AttentionRowProps = Readonly<{
  item: AttentionItem;
  onTaskDetail: (item: AttentionItem) => void;
  onSessionChat: (target: SessionChatTarget) => void;
}>;

function AttentionHeader({ item }: Readonly<{ item: AttentionItem }>) {
  return (
    <div className="flex min-w-0 flex-1 items-center gap-[var(--space-2)]">
      {item.taskShortID.length > 0 ? (
        <span className="min-w-0 shrink-0 truncate font-mono text-sm text-[var(--color-muted)]">
          {item.taskShortID}
        </span>
      ) : null}
      {item.taskTitle.length > 0 ? (
        <strong className="min-w-0 flex-1 truncate">{item.taskTitle}</strong>
      ) : null}
    </div>
  );
}

function attentionSubtitle(item: AttentionItem, t: ReturnType<typeof useTranslation>["t"]): string | null {
  switch (item.kind) {
    case "question":
      return item.question.kind === "approval" && item.question.accessTargets.length > 0
        ? attentionFileApproval(t, item.question.accessTargets.length)
        : item.question.question;
    case "approval":
      return attentionWorkflowApproval(
        t,
        item.approvalSnapshot.sourceNodeName,
        item.approvalSnapshot.targets.map((target) => target.displayName),
      );
    case "interrupted_current_node":
      return attentionTaskInterrupted(t, item.taskShortID);
  }
}
