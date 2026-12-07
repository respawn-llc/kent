import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { ChevronRight, PictureInPicture, Plus } from "lucide-react";
import { AnimatePresence, motion, useIsPresent } from "motion/react";

import {
  sessionDisplayTitle,
  type SessionCatalogSummary,
  type SessionCategory,
  type SessionGroup,
} from "@/api";
import { errorMessage } from "@/api";
import {
  formatRelativeTime,
  useAppServices,
  useNativeChatOpening,
  type SessionChatTarget,
  type ProjectContentTab,
  useSessionChatCatalogReturn,
  useAppNavigation,
  projectOpeningTab,
  useDesktopSettings,
  writeLastProjectContentTab,
} from "@/app-facade";
import {
  directionalBoundary,
  Button,
  cx,
  EmptyState,
  IconTooltipButton,
  Item,
  ItemContent,
  ItemTitle,
  InfiniteListBoundary,
  IslandTabs,
  motionDurationFromCSSVar,
  useReducedMotion,
  VirtualizedInfiniteList,
} from "@/ui";
import { OverlappingCrossfade } from "./OverlappingCrossfade";
import { ProjectTasksSurface } from "./ProjectTasksSurface";
import { createProjectTasksViewMemory } from "./projectTasksViewMemory";
import {
  sessionGroups,
  useHomeProjectModel,
  useHomeSessionCatalog,
  type SessionGroupSnapshot,
} from "./HomeProjectModel";

export function HomeProjectContent({
  projectID,
}: Readonly<{
  projectID: string;
}>) {
  const navigation = useAppNavigation();
  const catalogReturn = useSessionChatCatalogReturn(projectID);
  const [taskListViewMemory] = useState(createProjectTasksViewMemory);
  useEffect(() => {
    catalogReturn?.consume();
  }, [catalogReturn]);
  useHomeProjectModel(projectID, async () => navigation.selectHomeProject(null));
  return (
    <ProjectContentTabs
      key={projectID}
      catalogReturn={catalogReturn?.category ?? null}
      projectID={projectID}

      taskListViewMemory={taskListViewMemory}
    />
  );
}

function ProjectContentTabs({
  catalogReturn,
  projectID,
  taskListViewMemory,
}: Readonly<{
  catalogReturn: SessionCategory | null;
  projectID: string;
  taskListViewMemory: ReturnType<typeof createProjectTasksViewMemory>;
}>) {
  const navigation = useAppNavigation();
  const { t } = useTranslation();
  const { storageNamespace } = useAppServices();
  const settings = useDesktopSettings();
  const [tab, setTab] = useState<ProjectContentTab>(() => {
    return projectOpeningTab(
      storageNamespace,
      projectID,
      settings.saved.projectOpening,
      catalogReturn === "main" ? "sessions" : catalogReturn === "subagent" ? "subagents" : null,
    );
  });
  useEffect(() => {
    writeLastProjectContentTab(storageNamespace, projectID, tab);
  }, [storageNamespace, projectID, tab]);
  const mainSessionsQuery = useHomeSessionCatalog(projectID, "main", tab === "sessions");
  const subagentSessionsQuery = useHomeSessionCatalog(projectID, "subagent", tab === "subagents");

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="px-[var(--space-4)] pt-[var(--space-4)]">
        <IslandTabs
          ariaLabel={t("home.prototype.projectContent")}
          className="grid-cols-3"
          items={[
            { label: t("home.prototype.tasks"), value: "tasks" },
            {
              label: t("home.prototype.sessions"),
              value: "sessions",
              action: {
                ariaLabel: t("chat.newChat"),
                children: <Plus size={14} />,
                onClick: () => {
                  void navigation.openNewChat(projectID);
                },
              },
            },
            { label: t("home.prototype.subagents"), value: "subagents" },
          ]}
          onValueChange={(value) => {
            setTab(value);
          }}
          value={tab}
        />
      </div>
      <div className="min-h-0 flex-1">
        <OverlappingCrossfade contentKey={tab}>
          {tab === "tasks" ? (
            <ProjectTasksSurface
              projectID={projectID}

              viewMemory={taskListViewMemory}
            />
          ) : (
            <SessionList
              category={tab === "sessions" ? "main" : "subagent"}
              projectID={projectID}
              query={tab === "sessions" ? mainSessionsQuery : subagentSessionsQuery}
            />
          )}
        </OverlappingCrossfade>
      </div>
    </div>
  );
}

