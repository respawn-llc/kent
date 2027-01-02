import { getRouteApi, Outlet, useLocation, useMatch } from "@tanstack/react-router";
import { lazy, Suspense, useEffect, useMemo } from "react";
import { useTranslation } from "react-i18next";

import { BoardRoute } from "@/features/board";
import { ChatDestination } from "@/features/chat";
import { createProjectTasksViewMemory, HomeRoute, ProjectTasksSurface } from "@/features/home";
import { StartupGate, useStartup } from "@/features/startup";
import { servicesForEndpoint } from "./startup/appEnvironment";
import { SpeechRecoveryProvider } from "@/shared/speech-input";
import { StandaloneTaskRoute } from "@/features/task-detail";
import { LoadingState } from "@/ui";
import { SettingsDestination } from "@/features/settings";
import { useQuery } from "@tanstack/react-query";
import { queryKeys, useAppServices, type HomeDestination } from "@/app-facade";
import { AppChrome } from "./AppChrome";
import { WindowChromeFrame } from "./WindowChromeFrame";
import {
  readBrowserStorage,
  readLastProjectRoute,
  sessionChatRoutePath,
  newChatRoutePath,
  useAppNavigation,
  useChatHistoryBookmark,
  SidebarRootOwner,
  useOwnedSidebarRoots,
  useSidebarShell,
  writeBrowserStorage,
  writeLastProjectRoute,
  appStorageKey,
  ChatQuestionBatchRoute,
  sessionChatHistoryStateSchema,
} from "@/app-facade";
import { RouteTransitionFrame } from "./RouteTransitionFrame";
import { useWindowChromeTitle } from "@/app-facade";
import { MainWindowNavigation } from "./MainWindowNavigation";
import { ChatNotificationScope, useChatNotificationIntent } from "./chatNotifications";

const LazyWorkflowEditorRoute = lazy(async () => {
  const module = await import("@/features/workflow-editor");
  return { default: module.WorkflowEditorRoute };
});

const LazyWorkflowLibraryRoute = lazy(async () => {
  const module = await import("@/features/workflows");
  return { default: module.WorkflowLibraryRoute };
});

const rootRouteApi = getRouteApi("__root__");
const homeRouteApi = getRouteApi("/");
const projectRouteApi = getRouteApi("/projects/$projectId");
const projectTasksRouteApi = getRouteApi("/projects/$projectId/tasks");
const workflowEditorRouteApi = getRouteApi("/workflows/$workflowId/editor");
const taskRouteApi = getRouteApi("/tasks/$taskId");
const chatRouteApi = getRouteApi(sessionChatRoutePath);
const newChatRouteApi = getRouteApi(newChatRoutePath);

const routeRestoreSessionKey = "desktop.routeRestoreChecked";
let routeRestoreCheckedFallback = false;

export function RootRoute() {
  const pathname = useLocation({ select: (location) => location.pathname });
  const { nativeBridge } = useAppServices();
  const startup = useStartup(servicesForEndpoint);
  const isNativeDialogWindow = pathname.startsWith("/native-dialog/");
  if (isNativeDialogWindow) {
    return (
      <StartupGate startup={startup}>
        <SpeechRecoveryProvider>
          <Outlet />
        </SpeechRecoveryProvider>
      </StartupGate>
    );
  }
  const application = (
    <StartupGate startup={startup} frame={WindowChromeFrame}>
      <SpeechRecoveryProvider>
        <ChatNotificationScope>
          <AppChrome>
            <RoutePersistence />
            <RouteTransitionFrame />
          </AppChrome>
        </ChatNotificationScope>
      </SpeechRecoveryProvider>
    </StartupGate>
  );
  return nativeBridge.app.isMainWindow() ? (
    <MainWindowNavigation startup={startup}>{application}</MainWindowNavigation>
  ) : (
    application
  );
}

