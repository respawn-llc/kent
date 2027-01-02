import { useLocation } from "@tanstack/react-router";
import { useMemo, useRef, type ReactNode, type RefObject } from "react";
import type { NativeMainNavigationRequest } from "@app/native-bridge";
import { useStableCallback } from "@/ui";
import { ChatDestination } from "@/features/chat";
import {
  ChatQuestionBatchRoute,
  SidebarRootOwner,
  useAppServices,
  openNativeChat,
  useStatusController,
  useAppNavigation,
} from "@/app-facade";
import { errorMessage } from "@/api";
import { useTranslation } from "react-i18next";
import { SidebarProvider } from "./sidebarProvider";
import { sidebarDestinationPolicy } from "./sidebarDestinationPolicy";
import { SidebarHost } from "./sidebar";
import { WindowChromeFrame } from "./WindowChromeFrame";
import { useChatNotificationIntent } from "./chatNotifications";
import { NewSessionShortcuts } from "./NewSessionShortcuts";
import { NativeAttentionChat } from "./NativeAttentionWindow";

export function NativeChatRoute({
  projectID,
  sessionID,
}: Readonly<{ projectID: string; sessionID: string }>) {
  const { nativeBridge } = useAppServices();
  const notification = useChatNotificationIntent();
  const location = useLocation({ structuralSharing: false });
  const batchRoute = useMemo(() => ({ location }), [location]);
  const appNavigation = useAppNavigation();
  const mainPaneRef = useRef<HTMLDivElement>(null);
  const { push } = useStatusController();
  const { t } = useTranslation();
  const reportFailure = useStableCallback((error: unknown, title: string) => {
    push({
      id: "native-chat-navigation-error",
      tone: "danger",
      title,
      body: errorMessage(error),
    });
  });
  const requestMainNavigation = useStableCallback(async (destination: NativeMainNavigationRequest) => {
    try {
      await nativeBridge.window.requestMainNavigation(destination);
    } catch (error) {
      reportFailure(error, t("states.error"));
    }
  });
  const openChildSession = useStableCallback(async (childSessionID: string) => {
    try {
      await openNativeChat(nativeBridge, { projectID, sessionID: childSessionID });
    } catch (error) {
      reportFailure(error, t("app.popOutError"));
    }
  });
  const navigation = useMemo(
    () => ({
      openTask: async (taskID: string) => requestMainNavigation({ kind: "taskDetail", taskID }),
      projectID,
      openParentSession: async (previousSessionID: string) => {
        await requestMainNavigation({
          kind: "sessionChat",
          projectID,
          sessionID: previousSessionID,
        });
      },
      openEditedSession: openChildSession,
    }),
    [projectID, requestMainNavigation, openChildSession],
  );
  return (
    <SidebarProvider policy={sidebarDestinationPolicy} mainPaneRef={mainPaneRef}>
      <NativeAttentionChat chat={{ projectID, sessionID }} />
      <NewSessionShortcuts
        source={{ kind: "session", projectID, sessionID }}
        openNewChat={appNavigation.openNewChat}
      />
      <NativeChatFrame sessionID={sessionID} mainPaneRef={mainPaneRef}>
        <SidebarRootOwner>
          <ChatQuestionBatchRoute.Provider value={batchRoute}>
            <ChatDestination
              opening={{ kind: "session", projectID, sessionID }}
              navigation={navigation}
              notification={notification}
              openCreatedSession={openChildSession}
            />
          </ChatQuestionBatchRoute.Provider>
        </SidebarRootOwner>
      </NativeChatFrame>
    </SidebarProvider>
  );
}

function NativeChatFrame({
  children,
  sessionID,
  mainPaneRef,
}: Readonly<{ children: ReactNode; sessionID: string; mainPaneRef: RefObject<HTMLDivElement | null> }>) {
  return (
    <WindowChromeFrame defaultTitle={sessionID}>
      <div
        className="min-h-0 min-w-0 flex-1 overflow-visible"
        ref={mainPaneRef}
        data-testid="app-main-content"
      >
        {children}
      </div>
      <SidebarHost />
    </WindowChromeFrame>
  );
}
