import { useMemo, type ReactNode } from "react";
import { PictureInPicture } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useBlocker } from "@tanstack/react-router";
import type { ChatDestinationOpening } from "./ChatDestinationViewModel";
import {
  ChatRuntimeProvider,
  useAppServices,
  useChatRuntimePresentation,
  useStatusController,
} from "@/app-facade";
import { useQueryClient } from "@tanstack/react-query";
import { useAtomValue } from "@effect/atom-react";
import type { TFunction } from "i18next";
import { ChatShell, type ChatShellState } from "./ChatShell";
import { ChatComposer } from "./ChatComposer";
import { ChatComposerSurface } from "./ChatComposerSurface";
import { useChatDestination } from "./useChatDestination";
import type { ChatDestinationNavigation } from "./useChatSettings";
import { ChatWorkspaceChip } from "./ChatWorkspaceChip";
import { IconTooltipButton, Spinner, useDelayedAppearance } from "@/ui";
import { GoalAffordance } from "./goal";
import {
  createChatMessageEditViewModel,
  useChatMessageEditActions,
} from "./messageRows/ChatMessageEditViewModel";
import { ChatTranscriptContent } from "./ChatTranscriptContent";
import { WorktreeControl } from "./WorktreeControl";
import { useWorktreeList } from "./useWorktreeList";
import { worktreeListFailureMessage } from "./worktreeErrorMessage";
import { ChatProcessesChip } from "./ChatProcessesChip";
import { chatOperationFailureMessage } from "./chatSettingsPresentation";
import { useSessionSettingsObservation } from "./useSessionSettingsObservation";
import { SpeechDestinationProvider } from "@/shared/speech-input";
import { ChatHistoryControls } from "./ChatHistoryControls";
import { useChatHistoryControls, type ChatHistoryControlsModel } from "./useChatHistoryControls";

export function ChatDestination(props: Parameters<typeof ChatDestinationContent>[0]) {
  return (
    <SpeechDestinationProvider>
      <ChatDestinationContent {...props} />
    </SpeechDestinationProvider>
  );
}

function ChatDestinationContent(
  props: Readonly<{
    opening: ChatDestinationOpening;
    navigation: ChatDestinationNavigation;
    onSessionDelivered?(sessionID: string): void;
    onPopOutCreated?(projectID: string): Promise<void>;
    openCreatedSession?(sessionID: string): Promise<void>;
  }>,
) {
  const destination = useChatDestination(props);
  const historyControls = useChatHistoryControls();
  const { target, settings, composer } = destination;
  useBlocker({ enableBeforeUnload: false, shouldBlockFn: async () => !(await composer.flushDraft()) });
  const { api, logger } = useAppServices();
  const openingVisible = useDelayedAppearance();
  const openingPending =
    destination.workspaceUnresolved || !("settingsChip" in settings) || composer.draft.kind === "loading";
  const host = useMemo(
    () => ({
      logger,
      ...composer.observation,
      ...destination.worktreeObservation,
      transcriptSelection: historyControls.selection,
    }),
    [logger, composer.observation, destination.worktreeObservation, historyControls.selection],
  );
  const chips = (
    <div className="flex min-w-0 items-center gap-[var(--space-1)]">
      {openingPending && openingVisible && <Spinner size="sm" testID="chat-opening-controls" />}
      {"settingsChip" in settings ? settings.settingsChip : null}
    </div>
  );
  return (
    <ChatRuntimeProvider api={api} target={target?.kind === "session" ? target : null} host={host}>
      <ChatDestinationShell
        historyControls={historyControls}
        destination={destination}
        chips={chips}
        openingVisible={openingVisible}
        navigation={props.navigation}
        onPopOutCreated={props.onPopOutCreated}
      />
    </ChatRuntimeProvider>
  );
}