function RoutePersistence() {
  const { storageNamespace } = useAppServices();
  const navigate = rootRouteApi.useNavigate();
  const homeMatch = useMatch({ from: "/", shouldThrow: false });
  const homeProjectId = homeMatch?.search.projectId ?? null;
  const isUnselectedHomeRoute =
    homeMatch !== undefined &&
    homeMatch.search.projectId === undefined &&
    homeMatch.search.view === undefined;
  const projectMatch = useMatch({ from: "/projects/$projectId", shouldThrow: false });
  const projectId = projectMatch?.params.projectId ?? null;
  const workflowId = projectMatch?.search.workflowId;

  useEffect(() => {
    if (storageNamespace === null) return;
    if (claimRouteRestoreCheck(appStorageKey(storageNamespace, routeRestoreSessionKey))) {
      const restored = readLastProjectRoute(storageNamespace);
      if (isUnselectedHomeRoute && restored !== null) {
        // Session restore is startup state hydration, not a user-initiated destination change, so it
        // intentionally bypasses the animated app navigation API.
        void (restored.kind === "home_project"
          ? navigate({
              to: "/",
              search: { projectId: restored.projectId },
              replace: true,
            })
          : navigate({
              to: "/projects/$projectId",
              params: { projectId: restored.projectId },
              search: { workflowId: restored.workflowId, taskId: "" },
              replace: true,
            }));
      }
    }
    if (homeProjectId !== null) {
      writeLastProjectRoute(storageNamespace, {
        kind: "home_project",
        projectId: homeProjectId,
      });
    } else if (projectId !== null) {
      writeLastProjectRoute(storageNamespace, { kind: "workflow_board", projectId, workflowId });
    }
  }, [homeProjectId, isUnselectedHomeRoute, projectId, workflowId, navigate, storageNamespace]);

  return null;
}

function claimRouteRestoreCheck(key: string): boolean {
  const stored = readBrowserStorage("session", key);
  if (!stored.ok) {
    const shouldRestore = !routeRestoreCheckedFallback;
    routeRestoreCheckedFallback = true;
    return shouldRestore;
  }
  if (stored.value !== null) {
    return false;
  }
  const written = writeBrowserStorage("session", key, "1");
  if (!written.ok) {
    const shouldRestore = !routeRestoreCheckedFallback;
    routeRestoreCheckedFallback = true;
    return shouldRestore;
  }
  return true;
}

export function ProjectRoute() {
  const params = projectRouteApi.useParams();
  const search = projectRouteApi.useSearch();
  useWindowChromeTitle(null);
  return (
    <BoardRoute projectId={params.projectId} selectedTaskId={search.taskId} workflowId={search.workflowId} />
  );
}

export function ProjectTasksRoute() {
  const { t } = useTranslation();
  const params = projectTasksRouteApi.useParams();
  useWindowChromeTitle(t("home.prototype.tasks"));
  const viewMemory = useMemo(() => createProjectTasksViewMemory(), [params.projectId]);
  return (
    <SidebarRootOwner>
      <section className="island-glass h-full min-h-0 overflow-hidden rounded-[var(--radius-xl)]">
        <ProjectTasksSurface key={params.projectId} projectID={params.projectId} viewMemory={viewMemory} />
      </section>
    </SidebarRootOwner>
  );
}

export function HomeShellRoute() {
  const search = homeRouteApi.useSearch();
  const services = useAppServices();
  const readiness = useQuery({
    queryKey: queryKeys.readiness,
    queryFn: async () => services.api.getReadiness(),
    enabled: false,
  });
  const destination: HomeDestination =
    search.view === "settings"
      ? { kind: "settings" }
      : search.projectId === undefined
        ? { kind: "inbox" }
        : { kind: "project", projectID: search.projectId };
  useWindowChromeTitle(null);
  return (
    <SettingsDestination
      active={destination.kind === "settings"}
      configPath={readiness.data?.globalConfigPath ?? null}
    >
      {({ page, sidebar }) => (
        <HomeRoute destination={destination} settingsPage={page} settingsSidebar={sidebar} />
      )}
    </SettingsDestination>
  );
}

