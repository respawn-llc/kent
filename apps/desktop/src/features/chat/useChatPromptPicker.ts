import { useMemo } from "react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useQueryClient } from "@tanstack/react-query";
import { errorMessage, type ChatSettingsTarget } from "@/api";
import { useAppServices, useOptionalChatRuntimeOwner } from "@/app-facade";
import { showStatusToast } from "@/ui";
import { appI18n } from "@/i18n";
import { createPromptPickerViewModel } from "./PromptPickerViewModel";
import type { PickerAction } from "./promptPickerState";

export function useChatPromptPicker(
  target: ChatSettingsTarget | null,
  interactionRestricted?: Atom.Atom<boolean>,
) {
  const { api, logger } = useAppServices();
  const client = useQueryClient();
  const owner = useOptionalChatRuntimeOwner();
  const presentation = useMemo(() => {
    if (target?.kind !== "session") return Atom.make(null);
    if (owner === null) throw new Error("Session prompt ownership requires ChatRuntimeProvider.");
    const model = createPromptPickerViewModel({
      owner,
      client,
      api: api.chat,
      ...(interactionRestricted === undefined ? {} : { interactionRestricted }),
      onError: (error) => {
        void logger.append("warn", "Chat prompt answer batch failed.", {
          error: errorMessage(error),
          sessionID: target.sessionID,
        });
        showStatusToast({
          id: `chat-prompt-send:${target.sessionID}`,
          title: appI18n.t("chat.picker.sendingFailed"),
          body: appI18n.t("chat.picker.sendingFailedBody"),
          tone: "danger",
        });
      },
    });
    return Atom.make((get) => ({
      target,
      state: get(model.state),
      request: get(model.request),
      dispatch: model.dispatch,
      prompts: get(model.prompts),
    }));
  }, [owner, client, api, logger, target, interactionRestricted]);
  const promptEdit = useMemo(
    () =>
      Atom.fnSync<Extract<PickerAction, { kind: "commentary" | "focus_prompt" }>>()((action, get) => {
        const current = get(presentation);
        if (current !== null) get.set(current.dispatch, { action });
      }),
    [presentation],
  );
  const dispatchEdit = useAtomSet(promptEdit);
  const picker = useAtomValue(presentation);
  return picker === null
    ? null
    : {
        ...picker,
        editCommentary: (input: Readonly<{ toolCallID: string; text: string }>) => {
          dispatchEdit({ kind: "commentary", ...input });
        },
        focusPrompt: (toolCallID: string) => {
          dispatchEdit({ kind: "focus_prompt", toolCallID });
        },
      };
}