function SessionList({
  category,
  projectID,
  query,
}: Readonly<{
  category: "main" | "subagent";
  projectID: string;
  query: ReturnType<typeof useHomeSessionCatalog>;
}>) {
  const { t } = useTranslation();
  const visible = sessionGroups.filter((group) => query.presence[group] === true);
  const pending = !query.disclosureReady || sessionGroups.some((group) => query.groups[group].isPending);
  return (
    <div className="flex h-full min-h-0 flex-col gap-[var(--space-1)] px-[var(--space-4)] py-[var(--space-4)]">
      {query.pageError === null ? null : (
        <InfiniteListBoundary
          direction="initial"
          state={{
            state: "error",
            message: errorMessage(query.pageError),
            retryLabel: t("app.retry"),
            onRetry: query.retryPage,
          }}
        />
      )}
      {query.observationError === null ? null : (
        <InfiniteListBoundary
          direction="initial"
          state={{
            state: "error",
            message: errorMessage(query.observationError),
            retryLabel: t("app.retry"),
            onRetry: query.retryObservation,
          }}
        />
      )}
      {query.disclosureError === null ? null : (
        <InfiniteListBoundary
          direction="initial"
          state={{
            state: "error",
            message: errorMessage(query.disclosureError),
            retryLabel: t("app.retry"),
            onRetry: query.retryDisclosure,
          }}
        />
      )}
      {query.disclosureReady &&
        visible.map((group) => (
          <SessionGroupList
            category={category}
            group={group}
            key={group}
            projectID={projectID}
            expanded={query.disclosure[group]}
            onToggle={() => {
              query.toggleGroup(group);
            }}
            query={query.groups[group]}
            read={query.read}
          />
        ))}
      {visible.length === 0 && pending ? (
        <InfiniteListBoundary direction="initial" state={{ state: "loading" }} />
      ) : null}
      {visible.length === 0 && !pending && query.pageError === null ? (
        <EmptyState
          body={t("home.prototype.noSessionsBody")}
          fullPage={false}
          title={t("home.prototype.noSessionsTitle")}
        />
      ) : null}
    </div>
  );
}

function SessionGroupList({
  category,
  group,
  projectID,
  expanded,
  onToggle,
  query,
  read,
}: Readonly<{
  category: SessionCategory;
  group: SessionGroup;
  projectID: string;
  expanded: boolean;
  onToggle: () => void;
  query: SessionGroupSnapshot;
  read: (group: SessionGroup, direction: "next" | "previous" | "retry") => boolean;
}>) {
  const { t } = useTranslation();
  const reducedMotion = useReducedMotion();
  const label = t(`home.prototype.sessionGroups.${group}`);
  const rows = (
    <SessionGroupRows
      category={category}
      group={group}
      label={label}
      projectID={projectID}
      query={query}
      read={read}
    />
  );
  return (
    <section className="flex min-h-8 flex-col">
      <Button
        aria-expanded={expanded}
        className="h-8 shrink-0 justify-start font-semibold"
        onClick={onToggle}
        variant="ghost"
      >
        <ChevronRight
          aria-hidden="true"
          className={cx(!reducedMotion && "transition-transform duration-100", expanded && "rotate-90")}
          size={16}
        />
        {label}
      </Button>
      {reducedMotion ? (
        expanded ? (
          rows
        ) : null
      ) : (
        <AnimatePresence initial={false}>{expanded ? rows : null}</AnimatePresence>
      )}
    </section>
  );
}

