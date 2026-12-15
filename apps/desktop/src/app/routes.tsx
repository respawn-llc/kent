import { createRoute, createRouter, createRootRoute, useLocation } from "@tanstack/react-router";
import { z } from "zod";

import { workflowIDSchema } from "@/api";
import { newChatRoutePath, sessionChatRoutePath } from "@/app-facade";
import { createNativeDialogRoutes } from "./nativeDialogRoutes";
import {
  HomeShellRoute,
  ChatRoute,
  NewChatRoute,
  ProjectRoute,
  ProjectTasksRoute,
  RootRoute,
  TaskRoute,
  WorkflowEditorShellRoute,
  WorkflowLibraryShellRoute,
} from "./routeComponents";

const optionalSearchString = z.string().catch("");
const optionalWorkflowSelector = workflowIDSchema.optional();

const projectSearchSchema = z.object({
  workflowId: optionalWorkflowSelector,
  taskId: optionalSearchString,
});

const workflowEditorSearchSchema = z.object({
  projectId: optionalSearchString,
});

const homeSearchSchema = z
  .object({
    projectId: z.string().min(1).optional(),
    view: z.literal("settings").optional(),
  })
  .refine((search) => search.view === undefined || search.projectId === undefined);

const rootRoute = createRootRoute({ component: RootRoute });

const homeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  validateSearch: (search: Record<string, unknown>) => homeSearchSchema.parse(search),
  component: HomeShellRoute,
});

const projectRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/projects/$projectId",
  validateSearch: (search: Record<string, unknown>) => projectSearchSchema.parse(search),
  component: ProjectRoute,
});

const projectTasksRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/projects/$projectId/tasks",
  component: ProjectTasksRoute,
});

const workflowLibraryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/workflows",
  component: WorkflowLibraryShellRoute,
});

const workflowEditorRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/workflows/$workflowId/editor",
  parseParams: (params) => ({ workflowId: workflowIDSchema.parse(params.workflowId) }),
  validateSearch: (search: Record<string, unknown>) => workflowEditorSearchSchema.parse(search),
  component: WorkflowEditorShellRoute,
});

const taskRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tasks/$taskId",
  component: TaskRoute,
});

const chatRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: sessionChatRoutePath,
  component: function SessionChatHistoryEntry() {
    // Opening the route again can create a new entry at the same URL. In-place delivery
    // replaces the bookmark within its current entry and keeps the mounted chat.
    const entryIndex = useLocation({ select: (location) => location.state.__TSR_index });
    return <ChatRoute key={entryIndex} />;
  },
});
const newChatRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: newChatRoutePath,
  component: NewChatRoute,
});

const nativeDialogRoutes = createNativeDialogRoutes(rootRoute);

const routeTree = rootRoute.addChildren([
  homeRoute,
  projectTasksRoute,
  projectRoute,
  workflowLibraryRoute,
  workflowEditorRoute,
  taskRoute,
  chatRoute,
  newChatRoute,
  ...nativeDialogRoutes,
]);

export function createAppRouter() {
  return createRouter({ routeTree });
}

export type AppRouter = ReturnType<typeof createAppRouter>;

declare module "@tanstack/react-router" {
  interface Register {
    router: AppRouter;
  }
}
