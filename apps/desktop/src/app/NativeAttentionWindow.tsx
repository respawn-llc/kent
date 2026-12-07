import { useEffect, useMemo } from "react";
import { useAtomSuspense } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import type { DisplayedChat, TauriAttentionBridge } from "@app/native-bridge";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import { errorMessage } from "@/api";
import { useAppServices, useChatPromptPresence, useSidebarShell, useStatusController } from "@/app-facade";
import { createAttentionInboxInvalidation } from "./AttentionViewModel";
import { attentionToastID } from "./attentionNotificationSurfaces";

export function NativeAttentionWindow({ chat }: Readonly<{ chat: DisplayedChat | null }>) {
  const { notifications } = useAppServices().nativeBridge;
  return "observe" in notifications ? <NativeAttentionRenderer chat={chat} bridge={notifications} /> : null;
}

function NativeAttentionRenderer({
  chat,
  bridge,
}: Readonly<{ chat: DisplayedChat | null; bridge: TauriAttentionBridge }>) {
  const { logger } = useAppServices();
  const client = useQueryClient();
  const status = useStatusController();
  const { target } = useChatPromptPresence();
  const { activeDestination } = useSidebarShell();
  const projectID = activeDestination === null ? chat?.projectID : undefined;
  const sessionID = activeDestination === null ? chat?.sessionID : undefined;
  const picker = target !== null && target.projectID === projectID && target.sessionID === sessionID;
  const refresh = useMemo(() => createAttentionInboxInvalidation(client), [client]);

  useEffect(() => {
    void bridge
      .reportChat(
        projectID === undefined || sessionID === undefined ? null : { projectID, sessionID },
        picker,
      )
      .catch(async (error: unknown) =>
        logger.append("warn", "Reporting the displayed Chat for attention failed.", {
          error: errorMessage(error),
        }),
      );
  }, [bridge, logger, projectID, sessionID, picker]);

  const observation = useMemo(
    () =>
      Atom.make(
        (get) =>
          bridge
            .observe(async () => logger.reportObservationOverflow("native-attention"))
            .pipe(
              Stream.runForEach((event) =>
                Effect.sync(() => {
                  if (event.kind === "invalidate") {
                    get.set(refresh, undefined);
                    return;
                  }
                  if (event.kind === "dismiss") {
                    status.dismiss(attentionToastID(event.id));
                    return;
                  }
                  const { alert } = event;
                  const id = attentionToastID(alert.id);
                  const close = (clicked: boolean) => {
                    void bridge.closeToast(alert, clicked).catch(async (error: unknown) =>
                      logger.append("warn", "Closing the attention notification failed.", {
                        error: errorMessage(error),
                        notificationID: alert.id,
                      }),
                    );
                  };
                  status.push({
                    id,
                    title: alert.title,
                    ...(alert.body === null ? {} : { body: alert.body }),
                    ...(alert.revision === null ? {} : { durationMs: Infinity }),
                    tone: alert.danger ? "danger" : "info",
                    onClick: () => {
                      close(true);
                      status.dismiss(id);
                    },
                    ...(alert.revision === null
                      ? {}
                      : {
                          onDismiss: () => {
                            close(false);
                          },
                        }),
                  });
                }),
              ),
              Effect.catch((error) =>
                Effect.promise(async () =>
                  logger.append("warn", "Listening for attention window events failed.", {
                    error: errorMessage(error),
                  }),
                ),
              ),
              Effect.as(null),
            ),
        { initialValue: null },
      ),
    [bridge, logger, refresh, status],
  );
  useAtomSuspense(refresh);
  useAtomSuspense(observation);
  return null;
}