function SessionGroupRows({
  category,
  group,
  label,
  projectID,
  query,
  read,
}: Readonly<{
  category: SessionCategory;
  group: SessionGroup;
  label: string;
  projectID: string;
  query: SessionGroupSnapshot;
  read: (group: SessionGroup, direction: "next" | "previous" | "retry") => boolean;
}>) {
  const navigation = useAppNavigation();
  const { nativeBridge } = useAppServices();
  const present = useIsPresent();
  const reducedMotion = useReducedMotion();
  const pagination = useSessionGroupPagination(group, query, read);
  const sessions = query.data?.pages.flatMap((page) => page.sessions) ?? [];
  return (
    <motion.div
      aria-hidden={present ? undefined : true}
      inert={present ? undefined : true}
      className="flex min-h-0 flex-col overflow-hidden"
      initial={reducedMotion ? false : { opacity: 0 }}
      animate={{ opacity: 1 }}
      exit={{ opacity: 0 }}
      transition={{ duration: reducedMotion ? 0 : motionDurationFromCSSVar("--motion-fast", 140) / 1000 }}
    >
      <VirtualizedInfiniteList
        ariaLabel={label}
        className="min-h-0 overflow-auto hide-scrollbar"
        key={sessions.length === 0 ? "empty" : "populated"}
        empty={
          query.isFetching ? (
            <InfiniteListBoundary direction="initial" state={{ state: "loading" }} />
          ) : undefined
        }
        estimateSize={() => 96}
        getItemKey={(session) => session.id}
        hasNextPage={present && query.hasNextPage}
        hasPreviousPage={present && query.hasPreviousPage}
        isFetchingNextPage={query.isFetchingNextPage}
        isFetchingPreviousPage={query.isFetchingPreviousPage}
        items={sessions}
        {...pagination}
        renderItem={(session) => (
          <SessionCatalogRow
            category={category}
            nativeWindowsAvailable={nativeBridge.capabilities.dialogWindows}
            onOpen={async (target) => navigation.openSessionChat(target)}
            projectID={projectID}
            session={session}
          />
        )}
      />
    </motion.div>
  );
}

function useSessionGroupPagination(
  group: SessionGroup,
  query: SessionGroupSnapshot,
  read: (group: SessionGroup, direction: "next" | "previous" | "retry") => boolean,
) {
  const { t } = useTranslation();
  const boundary = (direction: "next" | "previous") =>
    directionalBoundary({
      failed: direction === "next" ? query.isFetchNextPageError : query.isFetchPreviousPageError,
      loading: direction === "next" ? query.isFetchingNextPage : query.isFetchingPreviousPage,
      message: errorMessage(query.error),
      onRetry: () => {
        read(group, direction);
      },
      retryLabel: t("app.retry"),
    });
  return {
    loadMoreKey: query.data?.pageParams.at(-1)?.toString(),
    previousLoadKey: query.data?.pageParams[0]?.toString(),
    nextBoundary: boundary("next"),
    previousBoundary: boundary("previous"),
    onLoadMore: () => read(group, "next"),
    onLoadPrevious: () => read(group, "previous"),
  };
}

function SessionCatalogRow({
  category,
  nativeWindowsAvailable,
  onOpen,
  projectID,
  session,
}: Readonly<{
  category: "main" | "subagent";
  nativeWindowsAvailable: boolean;
  onOpen(target: SessionChatTarget): void;
  projectID: string;
  session: SessionCatalogSummary;
}>) {
  const { t } = useTranslation();
  const nativeChat = useNativeChatOpening();
  const title = sessionDisplayTitle(session, (id) => t("home.subagentTitle", { id }));
  const pending = nativeChat.pendingSessionID === session.id;
  const target = { projectID, sessionID: session.id };
  return (
    <div className="group/session-catalog relative min-w-0">
      <Item
        className="absolute inset-0 h-full group-hover/session-catalog:bg-[var(--color-island-1)]"
        aria-label={title}
        onClick={(event) => {
          if (nativeWindowsAvailable && event.shiftKey) {
            if (pending) return;
            nativeChat.open(target);
            return;
          }
          onOpen({ ...target, catalogOrigin: { category } });
        }}
      />
      <ItemContent className="pointer-events-none relative min-w-0 px-[var(--space-2)] py-[var(--space-3)]">
        <div className="flex min-w-0 items-center gap-[var(--space-2)]">
          <ItemTitle className="min-w-0 flex-1">
            <strong className="min-w-0 flex-1 truncate">{title}</strong>
          </ItemTitle>
          {nativeWindowsAvailable ? (
            <span className="pointer-events-auto shrink-0">
              <IconTooltipButton
                label={t("app.popOut")}
                tooltip={t("app.popOut")}
                loading={pending}
                disabled={pending}
                onClick={() => {
                  nativeChat.open(target);
                }}
              >
                <PictureInPicture aria-hidden="true" size={18} strokeWidth={1.5} />
              </IconTooltipButton>
            </span>
          ) : null}
        </div>
        {session.firstPromptPreview === null ? null : (
          <span className="min-w-0 w-full line-clamp-2 break-words text-sm text-[var(--color-muted)]">
            {session.firstPromptPreview}
          </span>
        )}
        <span className="text-xs text-[var(--color-muted)]">{formatRelativeTime(session.updatedAt)}</span>
      </ItemContent>
    </div>
  );
}
