import { createContext, createElement, useContext, useEffect, useMemo, type ReactNode } from "react";
import { useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import type {
  CreatedTaskSummary,
  TaskDependencyDirection,
  TaskStatus,
  ChatMutationTarget,
  WorktreeScope,
  ProcessScope,
} from "@/api";
import type { ResolvedSidebarWidth, SidebarSizePreference } from "./sidebarSizing";

export type SidebarMode = "overlay" | "shift";
export type SidebarPhase = "closing" | "open";
export type SidebarTransitionDirection = "back" | "push" | "replace";
export type SidebarRootOutcome = "closed" | "released" | "replaced";
export type SidebarNavigationOutcome = "accepted" | "stale" | "unavailable";

export type NewTaskPreparedDependency = Readonly<{
  direction: TaskDependencyDirection;
  taskID: string;
  shortID: string;
  title: string;
  workflowID: string;
  status: TaskStatus;
}>;

export type SidebarBackResult = Readonly<{
  kind: "newTaskCreated";
  direction: TaskDependencyDirection;
  task: CreatedTaskSummary & Readonly<{ status: TaskStatus }>;
}>;

export type WorkflowInspectorSelection =
  | Readonly<{ kind: "workflow" }>
  | Readonly<{ kind: "node"; nodeID: string }>
  | Readonly<{ kind: "group"; groupID: string }>
  | Readonly<{ kind: "edge"; edgeID: string }>;

export type WorkflowInspectorInitialFocus = "firstEditableControl";

export type TaskDetailInitialFocus =
  | Readonly<{ kind: "question"; askIDs: readonly string[] }>
  | Readonly<{ kind: "approval"; approvalID: string }>
  | Readonly<{ kind: "interrupted_current_node" }>
  | Readonly<{ kind: "dependencies" }>;

export type LinkWorkflowCompletion =
  Readonly<{ kind: "created"; workflowID: string }> | Readonly<{ kind: "linked"; workflowID: string }>;

export type ChatWorktreeBinding = Readonly<{
  scope: Atom.Atom<WorktreeScope | null>;
  selector: Atom.Atom<string | null>;
  workspaceName: Atom.Atom<string | null>;
  creationTarget: Atom.Atom<ChatMutationTarget | null>;
  draft: Atom.Atom<string>;
  creationKey: readonly unknown[];
  select(selector: string | null): void;
  delivered(sessionID: string): Promise<void>;
}>;

export type SidebarDestination =
  | Readonly<{
      kind: "worktree";
      openSession(sessionID: string): void | Promise<void>;
      mode?: SidebarMode;
      projectID: string;
      chat: ChatWorktreeBinding;
      page: "list" | "create";
    }>
  | (Readonly<{
      kind: "newTask";
      mode?: SidebarMode;
      initialSourceWorkspaceID?: string | undefined;
      initialPreparedDependency?: NewTaskPreparedDependency | undefined;
      onCreated?: ((taskID: string) => void | Promise<void>) | undefined;
      parentReturnDirection?: TaskDependencyDirection | undefined;
      projectID: string;
    }> &
      (
        | Readonly<{
            boardQueryWorkflowID: string | undefined;
            workflowID: string;
          }>
        | Readonly<{
            boardQueryWorkflowID: undefined;
            workflowID?: undefined;
          }>
      ))
  | Readonly<{
      kind: "taskDetail";
      mode?: SidebarMode;
      initialFocus?: TaskDetailInitialFocus | undefined;
      taskID: string;
      onMutated?: (() => void) | undefined;
      inboxNav?: boolean | undefined;
    }>
  | Readonly<{
      kind: "workflowCreate";
      mode?: SidebarMode;
      projectID?: string | undefined;
    }>
  | Readonly<{
      kind: "linkWorkflow";
      mode?: SidebarMode;
      creating?: boolean | undefined;
      onCompleted: (completion: LinkWorkflowCompletion) => void | Promise<void>;
      projectID: string;
      selectedWorkflowID?: string | undefined;
    }>
  | Readonly<{
      kind: "workflowInspect";
      mode?: SidebarMode;
      workflowID: string;
      selection: WorkflowInspectorSelection;
      initialFocus?: WorkflowInspectorInitialFocus | undefined;
    }>
  | Readonly<{
      kind: "workflowSettings";
      mode?: SidebarMode;
      workflowID: string;
    }>
  | Readonly<{
      kind: "workflowEditor";
      mode?: SidebarMode;
      projectID?: string | undefined;
      workflowID: string;
    }>
  | Readonly<{
      kind: "projectEdit";
      mode?: SidebarMode;
      projectID: string;
    }>
  | Readonly<{
      kind: "processes";
      mode?: SidebarMode;
      scope: ProcessScope;
    }>
  | Readonly<{
      kind: "custom";
      identity?: symbol;
      mode?: SidebarMode;
      sizing?: SidebarSizePreference | undefined;
      title: string;
      content: (navigator: SidebarPageNavigator) => ReactNode;
    }>;

export type SidebarDestinationPolicy = Readonly<{
  applyBackResult(destination: SidebarDestination, state: unknown, result: SidebarBackResult): unknown;
  equals(left: SidebarDestination, right: SidebarDestination): boolean;
  retainedState(destination: SidebarDestination, state: unknown): unknown;
}>;

export type SidebarPageNavigator = Readonly<{
  back(result?: SidebarBackResult): Exclude<SidebarNavigationOutcome, "unavailable">;
  close(): Exclude<SidebarNavigationOutcome, "unavailable">;
  push(destination: SidebarDestination): SidebarNavigationOutcome;
  replace(destination: SidebarDestination): Exclude<SidebarNavigationOutcome, "unavailable">;
  registerAvailability(availability: Readonly<{ back: boolean; close: boolean }>): () => void;
  registerCapture(capture: () => unknown): () => void;
}>;

export type SidebarRootHandle = Readonly<{
  lifecycle: Promise<SidebarRootOutcome>;
  release(): void;
}>;

export type SidebarRootController = Readonly<{
  open(destination: SidebarDestination): SidebarRootHandle;
  toggle(destination: SidebarDestination): SidebarRootHandle | null;
}>;

export type SidebarShellController = Readonly<{
  currentSurface(): SidebarDestination | null;
  activeDestination: SidebarDestination | null;
  back(): SidebarNavigationOutcome;
  backAvailable: boolean;
  canGoBack: boolean;
  close(): SidebarNavigationOutcome;
  closeAvailable: boolean;
  phase: SidebarPhase;
  resize(width: ResolvedSidebarWidth): void;
  sidebarWidthPx: number;
  transitionDirection: SidebarTransitionDirection | null;
}>;

export const SidebarRootContext = createContext<SidebarRootController | null>(null);
export const SidebarShellContext = createContext<SidebarShellController | null>(null);
type OwnedSidebarRoots = SidebarRootController & Readonly<{ release(): void }>;
const SidebarRootOwnerContext = createContext<OwnedSidebarRoots | null>(null);

export function useSidebarRoots(): SidebarRootController {
  const value = useContext(SidebarRootContext);
  if (value === null) {
    throw new Error("SidebarProvider is required");
  }
  return value;
}

export function useSidebarShell(): SidebarShellController {
  const value = useContext(SidebarShellContext);
  if (value === null) {
    throw new Error("SidebarProvider is required");
  }
  return value;
}

export function SidebarRootOwner({ children }: Readonly<{ children: ReactNode }>) {
  const roots = useSidebarRoots();
  const owner = useMemo(
    () =>
      Atom.make((get) => {
        let handle: SidebarRootHandle | null = null;
        const release = () => {
          handle?.release();
          handle = null;
        };
        get.addFinalizer(release);
        return {
          release,
          open: (destination: SidebarDestination) => {
            // Opening a root settles its predecessor; only the latest handle can remain owned.
            handle = roots.open(destination);
            return handle;
          },
          toggle: (destination: SidebarDestination) => {
            const opened = roots.toggle(destination);
            if (opened !== null) handle = opened;
            return opened;
          },
        };
      }),
    [roots],
  );
  const value = useAtomValue(owner);
  return createElement(SidebarRootOwnerContext.Provider, { value }, children);
}

export function useOwnedSidebarRoots(): OwnedSidebarRoots {
  const value = useContext(SidebarRootOwnerContext);
  if (value === null) throw new Error("SidebarRootOwner is required");
  return value;
}

export function useSidebarBackWhen(condition: boolean, navigator: SidebarPageNavigator | undefined): void {
  useEffect(() => {
    if (condition) navigator?.back();
  }, [condition, navigator]);
}