function ChatDestinationShell({
  historyControls,
  destination,
  chips,
  openingVisible,
  navigation,
  onPopOutCreated,
}: Readonly<{
  historyControls: ChatHistoryControlsModel;
  destination: ReturnType<typeof useChatDestination>;
  chips: ReactNode;
  openingVisible: boolean;
  navigation: ChatDestinationNavigation;
  onPopOutCreated: ((projectID: string) => Promise<void>) | undefined;
}>) {
  const { sessionName, goal, mainView, activeProcessCount } = useChatRuntimePresentation();
  const { t } = useTranslation();
  const { api, nativeBridge } = useAppServices();
  const client = useQueryClient();
  const { push } = useStatusController();
  const target = destination.target?.kind === "session" ? destination.target : null;
  useSessionSettingsObservation(target, destination.settingsModel);
  const executionTarget = mainView.kind === "session" ? (mainView.data?.executionTarget ?? null) : null;
  const worktreeScope = useAtomValue(destination.worktreeBinding.scope);
  const worktrees = useWorktreeList(worktreeScope, executionTarget, "chat-label");
  const newGoal = destination.goalState;
  const shownGoal =
    target !== null
      ? goal
      : newGoal.kind === "unresolved" && newGoal.ready
        ? { goal: null, availability: newGoal.availability }
        : null;
  const chromeTitle = chatChromeTitle({
    target,
    temporaryName: destination.temporaryName,
    sessionName,
    mainView,
    t,
  });
  const editModel = useMemo(
    () => createChatMessageEditViewModel({ api: api.chat, client, target, t, push }),
    [api, client, target, t, push],
  );
  const edit = useChatMessageEditActions(editModel);
  const editRequest = useAtomValue(editModel.request);
  const state: ChatShellState = editRequest.isPending
    ? { kind: "loading" }
    : chatReadState(destination, mainView, worktrees, t);
  const popOutAction = useMemo(
    () =>
      target === null || onPopOutCreated === undefined || !nativeBridge.capabilities.dialogWindows ? null : (
        <IconTooltipButton
          label={t("app.popOut")}
          tooltip={t("app.popOut")}
          size="icon-sm"
          variant="ghost"
          disabled={destination.popOutRequest.isPending || editRequest.isPending}
          onClick={() => {
            destination.popOut({
              flushDraft: destination.composer.flushDraft,
              onCreated: onPopOutCreated,
              editRequest: editModel.request,
            });
          }}
        >
          {destination.popOutRequest.isPending ? (
            <Spinner size="sm" />
          ) : (
            <PictureInPicture size={16} strokeWidth={1.125} />
          )}
        </IconTooltipButton>
      ),
    [
      target,
      onPopOutCreated,
      nativeBridge.capabilities.dialogWindows,
      t,
      destination.popOutRequest.isPending,
      destination.popOut,
      destination.composer.flushDraft,
      editRequest.isPending,
      editModel.request,
    ],
  );
  const chromeAction = useMemo(
    () => (
      <>
        <ChatHistoryControls {...historyControls} />
        {popOutAction}
      </>
    ),
    [historyControls, popOutAction],
  );
  return (
    <ChatComposerSurface composer={destination.composer} enabled={!editRequest.isPending}>
      <ChatShell
        selectedSession={destination.target}
        sessionName={chromeTitle}
        state={state}
        chromeAction={chromeAction}
        content={(_, bottomInset) => (
          <ChatTranscriptContent
            target={target}
            effectiveWorkdir={executionTarget?.effectiveWorkdir ?? null}
            bottomInset={bottomInset}
            openingVisible={openingVisible}
            edit={{
              onEdit: (item) => {
                edit.activate({
                  item,
                  draft: destination.composer.text,
                  onSuccess: async ({ sessionID }) => navigation.openEditedSession(sessionID),
                });
              },
            }}
          />
        )}
        composer={(_, layout) => (
          <ChatComposer
            {...layout}
            historyControls={historyControls}
            editorRef={destination.editorRef}
            settings={destination.settings}
            settingsChip={chips}
            controls={
              <>
                {destination.workspace !== null && (
                  <div className="chat-composer-worktree">
                    <ChatWorkspaceChip
                      catalog={destination.workspaceCatalog}
                      open={destination.workspaceOpen}
                      setOpen={destination.setWorkspaceOpen}
                      selected={destination.workspace}
                      pending={destination.firstActionPending}
                      loading={false}
                      select={destination.selectWorkspace}
                    />
                  </div>
                )}
                {worktreeScope !== null && (
                  <WorktreeControl
                    projectID={destination.projectID}
                    chat={destination.worktreeBinding}
                    target={executionTarget}
                    query={worktrees}
                    openSession={navigation.openParentSession}
                  />
                )}
                {shownGoal !== null && <GoalAffordance goal={shownGoal} onActivate={destination.openGoal} />}
                {target !== null && (
                  <ChatProcessesChip key={target.sessionID} target={target} count={activeProcessCount} />
                )}
              </>
            }
          />
        )}
      />
      {destination.commandPresentation}
    </ChatComposerSurface>
  );
}

function chatChromeTitle({
  target,
  temporaryName,
  sessionName,
  mainView,
  t,
}: Readonly<{
  target: Extract<ChatDestinationOpening, { kind: "session" }> | null;
  temporaryName: string | null;
  sessionName: string | null;
  mainView: ReturnType<typeof useChatRuntimePresentation>["mainView"];
  t: TFunction;
}>): string | null {
  if (target === null) return temporaryName ?? t("chat.newSessionTitle");
  if (mainView.kind === "session" && mainView.data?.category === "main" && mainView.data.sessionName === null)
    return t("chat.newSessionTitle");
  return sessionName;
}

function chatReadState(
  destination: ReturnType<typeof useChatDestination>,
  mainView: ReturnType<typeof useChatRuntimePresentation>["mainView"],
  worktrees: ReturnType<typeof useWorktreeList>,
  t: TFunction,
): ChatShellState {
  const readFailure = (error: unknown, onRetry: () => void): ChatShellState => ({
    kind: "error",
    diagnostic: chatOperationFailureMessage(t, error, "opening", "full"),
    onRetry,
  });
  const { settings, composer } = destination;
  if ("error" in settings) return readFailure(settings.error, settings.retry);
  if (composer.draft.kind === "failed") return readFailure(composer.draft.error, composer.retryDraft);
  if (mainView.kind === "session" && mainView.status === "error")
    return readFailure(mainView.error, () => {
      mainView.retry();
    });
  if (composer.pending.query.isError)
    return readFailure(composer.pending.query.error, composer.pending.refresh);
  const workspaceFailure = workspaceReadFailure(destination, t);
  if (workspaceFailure !== null) return workspaceFailure;
  if (worktrees.isError)
    return {
      kind: "error",
      diagnostic: worktreeListFailureMessage(worktrees.error, t, "full"),
      onRetry: worktrees.refresh,
    };
  return { kind: "ready" };
}

function workspaceReadFailure(
  destination: ReturnType<typeof useChatDestination>,
  t: TFunction,
): ChatShellState | null {
  const catalog = destination.workspaceCatalog;
  if (
    !(destination.workspaceUnresolved || destination.workspaceOpen) ||
    !(catalog.isError || destination.defaultWorkspaceMissing) ||
    catalog.isFetchNextPageError ||
    catalog.isFetchPreviousPageError
  )
    return null;
  return {
    kind: "error",
    diagnostic: catalog.isError
      ? chatOperationFailureMessage(t, catalog.error, "opening", "full")
      : t("chat.defaultWorkspaceMissing"),
    onRetry: () => {
      void catalog.refetch();
    },
  };
}
