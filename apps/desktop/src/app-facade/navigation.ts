import { useNavigate, useRouter, useRouterState, type RouterHistory } from "@tanstack/react-router";
import { createContext, useCallback, useContext, useMemo } from "react";
import { nativeObservation } from "@app/native-bridge";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import { runNavigationTransition } from "./navigationTransitions";
import { parseSessionLink } from "./sessionLink";
import type { SessionChatCatalogOrigin, SessionChatHistoryState } from "./sessionChatHistory";
import { useAppServices } from "./useAppServices";
import { useStatusController } from "./useStatusController";

type NavigationStackAction = "PUSH" | "REPLACE" | "FORWARD" | "BACK" | "GO";

export const sessionChatRoutePath = "/projects/$projectId/sessions/$sessionId" as const;
export const newChatRoutePath = "/projects/$projectId/chat" as const;

export type { SessionChatCatalogOrigin, SessionChatHistoryState } from "./sessionChatHistory";

export type SessionChatTarget = Readonly<{
  projectID: string;
  sessionID: string;
  catalogOrigin?: SessionChatCatalogOrigin;
}>;

export type SessionChatOpeningIntent = "ordinary" | "native_window";
export type HomeDestination =
  | Readonly<{ kind: "inbox" }>
  | Readonly<{ kind: "project"; projectID: string }>
  | Readonly<{ kind: "settings" }>;

export type AppNavigation = Readonly<{
  back(): Promise<void>;
  forward(): Promise<void>;
  openHome(): Promise<void>;
  openSettings(): Promise<void>;
  selectHomeProject(projectID: string | null): Promise<void>;
  openProjectTasks(projectID: string): Promise<void>;
  openProject(projectID: string, workflowID?: string): Promise<void>;
  openWorkflowEditor(input: Readonly<{ workflowID: string; projectID?: string | undefined }>): Promise<void>;
  openWorkflowLibrary(): Promise<"completed" | "failed">;
  openTask(taskID: string): Promise<void>;
  replaceTask(taskID: string): Promise<void>;
  openProjectTask(projectID: string, workflowID: string, taskID: string): Promise<void>;
  openSessionChat(target: SessionChatTarget): Promise<void>;
  openSessionLink(url: string): Promise<void>;
  openNewChat(projectID: string, agentRole?: string): Promise<void>;
  closeProjectTask(projectID: string, workflowID?: string): Promise<void>;
}>;

export type NavigationStackState = Readonly<{
  canGoBack: boolean;
  canGoForward: boolean;
  hasHistory: boolean;
}>;
export const NavigationStackContext = createContext<NavigationStackState | null>(null);

export function navigationHistoryChanges(history: RouterHistory, reportOverflow: () => Promise<void>) {
  type Change = Parameters<Parameters<typeof history.subscribe>[0]>[0];
  return nativeObservation<Change>(async (emit) => history.subscribe(emit), reportOverflow);
}

