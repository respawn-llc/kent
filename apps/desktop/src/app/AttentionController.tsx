import { useMemo } from "react";
import { useAtomMount, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import { useLocation, useMatch } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import {
  SidebarRootOwner,
  useOwnedSidebarRoots,
  useAppServices,
  useStatusController,
  useWindowFocus,
  useAppNavigation,
  sessionChatRoutePath,
  newChatRoutePath,
  displayedChatSessionID,
  useDesktopSettings,
} from "@/app-facade";
import { useStableCallback } from "@/ui";
import {
  createAttentionPermission,
  createAttentionViewModel,
  createNativeAttentionActivation,
} from "./AttentionViewModel";
import { NativeAttentionChat } from "./NativeAttentionWindow";
import { NativeChatNotificationReceiver, useOpenAttentionSession } from "./chatNotifications";

export function AttentionController() {
  const { notifications } = useAppServices().nativeBridge;
  return (
    <SidebarRootOwner>
      {"observe" in notifications ? <MainNativeAttention /> : <OwnedAttentionController />}
    </SidebarRootOwner>
  );
}

function OwnedAttentionController() {
  const services = useAppServices();
  const client = useQueryClient();
  const { t } = useTranslation();
  const status = useStatusController();
  const roots = useOwnedSidebarRoots();
  const focused = useWindowFocus();
  const settings = useDesktopSettings();
  const navigation = useAppNavigation();
  const inputs = useStableCallback(() => ({ focused, delivery: settings.saved.notifications }));
  const openSessionChat = useStableCallback(navigation.openSessionChat);
  const description = useMemo(
    () =>
      createAttentionViewModel({
        services,
        client,
        t,
        status,
        roots,
        inputs,
        openSessionChat,
      }),
    [services, client, t, status, roots, inputs, openSessionChat],
  );
  const model = useAtomValue(description);
  useAtomMount(model.surfaces);
  useAtomSuspense(model.deliver);
  useAtomSuspense(model.activate);
  useAtomSuspense(model.remove);
  useAtomSuspense(model.refresh);
  useAtomSuspense(model.reportFailure);
  useAtomSuspense(model.inbox);
  useAtomSuspense(model.activation);
  useAtomSuspense(model.permission);
  return null;
}

function MainNativeAttention() {
  const services = useAppServices();
  const status = useStatusController();
  const { t } = useTranslation();
  const roots = useOwnedSidebarRoots();
  const openSessionChat = useOpenAttentionSession(useAppNavigation().openSessionChat);
  const activation = useMemo(
    () => createNativeAttentionActivation({ services, roots, openSessionChat, status, t }),
    [services, roots, openSessionChat, status, t],
  );
  const permission = useMemo(() => createAttentionPermission(services), [services]);
  useAtomSuspense(activation.activate);
  useAtomSuspense(activation.observation);
  useAtomSuspense(permission);
  return null;
}

export function RoutedNativeAttentionChat() {
  const { nativeBridge } = useAppServices();
  const chatMatch = useMatch({ from: sessionChatRoutePath, shouldThrow: false });
  const newChatMatch = useMatch({ from: newChatRoutePath, shouldThrow: false });
  const historyState = useLocation({ select: (location) => location.state });
  const projectID = (chatMatch ?? newChatMatch)?.params.projectId;
  const routeSessionID = chatMatch?.params.sessionId;
  const sessionID = displayedChatSessionID(historyState, projectID, routeSessionID);
  return (
    <>
      <NativeAttentionChat
        chat={projectID !== undefined && sessionID !== null ? { projectID, sessionID } : null}
      />
      {!nativeBridge.app.isMainWindow() && <NativeChatNotificationReceiver sessionID={sessionID} />}
    </>
  );
}
