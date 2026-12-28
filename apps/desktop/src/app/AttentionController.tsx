import { useMemo } from "react";
import { useAtomMount, useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import { useRouter, useRouterState } from "@tanstack/react-router";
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
  useAtomMount(chatQuestionBatchSelection);
  const selectBatch = useAtomSet(chatQuestionBatchSelection);
  return useStableCallback(async (target: SessionChatTarget, uuid?: string) => {
    if (uuid === undefined) return openSessionChat(target);

    const displayedLocation = () => {
      const state = router.state;
      const chat = displayedChat(state);
      return chat?.projectID === target.projectID && chat.sessionID === target.sessionID
        ? state.location
        : null;
    };
    const current = displayedLocation();
    if (current === null) await openSessionChat(target);
    const location = current ?? displayedLocation();
    if (location !== null) selectBatch({ target, uuid, location });
  });
}

function displayedChat({ matches, location }: ReturnType<typeof useRouter>["state"]): SessionChatTarget | null {
  const chat = matches.find((match) => match.routeId === sessionChatRoutePath);
  const projectID = (chat ?? matches.find((match) => match.routeId === newChatRoutePath))?.params.projectId;
  const sessionID = displayedChatSessionID(location.state, projectID, chat?.params.sessionId);
  return projectID !== undefined && sessionID !== null ? { projectID, sessionID } : null;
}

export function RoutedNativeAttentionPicker() {
  const chat = useRouterState({ select: displayedChat });
  return <NativeAttentionPicker chat={chat} />;
}