export function useAppNavigation(): AppNavigation {
  const navigate = useNavigate();
  const router = useRouter();
  const location = useRouterState({
    select: (state) => ({
      pathname: state.location.pathname,
      searchStr: state.location.searchStr,
    }),
  });
  const { api, logger, nativeBridge } = useAppServices();
  const status = useStatusController();
  const { t } = useTranslation();
  const runNavigation = useCallback(
    async (action: () => Promise<void>): Promise<"completed" | "failed"> => {
      try {
        await runNavigationTransition(action);
        return "completed";
      } catch (error) {
        await logger.append("warn", "Navigation failed", { error: errorMessage(error) });
        return "failed";
      }
    },
    [logger],
  );
  const runImmediateNavigation = useCallback(
    async (action: () => Promise<void>): Promise<void> => {
      try {
        await action();
      } catch (error) {
        await logger.append("warn", "Navigation failed", { error: errorMessage(error) });
      }
    },
    [logger],
  );
  const openSessionChat = useCallback(
    async (target: SessionChatTarget) => {
      const sessionChatState: SessionChatHistoryState = {
        sessionChat: {
          catalogOrigin: target.catalogOrigin ?? null,
          projectID: target.projectID,
        },
      };
      await runNavigation(async () => {
        await navigate({
          to: sessionChatRoutePath,
          params: { projectId: target.projectID, sessionId: target.sessionID },
          state: (previous) => ({
            ...previous,
            ...sessionChatState,
          }),
        });
      });
    },
    [navigate, runNavigation],
  );
  const openSessionLinkTarget = useCallback(
    async (sessionID: string): Promise<void> => {
      const attempt = async (): Promise<void> => {
        status.push({
          id: "session-link-opening",
          tone: "info",
          title: t("app.sessionLink.opening"),
          durationMs: Number.POSITIVE_INFINITY,
        });
        try {
          const resolution = await api.resolveSessionLink(sessionID);
          status.dismiss("session-link-opening");
          if (resolution.kind === "unavailable") {
            status.push({
              id: "session-link-unavailable",
              tone: "danger",
              title: t("app.sessionLink.unavailable"),
            });
            return;
          }
          await openSessionChat({
            projectID: resolution.projectID,
            sessionID: resolution.sessionID,
          });
        } catch (error) {
          status.dismiss("session-link-opening");
          await logger.append("warn", "Session link lookup failed.", {
            error: errorMessage(error),
          });
          status.push({
            id: "session-link-retry",
            tone: "danger",
            title: t("states.error"),
            body: errorMessage(error),
            actionLabel: t("app.retry"),
            onAction: () => {
              status.dismiss("session-link-retry");
              void attempt();
            },
          });
        }
      };
      await attempt();
    },
    [api, logger, openSessionChat, status, t],
  );
  const openSessionLink = useCallback(
    async (url: string): Promise<void> => {
      const parsed = parseSessionLink(url);
      if (parsed.kind === "invalid") {
        status.push({
          id: "session-link-invalid",
          tone: "danger",
          title: t("states.error"),
          body: t("app.sessionLink.invalid"),
        });
        return;
      }
      if (!nativeBridge.app.isMainWindow()) {
        await nativeBridge.window.requestMainNavigation({ kind: "sessionLink", url });
        return;
      }
      await openSessionLinkTarget(parsed.sessionID);
    },
    [nativeBridge, openSessionLinkTarget, status, t],
  );
  return useMemo(
    () => ({
      async back() {
        await runNavigation(async () => {
          router.history.back();
        });
      },
      async forward() {
        await runNavigation(async () => {
          router.history.forward();
        });
      },
      async openHome() {
        if (isHomeLocation(location.pathname, location.searchStr, null)) {
          return;
        }
        if (location.pathname === "/") {
          await runImmediateNavigation(async () => {
            await navigate({ to: "/", search: {} });
          });
          return;
        }
        await runNavigation(async () => {
          await navigate({ to: "/", search: {} });
        });
      },
      async openSettings() {
        await runImmediateNavigation(async () => {
          await navigate({ to: "/", search: { view: "settings" } });
        });
      },
      async selectHomeProject(projectID) {
        if (isHomeLocation(location.pathname, location.searchStr, projectID)) {
          return;
        }
        await runImmediateNavigation(async () => {
          await navigate({ to: "/", search: projectID === null ? {} : { projectId: projectID } });
        });
      },
      async openProjectTasks(projectID) {
        if (location.pathname === `/projects/${projectID}/tasks`) {
          return;
        }
        await runNavigation(async () => {
          await navigate({ to: "/projects/$projectId/tasks", params: { projectId: projectID } });
        });
      },
      async openProject(projectID, workflowID) {
        if (
          location.pathname === `/projects/${projectID}` &&
          searchValue(location.searchStr, "workflowId") === (workflowID ?? null) &&
          searchValue(location.searchStr, "taskId") === null
        ) {
          return;
        }
        await runNavigation(async () => {
          await navigate({
            to: "/projects/$projectId",
            params: { projectId: projectID },
            search: { workflowId: workflowID, taskId: "" },
          });
        });
      },
      async openWorkflowEditor(input) {
        await runNavigation(async () => {
          await navigate({
            to: "/workflows/$workflowId/editor",
            params: { workflowId: input.workflowID },
            search: { projectId: input.projectID ?? "" },
          });
        });
      },
      async openWorkflowLibrary() {
        return runNavigation(async () => {
          await navigate({ to: "/workflows" });
        });
      },
      async openTask(taskID) {
        await runNavigation(async () => {
          await navigate({ to: "/tasks/$taskId", params: { taskId: taskID } });
        });
      },
      async replaceTask(taskID) {
        await runImmediateNavigation(async () => {
          await navigate({
            to: "/tasks/$taskId",
            params: { taskId: taskID },
            replace: true,
          });
        });
      },
      async openProjectTask(projectID, workflowID, taskID) {
        await runImmediateNavigation(async () => {
          await navigate({
            to: "/projects/$projectId",
            params: { projectId: projectID },
            search: { workflowId: workflowID, taskId: taskID },
          });
        });
      },
      openSessionChat,
      openSessionLink,
      async openNewChat(projectID, agentRole) {
        await runNavigationTransition(async () => {
          await navigate({
            to: newChatRoutePath,
            params: { projectId: projectID },
            search: agentRole === undefined ? {} : { agentRole },
            state: (previous) => ({
              ...previous,
              sessionChat: {
                projectID,
                openingID: crypto.randomUUID(),
                catalogOrigin: { category: "main" },
                deliveredSessionID: null,
              },
            }),
          });
        });
      },
      async closeProjectTask(projectID, workflowID) {
        await runImmediateNavigation(async () => {
          await navigate({
            to: "/projects/$projectId",
            params: { projectId: projectID },
            search: { workflowId: workflowID, taskId: "" },
          });
        });
      },
    }),
    [
      location.pathname,
      location.searchStr,
      navigate,
      openSessionChat,
      openSessionLink,
      router.history,
      runImmediateNavigation,
      runNavigation,
    ],
  );
}

function isHomeLocation(pathname: string, searchStr: string, projectID: string | null): boolean {
  return (
    pathname === "/" &&
    searchValue(searchStr, "view") === null &&
    searchValue(searchStr, "projectId") === projectID
  );
}

function searchValue(searchStr: string, key: string): string | null {
  const value = new URLSearchParams(searchStr).get(key);
  return value === null || value.length === 0 ? null : value;
}

export function useNavigationStackState(): NavigationStackState {
  const state = useContext(NavigationStackContext);
  if (state === null) throw new Error("SessionChatCatalogReturnProvider is required.");
  return state;
}

export function nextReachableHistoryIndex(
  currentMax: number,
  action: NavigationStackAction,
  nextIndex: number,
): number {
  return action === "PUSH" ? nextIndex : Math.max(currentMax, nextIndex);
}
