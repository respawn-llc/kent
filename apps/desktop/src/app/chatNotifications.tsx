import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from "react";
import { useLocation, useRouter } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { useAtomMount } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import type {
  NativeNotificationActivation,
  NativeNotificationSessionTarget,
  SessionNotificationAction,
} from "@app/native-bridge";
import { observeAttentionActivation } from "./AttentionViewModel";
import {
  newChatRoutePath,
  displayedChatSessionID,
  sessionChatRoutePath,
  useAppServices,
  useStatusController,
  type AppNavigation,
  type SessionChatTarget,
} from "@/app-facade";
import type { ChatNotificationIntent } from "@/features/chat";
import { useStableCallback } from "@/ui";

type AddressedSession = NativeNotificationSessionTarget & Readonly<{ action: SessionNotificationAction }>;
type PendingNotification = Readonly<{
  target: AddressedSession;
  pathname: string;
  entryIndex: number;
}>;

const ChatNotificationContext = createContext<Readonly<{
  pending: PendingNotification | null;
  publish(target: AddressedSession): void;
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
    (target: AddressedSession) => {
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
          displayedChatSessionID(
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

export function NativeChatNotificationReceiver({ sessionID }: Readonly<{ sessionID: string | null }>) {
  const services = useAppServices();
  const status = useStatusController();
  const { t } = useTranslation();
  const publish = useContext(ChatNotificationContext)?.publish;
  const activate = useStableCallback(({ target }: NativeNotificationActivation) => {
    if (target.kind === "session_prompt" && target.sessionID === sessionID && target.action !== undefined)
      publish?.({ ...target, action: target.action });
  });
  const observation = useMemo(
    () =>
      Atom.make(
        services.nativeBridge.capabilities.platform === "macos"
          ? observeAttentionActivation({ services, status, t }, activate)
          : Effect.succeed(null),
        { initialValue: null },
      ),
    [services, status, t, activate],
  );
  useAtomMount(observation);
  return null;
}
