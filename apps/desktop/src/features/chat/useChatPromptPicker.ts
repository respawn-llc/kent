import { useContext, useLayoutEffect, useMemo } from "react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useQueryClient } from "@tanstack/react-query";
import { errorMessage, type ChatSettingsTarget } from "@/api";
import {
  ChatQuestionBatchRoute,
  chatQuestionBatchSelection,
  useAppServices,
  useOptionalChatRuntimeOwner,
} from "@/app-facade";
import { showStatusToast } from "@/ui";
import { appI18n } from "@/i18n";
import { createPromptPickerViewModel } from "./PromptPickerViewModel";
import type { PickerAction } from "./promptPickerState";

type BatchSelection = NonNullable<Atom.Type<typeof chatQuestionBatchSelection>>;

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
  const route = useContext(ChatQuestionBatchRoute);
  const intent = useAtomValue(chatQuestionBatchSelection);
  const selectBatchQuestion = useMemo(
    () =>
      Atom.fnSync<BatchSelection>()((selection, get) => {
        const current = get(presentation);
        if (current === null || get(chatQuestionBatchSelection) !== selection) return;
        get.set(chatQuestionBatchSelection, null);
        route?.reveal?.();
        get.set(current.dispatch, {
          action: { kind: "select-notified-question", uuid: selection.uuid },
        });
      }),
    [presentation, route],
  );
  const select = useAtomSet(selectBatchQuestion);
  useLayoutEffect(() => {
    if (
      intent === null ||
      picker === null ||
      intent.location !== route?.location ||
      intent.target.projectID !== picker.target.projectID ||
      intent.target.sessionID !== picker.target.sessionID ||
      (picker.transcript === "loading" && picker.prompts.length === 0)
    )
      return;
    select(intent);
  }, [intent, route, picker, select]);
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
