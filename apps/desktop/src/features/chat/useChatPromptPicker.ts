import { useLayoutEffect, useMemo } from "react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useQueryClient } from "@tanstack/react-query";
import { errorMessage, type ChatSettingsTarget } from "@/api";
import { chatQuestionBatchSelection, useAppServices, useOptionalChatRuntimeOwner } from "@/app-facade";
import { showStatusToast } from "@/ui";
import { appI18n } from "@/i18n";
import { createPromptPickerViewModel } from "./PromptPickerViewModel";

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
      transcript: get(model.transcript),
      selectAttentionBatch: model.selectAttentionBatch,
    }));
  }, [owner, client, api, logger, target, interactionRestricted]);
  const commentary = useMemo(
    () =>
      Atom.fnSync<Readonly<{ toolCallID: string; text: string }>>()((input, get) => {
        const current = get(presentation);
        if (current !== null) get.set(current.dispatch, { action: { kind: "commentary", ...input } });
      }),
    [presentation],
  );
  const selectAttentionBatch = useMemo(
    () =>
      Atom.fnSync()((_, get) => {
        const current = get(presentation);
        if (current !== null) get.set(current.selectAttentionBatch, current.target);
      }),
    [presentation],
  );
  const editCommentary = useAtomSet(commentary);
  const selectBatch = useAtomSet(selectAttentionBatch);
  const intent = useAtomValue(chatQuestionBatchSelection);
  const picker = useAtomValue(presentation);
  const transcript = picker?.transcript;
  useLayoutEffect(() => {
    if (intent !== null && transcript !== undefined && transcript !== "loading") selectBatch(undefined);
  }, [intent, transcript, selectBatch]);
  return picker === null ? null : { ...picker, editCommentary };
}
