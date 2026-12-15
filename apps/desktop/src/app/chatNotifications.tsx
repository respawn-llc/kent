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
  newChatRoutePath,
  resolveChatHistorySessionID,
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
  entryIndex: number;
}>;

const ChatNotificationContext = createContext<Readonly<{
  pending: PendingNotification | null;
  publish(target: NativeNotificationSessionTarget): void;
  consume(pending: PendingNotification): void;
}> | null>(null);

export function ChatNotificationScope({ children }: Readonly<{ children: ReactNode }>) {
  const router = useRouter();
  const pathname = useLocation({ select: (location) => location.pathname });
  const entryIndex = useLocation({ select: (location) => location.state.__TSR_index });
  const [pending, setPending] = useState<PendingNotification | null>(null);
  const belongsToEntry =
    pending !== null && pending.pathname === pathname && pending.entryIndex === entryIndex;
  if (pending !== null && !belongsToEntry) setPending(null);
  const consume = useCallback((handled: PendingNotification) => {
    setPending((current) => (current === handled ? null : current));
  }, []);
  const publish = useCallback(
    (target: NativeNotificationSessionTarget) => {
      const { pathname, state } = router.state.location;
      setPending({ target, pathname, entryIndex: state.__TSR_index });
    },
    [router],
  );
  const context = useMemo(
    () => ({ pending: belongsToEntry ? pending : null, publish, consume }),
    [belongsToEntry, pending, publish, consume],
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
    const isCurrentSession = () => {
      const { location, matches } = router.state;
      return matches.some((route) => {
        if (route.routeId !== sessionChatRoutePath && route.routeId !== newChatRoutePath) return false;
        return (
          resolveChatHistorySessionID(
            location.state,
            route.params.projectId,
            route.routeId === sessionChatRoutePath ? route.params.sessionId : null,
          ) === target.sessionID
        );
      });
    };
    if (!isCurrentSession()) {
      await openSessionChat(target);
      if (!isCurrentSession()) return;
    }
    scope.publish({ kind: "session_prompt", ...target, action });
  });
}

export function useChatNotificationIntent(): ChatNotificationIntent | null {
  const scope = useContext(ChatNotificationContext);
  const pending = scope?.pending ?? null;
  const consume = scope?.consume;
  return useMemo(() => {
    if (pending === null || consume === undefined) return null;
    return {
      target: pending.target,
      action: pending.target.action,
      consume: () => {
        consume(pending);
      },
    };
  }, [pending, consume]);
}

export function NativeChatNotificationReceiver({ sessionID }: Pick<SessionChatTarget, "sessionID">) {
  const services = useAppServices();
  const publish = useContext(ChatNotificationContext)?.publish;
  const observation = useMemo(
    () =>
      Atom.make(
        services.nativeBridge.capabilities.platform === "macos"
          ? observeNativeNotificationActivations(services, ({ target }) => {
              if (target.kind === "session_prompt" && target.sessionID === sessionID) publish?.(target);
            })
          : Effect.succeed(null),
        { initialValue: null },
      ),
    [services, sessionID, publish],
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
