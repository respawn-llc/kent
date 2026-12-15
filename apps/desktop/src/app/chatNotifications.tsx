import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from "react";
import { useLocation, useRouter } from "@tanstack/react-router";
import { useAtomMount } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import type {
  NativeNotificationActivation,
  NativeNotificationSessionTarget,
  SessionNotificationAction,
} from "@app/native-bridge";
import { errorMessage } from "@/api";
import {
  sessionChatRoutePath,
  useAppServices,
  type AppNavigation,
  type AppServices,
  type SessionChatTarget,
} from "@/app-facade";
import type { ChatNotificationIntent } from "@/features/chat";
import { useStableCallback } from "@/ui";

type PendingNotification = Readonly<{
  target: NativeNotificationSessionTarget;
  pathname: string;
}>;

const ChatNotificationContext = createContext<Readonly<{
  pending: PendingNotification | null;
  publish(target: NativeNotificationSessionTarget): void;
  consume(pending: PendingNotification): void;
}> | null>(null);

export function ChatNotificationScope({ children }: Readonly<{ children: ReactNode }>) {
  const router = useRouter();
  const pathname = useLocation({ select: (location) => location.pathname });
  const [pending, setPending] = useState<PendingNotification | null>(null);
  if (pending !== null && pending.pathname !== pathname) setPending(null);
  const consume = useCallback((handled: PendingNotification) => {
    setPending((current) => (current === handled ? null : current));
  }, []);
  const publish = useCallback(
    (target: NativeNotificationSessionTarget) => {
      setPending({ target, pathname: router.state.location.pathname });
    },
    [router],
  );
  const context = useMemo(
    () => ({ pending: pending?.pathname === pathname ? pending : null, publish, consume }),
    [pathname, pending, publish, consume],
  );
  return <ChatNotificationContext.Provider value={context}>{children}</ChatNotificationContext.Provider>;
}

export function useOpenAttentionSession(openSessionChat: AppNavigation["openSessionChat"]) {
  const router = useRouter();
  const scope = useContext(ChatNotificationContext);
  return useStableCallback(async (target: SessionChatTarget, action?: SessionNotificationAction) => {
    if (action === undefined) {
      await openSessionChat(target);
      return;
    }
    if (scope === null)
      throw new Error("Opening a Session notification requires the window notification scope.");
    const matches = () =>
      router.matchRoute({
        to: sessionChatRoutePath,
        params: { projectId: target.projectID, sessionId: target.sessionID },
      }) !== false;
    if (!matches()) await openSessionChat(target);
    if (matches()) scope.publish({ kind: "session_prompt", ...target, action });
  });
}

export function useChatNotificationIntent(
  projectID: string,
  sessionID: string | null,
): ChatNotificationIntent | null {
  const scope = useContext(ChatNotificationContext);
  const pending = scope?.pending ?? null;
  const consume = scope?.consume;
  return useMemo(() => {
    if (
      pending === null ||
      consume === undefined ||
      pending.target.projectID !== projectID ||
      pending.target.sessionID !== sessionID
    )
      return null;
    return {
      target: pending.target,
      action: pending.target.action,
      consume: () => {
        consume(pending);
      },
    };
  }, [pending, consume, projectID, sessionID]);
}

export function NativeChatNotificationReceiver({ projectID, sessionID }: SessionChatTarget) {
  const services = useAppServices();
  const publish = useContext(ChatNotificationContext)?.publish;
  const observation = useMemo(
    () =>
      Atom.make(
        services.nativeBridge.capabilities.platform === "macos"
          ? observeNativeNotificationActivations(services, ({ target }) => {
              if (
                target.kind === "session_prompt" &&
                target.projectID === projectID &&
                target.sessionID === sessionID
              )
                publish?.(target);
            })
          : Effect.succeed(null),
        { initialValue: null },
      ),
    [services, projectID, sessionID, publish],
  );
  useAtomMount(observation);
  return null;
}

export function observeNativeNotificationActivations(
  { nativeBridge, logger }: AppServices,
  activate: (notification: NativeNotificationActivation) => void,
) {
  return nativeBridge.notifications
    .activations(async () => logger.reportObservationOverflow("notification-activation"))
    .pipe(
      Stream.runForEach((value) =>
        Effect.sync(() => {
          activate(value);
        }),
      ),
      Effect.catch((error) =>
        Effect.promise(async () =>
          logger.append("warn", "Listening for native attention notification activation failed.", {
            error: errorMessage(error),
          }),
        ),
      ),
      Effect.as(null),
    );
}
