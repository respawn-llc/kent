import { useLayoutEffect, useMemo } from "react";
import { useAtomMount, useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import { useLocation, useMatch, useRouter } from "@tanstack/react-router";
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
  chatQuestionBatchSelection,
  useDesktopSettings,
  type SessionChatTarget,
} from "@/app-facade";
import { useStableCallback } from "@/ui";
import {
  createAttentionPermission,
  createAttentionViewModel,
  createNativeAttentionActivation,
} from "./AttentionViewModel";
import { NativeAttentionPicker } from "./NativeAttentionWindow";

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
  const inputs = useStableCallback(() => ({ focused, delivery: settings.saved.notifications }));
  const openSessionChat = useAttentionChatOpening();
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
  const roots = useOwnedSidebarRoots();
  const openSessionChat = useAttentionChatOpening();
  const activation = useMemo(
    () => createNativeAttentionActivation({ services, roots, openSessionChat }),
    [services, roots, openSessionChat],
  );
  const permission = useMemo(() => createAttentionPermission(services), [services]);
  useAtomSuspense(activation.activate);
  useAtomSuspense(activation.observation);
  useAtomSuspense(permission);
  return null;
}

function useAttentionChatOpening() {
  const { openSessionChat } = useAppNavigation();
  const router = useRouter();
  const locationKey = useLocation({ select: (location) => location.state.__TSR_key });
  useAtomMount(chatQuestionBatchSelection);
  const selectBatch = useAtomSet(chatQuestionBatchSelection);
  useLayoutEffect(() => {
    selectBatch((intent) => (intent?.locationKey === locationKey ? intent : null));
  }, [locationKey, selectBatch]);
  return useStableCallback(async (target: SessionChatTarget, uuid?: string) => {
    if (uuid === undefined) return openSessionChat(target);

    const displayedLocationKey = () => {
      const { matches, location } = router.state;
      const chat = matches.find((match) => match.routeId === sessionChatRoutePath);
      const project = chat ?? matches.find((match) => match.routeId === newChatRoutePath);
      const projectID = project?.params.projectId;
      const sessionID = displayedChatSessionID(location.state, projectID, chat?.params.sessionId);
      return projectID === target.projectID && sessionID === target.sessionID
        ? location.state.__TSR_key
        : undefined;
    };
    if (displayedLocationKey() === undefined) await openSessionChat(target);
    const key = displayedLocationKey();
    if (key !== undefined) selectBatch({ target, uuid, locationKey: key });
  });
}

export function RoutedNativeAttentionPicker() {
  const chatMatch = useMatch({ from: sessionChatRoutePath, shouldThrow: false });
  const newChatMatch = useMatch({ from: newChatRoutePath, shouldThrow: false });
  const historyState = useLocation({ select: (location) => location.state });
  const projectID = (chatMatch ?? newChatMatch)?.params.projectId;
  const routeSessionID = chatMatch?.params.sessionId;
  const sessionID = displayedChatSessionID(historyState, projectID, routeSessionID);
  return (
    <NativeAttentionPicker
      chat={projectID !== undefined && sessionID !== null ? { projectID, sessionID } : null}
    />
  );
}
