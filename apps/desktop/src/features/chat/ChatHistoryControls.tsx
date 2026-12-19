import { useAtomSet, useAtomValue } from "@effect/atom-react";
import { ListFilter, MessagesSquare } from "lucide-react";
import { useTranslation } from "react-i18next";
import { transcriptDetails } from "@/app-facade";
import {
  Button,
  ControlTooltip,
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "@/ui";
import type { ChatHistoryControlsModel } from "./useChatHistoryControls";

export function ChatHistoryControls({
  selection: selectionAtom,
  setButton,
  moveFocus,
}: Pick<ChatHistoryControlsModel, "selection" | "setButton" | "moveFocus">) {
  const { t } = useTranslation();
  const selection = useAtomValue(selectionAtom);
  const setSelection = useAtomSet(selectionAtom);
  const label = t("chat.history.conversationOnly");
  return (
    <div
      className="flex shrink-0 items-center"
      onKeyDown={(event) => {
        moveFocus(event, "chrome");
      }}
    >
      <ControlTooltip label={label}>
        <Button
          ref={setButton}
          aria-label={label}
          aria-pressed={selection.conversationOnly}
          aria-keyshortcuts="F6"
          size="icon-sm"
          variant={selection.conversationOnly ? "secondary" : "ghost"}
          onClick={() => {
            setSelection((current) => ({ ...current, conversationOnly: !current.conversationOnly }));
          }}
        >
          <MessagesSquare aria-hidden="true" size={16} strokeWidth={1.125} />
        </Button>
      </ControlTooltip>
      {selection.conversationOnly && (
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              aria-label={t("chat.history.options")}
              aria-keyshortcuts="F6"
              size="icon-sm"
              variant="ghost"
            >
              <ListFilter aria-hidden="true" size={16} strokeWidth={1.125} />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent>
            {transcriptDetails.map((detail) => (
              <DropdownMenuCheckboxItem
                key={detail}
                checked={selection.details.has(detail)}
                onCheckedChange={(checked) => {
                  setSelection((current) => {
                    const details = new Set(current.details);
                    if (checked) details.add(detail);
                    else details.delete(detail);
                    return { ...current, details };
                  });
                }}
              >
                {t(`chat.history.${detail}`)}
              </DropdownMenuCheckboxItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
    </div>
  );
}
