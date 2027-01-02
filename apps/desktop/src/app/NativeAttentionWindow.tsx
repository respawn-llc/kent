import { useEffect, useMemo } from "react";
import { useAtomSuspense } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import type { DisplayedChat, TauriAttentionBridge } from "@app/native-bridge";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import { errorMessage } from "@/api";
import { useAppServices, useChatPromptPresence, useSidebarShell, useStatusController } from "@/app-facade";
import { createAttentionInboxInvalidation } from "./AttentionViewModel";

export function NativeAttentionWindow() {
  const { notifications } = useAppServices().nativeBridge;
  return "observe" in notifications ? <NativeAttentionRenderer bridge={notifications} /> : null;
}

export function NativeAttentionChat({ chat }: Readonly<{ chat: DisplayedChat | null }>) {
  const { notifications } = useAppServices().nativeBridge;
  return "reportChatDisplay" in notifications ? (
    <NativeChatReporter chat={chat} bridge={notifications} />
  ) : null;
}

function NativeChatReporter({
  chat,
  bridge,
}: Readonly<{ chat: DisplayedChat | null; bridge: TauriAttentionBridge }>) {
  const { logger } = useAppServices();
  const { target } = useChatPromptPresence();
  const { activeDestination } = useSidebarShell();
  const projectID = chat?.projectID;
  const sessionID = chat?.sessionID;
  // A Session can receive a system click even when no prompt picker is visible.
  const pickerVisible =
    activeDestination === null &&
    target !== null &&
    target.projectID === projectID &&
    target.sessionID === sessionID;

  useEffect(() => {
    void bridge
      .reportChatDisplay({
        chat: projectID !== undefined && sessionID !== undefined ? { projectID, sessionID } : null,
        pickerVisible,
      })
      .catch(async (error: unknown) =>
        logger.append("warn", "Reporting the displayed Chat for attention failed.", {
          error: errorMessage(error),
        }),
      );
  }, [bridge, logger, projectID, sessionID, pickerVisible]);
  return null;
}

function NativeAttentionRenderer({ bridge }: Readonly<{ bridge: TauriAttentionBridge }>) {
  const { logger } = useAppServices();
  const client = useQueryClient();
  const status = useStatusController();
  const { t } = useTranslation();
  const refresh = useMemo(() => createAttentionInboxInvalidation(client), [client]);
  const observation = useMemo(() => {
    const failureID = "native-attention-failed";
    const reportFailure = (kind?: string) => {
      if (kind === "onboarding_required" || kind === "activation_failed") {
        status.push({
          id: failureID,
          tone: "danger",
          title: t("app.attention.listenerFailed"),
          body: t(
            kind === "onboarding_required"
              ? "app.attention.listenerSetupRequired"
              : "app.attention.listenerActivationFailed",
          ),
          durationMs: Infinity,
        });
        return;
      }
      status.push({
        id: failureID,
        tone: "danger",
        title: t("app.attention.listenerFailed"),
        dismissible: false,
        actionLabel: t("app.retry"),
        onAction: () => {
          status.dismiss(failureID);
          void bridge.retryObservation().catch(async (error: unknown) => {
            reportFailure();
            await logger.append("warn", "Restarting attention observation failed.", {
              error: errorMessage(error),
            });
          });
        },
      });
    };
    return Atom.make(
      (get) =>
        bridge
          .observe(
            async () => logger.reportObservationOverflow("native-attention"),
            async (error) =>
              logger.append("warn", "Releasing the attention receiver failed.", {
                error: errorMessage(error),
              }),
          )
          .pipe(
            Stream.runForEach((event) =>
              Effect.sync(() => {
                if (event.kind === "invalidate") {
                  get.set(refresh, undefined);
                  return;
                }
                if (event.kind === "dismiss") {
                  status.dismiss(`native-attention-${event.presentation}`);
                  return;
                }
                if (event.kind === "failed") {
                  const { failure } = event;
                  void logger.append("warn", "Native attention observation failed.", {
                    kind: failure.kind,
                    ...(failure.kind === "completion"
                      ? {
                          code: String(failure.code),
                          ...(failure.transcriptCloseReason === null
                            ? {}
                            : { transcriptCloseReason: String(failure.transcriptCloseReason) }),
                        }
                      : {}),
                  });
                  reportFailure(failure.kind);
                  return;
                }
                const { alert } = event;
                const id = `native-attention-${alert.presentation}`;
                let closed = false;
                const close = (clicked: boolean) => {
                  if (closed) return;
                  closed = true;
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
                  ...(alert.persistent ? { durationMs: Infinity } : {}),
                  tone: alert.danger ? "danger" : "info",
                  onClick: () => {
                    close(true);
                    status.dismiss(id);
                  },
                  ...(!alert.persistent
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
              Effect.promise(async () => {
                status.push({
                  id: "native-attention-window-events-failed",
                  tone: "danger",
                  title: t("app.attention.listenerFailed"),
                });
                await logger.append("warn", "Listening for attention window events failed.", {
                  error: errorMessage(error),
                });
              }),
            ),
            Effect.as(null),
          ),
      { initialValue: null },
    );
  }, [bridge, logger, refresh, status, t]);
  useAtomSuspense(refresh);
  useAtomSuspense(observation);
  return null;
}