export function WorkflowEditorShellRoute() {
  const params = workflowEditorRouteApi.useParams();
  const search = workflowEditorRouteApi.useSearch();
  useWindowChromeTitle(null);
  return (
    <Suspense fallback={<LoadingState appearanceDelayMs={0} chromePadding contentWidth="full" />}>
      <LazyWorkflowEditorRoute projectID={search.projectId} workflowID={params.workflowId} />
    </Suspense>
  );
}

export function WorkflowLibraryShellRoute() {
  const { t } = useTranslation();
  useWindowChromeTitle(t("workflowLibrary.title"));
  return (
    <Suspense fallback={<LoadingState appearanceDelayMs={0} />}>
      <LazyWorkflowLibraryRoute />
    </Suspense>
  );
}

export function TaskRoute() {
  const { t } = useTranslation();
  const params = taskRouteApi.useParams();
  useWindowChromeTitle(t("task.title"));
  return <StandaloneTaskRoute taskId={params.taskId} />;
}

export function ChatRoute() {
  const params = chatRouteApi.useParams();
  return (
    <ChatRouteOpening
      key={`${params.projectId}:${params.sessionId}`}
      projectID={params.projectId}
      sessionID={params.sessionId}
    />
  );
}

export function NewChatRoute() {
  const params = newChatRouteApi.useParams();
  const { agentRole } = newChatRouteApi.useSearch();
  const historyState = useLocation({ select: (location) => location.state });
  const bookmark = sessionChatHistoryStateSchema.parse(historyState).sessionChat;
  const openingKey = bookmark?.projectID === params.projectId ? bookmark.openingID : undefined;
  return (
    <ChatRouteOpening
      key={openingKey ?? params.projectId}
      projectID={params.projectId}
      sessionID={null}
      initialAgentRole={agentRole}
    />
  );
}

function ChatRouteOpening({
  projectID,
  sessionID,
  initialAgentRole,
}: Readonly<{ projectID: string; sessionID: string | null; initialAgentRole?: string | undefined }>) {
  const bookmark = useChatHistoryBookmark(projectID, sessionID);
  return (
    <SidebarRootOwner key={bookmark.generation}>
      <ChatRouteContent
        projectID={projectID}
        sessionID={sessionID}
        bookmark={bookmark}
        initialAgentRole={initialAgentRole}
      />
    </SidebarRootOwner>
  );
}

function ChatRouteContent({
  projectID,
  bookmark,
  sessionID,
  initialAgentRole,
}: Readonly<{
  projectID: string;
  bookmark: ReturnType<typeof useChatHistoryBookmark>;
  sessionID: string | null;
  initialAgentRole?: string | undefined;
}>) {
  const notification = useChatNotificationIntent();
  const appNavigation = useAppNavigation();
  const { open, release } = useOwnedSidebarRoots();
  const { currentSurface } = useSidebarShell();
  const location = useLocation({ structuralSharing: false });
  const batchRoute = useMemo(
    () => ({
      location,
      reveal: () => {
        if (sessionID === null && currentSurface()?.mode === "overlay") release();
      },
    }),
    [currentSurface, location, release, sessionID],
  );
  const navigation = {
    projectID,
    openTask: (taskID: string) => {
      open({ kind: "taskDetail", taskID });
    },
    openParentSession: async (previousSessionID: string) =>
      appNavigation.openSessionChat({ projectID, sessionID: previousSessionID }),
    openEditedSession: async (editedSessionID: string) =>
      appNavigation.openSessionChat({ projectID, sessionID: editedSessionID }),
  };
  return (
    <ChatQuestionBatchRoute.Provider value={batchRoute}>
      <ChatDestination
        opening={
          bookmark.sessionID === null
            ? { kind: "new_chat", projectID, workspace: null, initialAgentRole }
            : { kind: "session", projectID, sessionID: bookmark.sessionID }
        }
        navigation={navigation}
        notification={notification}
        onSessionDelivered={bookmark.delivered}
        onPopOutCreated={appNavigation.back}
      />
    </ChatQuestionBatchRoute.Provider>
  );
}
