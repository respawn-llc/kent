import { fireEvent, render, screen, type RenderResult } from "@testing-library/react";
import { mock, vi } from "bun:test";
import type { ComponentType } from "react";
import { appI18n } from "@/i18n";
import type { SessionChatCatalogReturn, SessionChatTarget } from "@/app-facade";
import { TestAppProviders } from "../app-services";
import {
  SessionCategory,
  SessionGroup,
} from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import type { Category, Group, catalogFixture } from "./index";

export const sessionTargets: SessionChatTarget[] = [];
const actualFacade = await import("@/app-facade");
await mock.module("@/app-facade", () => ({
  ...actualFacade,
  useAppNavigation: () => ({
    openSessionChat: async (target: SessionChatTarget) => {
      sessionTargets.push(target);
    },
    selectHomeProject: vi.fn(),
  }),
  useOwnedSidebarRoots: () => ({ open: vi.fn() }),
}));
export function emptyTasksSurface() {
  return { ProjectTasksSurface: () => null };
}

const groupLabels: Readonly<Record<Group, string>> = {
  [SessionGroup.NEEDS_ATTENTION]: "Needs Attention",
  [SessionGroup.ACTIVE]: "Active",
  [SessionGroup.INACTIVE]: "Inactive",
};

export function groupHeader(group: Group) {
  return screen.getByRole("button", { name: groupLabels[group] });
}

export function queryGroupHeader(group: Group) {
  return screen.queryByRole("button", { name: groupLabels[group] });
}

export async function findGroupHeader(group: Group) {
  return screen.findByRole("button", { name: groupLabels[group] });
}

export function selectCategory(category: Category) {
  fireEvent.click(
    screen.getByRole("tab", {
      name: appI18n.t(
        category === SessionCategory.MAIN ? "home.prototype.sessions" : "home.prototype.subagents",
      ),
    }),
  );
}

export function createCatalogView(HomeProjectContent: ComponentType<{ projectID: string }>) {
  return (
    fixture: ReturnType<typeof catalogFixture>,
    category: Category = SessionCategory.MAIN,
    projectID = "project-1",
  ): RenderResult & { showProject(project: string | null): void; returnFromChat(): void } => {
    sessionTargets.splice(0);
    const consume = vi.fn();
    const content = (project: string | null, catalogReturn: SessionChatCatalogReturn | null = null) => (
      <TestAppProviders services={fixture.services} queryClient={fixture.queryClient} skipAnimations>
        <actualFacade.SessionChatCatalogReturnContext.Provider value={{ catalogReturn, consume }}>
          {project === null ? null : <HomeProjectContent projectID={project} key={project} />}
        </actualFacade.SessionChatCatalogReturnContext.Provider>
      </TestAppProviders>
    );
    actualFacade.clearLastProjectRoute(fixture.services.storageNamespace, projectID);
    const view = render(content(projectID));
    selectCategory(category);
    return {
      ...view,
      showProject(project: string | null) {
        view.rerender(content(project));
      },
      returnFromChat() {
        const target = sessionTargets.at(-1);
        if (target?.catalogOrigin === undefined) throw new Error("No catalog Chat was opened.");
        view.rerender(
          content(target.projectID, { projectID: target.projectID, category: target.catalogOrigin.category }),
        );
      },
    };
  };
}
