import { fireEvent, render, screen, type RenderResult } from "@testing-library/react";
import { mock, vi } from "bun:test";
import type { ComponentType } from "react";
import { appI18n } from "@/i18n";
import {
  clearLastProjectRoute,
  writeLastProjectContentTab,
  SidebarRootContext,
  SidebarShellContext,
  SessionChatCatalogReturnContext,
  type SessionChatCatalogReturn,
  type SessionChatTarget,
} from "@/app-facade";
import { TestAppProviders } from "../app-services";
import { createTestSidebarController, createTestSidebarShell } from "../sidebar";
import {
  SessionCategory,
  SessionGroup,
} from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import type { Category, Group, catalogFixture } from "./index";

export const sessionTargets: SessionChatTarget[] = [];
export async function installCatalogNavigationMock() {
  const actualFacade = await import("@/app-facade");
  await mock.module("@/app-facade", () => ({
    ...actualFacade,
    useAppNavigation: () => ({
      openSessionChat: async (target: SessionChatTarget) => {
        sessionTargets.push(target);
      },
      selectHomeProject: vi.fn(),
      openProject: vi.fn(),
    }),
    useStatusController: () => ({ push: vi.fn(), dismiss: vi.fn() }),
  }));
}

const groupLabels: Readonly<Record<Group, string>> = {
  [SessionGroup.NEEDS_ATTENTION]: "home.prototype.sessionGroups.needs_attention",
  [SessionGroup.ACTIVE]: "home.prototype.sessionGroups.active",
  [SessionGroup.INACTIVE]: "home.prototype.sessionGroups.inactive",
};

export function groupHeader(group: Group) {
  return screen.getByRole("button", { name: appI18n.t(groupLabels[group]) });
}

export function queryGroupHeader(group: Group) {
  return screen.queryByRole("button", { name: appI18n.t(groupLabels[group]) });
}

export async function findGroupHeader(group: Group) {
  return screen.findByRole("button", { name: appI18n.t(groupLabels[group]) });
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

export function createCatalogView(
  HomeRoute: ComponentType<{ destination: { kind: "project"; projectID: string } }>,
) {
  return (
    fixture: ReturnType<typeof catalogFixture>,
    category: Category = SessionCategory.MAIN,
    projectID = "project-1",
  ): RenderResult & { showProject(project: string | null): void; returnFromChat(): void } => {
    sessionTargets.splice(0);
    const consume = vi.fn();
    const sidebar = createTestSidebarController();
    const shell = createTestSidebarShell();
    const content = (project: string | null, catalogReturn: SessionChatCatalogReturn | null = null) => (
      <TestAppProviders services={fixture.services} queryClient={fixture.queryClient} skipAnimations>
        <SidebarRootContext.Provider value={sidebar}>
          <SidebarShellContext.Provider value={shell}>
            <SessionChatCatalogReturnContext.Provider value={{ catalogReturn, consume }}>
              {project === null ? null : (
                <HomeRoute destination={{ kind: "project", projectID: project }} key={project} />
              )}
            </SessionChatCatalogReturnContext.Provider>
          </SidebarShellContext.Provider>
        </SidebarRootContext.Provider>
      </TestAppProviders>
    );
    clearLastProjectRoute(fixture.services.storageNamespace, projectID);
    writeLastProjectContentTab(
      fixture.services.storageNamespace,
      projectID,
      category === SessionCategory.MAIN ? "sessions" : "subagents",
    );
    const view = render(content(projectID));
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
