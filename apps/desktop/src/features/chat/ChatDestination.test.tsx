import { afterEach, beforeEach, expect, it, vi } from "bun:test";
import { installChatStorageFixture } from "./chatStorageFixture";
import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient } from "@tanstack/react-query";

import { pendingWorkItemIDFromProto, type ChatInputMutationResult, type ChatSettingsRead } from "@/api";
import { createTestServices } from "@/test-support/app-services";
import { deferred, mainViewRead, target } from "@/test-support/chat-runtime";
import { queryKeys, readBrowserStorage, writeBrowserStorage } from "@/app-facade";
import { appI18n } from "@/i18n";
import { WindowChromeTitleProbe } from "@/test-support/window-chrome-title-probe";
import {
  worktreeBrowserFixtureRoute,
  worktreeBrowserFixtureEntry,
  workspaceWorktreeBrowserFixtureRoute,
} from "@/test-support/api";

import {
  opening,
  newChatTarget,
  baseline,
  catalog,
  renderDestination,
  sessionWithPrompts,
} from "@/test-support/chat-destination";
let restoreStorage: (() => void) | undefined;
beforeEach(() => {
  restoreStorage = installChatStorageFixture();
});
afterEach(() => {
  restoreStorage?.();
  restoreStorage = undefined;
});
import { setup } from "./chatDestinationFixture.test";

it("uses localized Chat chrome copy for a loaded unnamed main Session", async () => {
  const pendingRead = deferred<ReturnType<typeof mainViewRead>>();
  const view = sessionWithPrompts(
    (_services, getMainView) => {
      getMainView.mockReturnValue(pendingRead.promise);
    },
    { kind: "session", ...target },
    <WindowChromeTitleProbe />,
  );
  expect(screen.getByTestId("window-title")).toHaveTextContent("");

  const read = mainViewRead();
  await act(async () => {
    pendingRead.resolve({ ...read, mainView: { ...read.mainView, sessionName: null } });
  });
  await waitFor(() => {
    expect(screen.getByTestId("window-title")).toHaveTextContent(appI18n.t("chat.newSessionTitle"));
  });
  view.unmount();
});

it("preserves editing before a workspace resolves and admits no early actions", async () => {
  const view = setup([], { kind: "new_chat", projectID: opening.projectID, workspace: null });
  await waitFor(() => {
    expect(view.result.current.composer.draft.kind).toBe("ready");
  });
  act(() => {
    view.result.current.composer.edit("before workspace");
    view.result.current.composer.submit("send");
    view.result.current.composer.submit("queue");
    view.result.current.composer.compact();
  });
  expect(view.settingsRead).not.toHaveBeenCalled();
  expect(view.commandsRead).not.toHaveBeenCalled();
  expect(view.steer).not.toHaveBeenCalled();
  expect(view.queue).not.toHaveBeenCalled();
  expect(view.compact).not.toHaveBeenCalled();
  expect(view.result.current.composer.canSubmit).toBe(false);
  const loading = deferred<ChatSettingsRead>();
  view.settingsRead.mockReturnValue(loading.promise);
  act(() => {
    view.result.current.selectWorkspace(opening.workspace);
  });
  await waitFor(() => {
    expect(view.settingsRead).toHaveBeenCalledWith(newChatTarget);
  });
  expect(view.result.current.composer.text).toBe("before workspace");
  expect(view.result.current.composer.canSubmit).toBe(false);
  await act(async () => {
    loading.resolve(catalog);
  });
  await waitFor(() => {
    expect(view.result.current.composer.canSubmit).toBe(true);
  });
  expect(view.result.current.composer.text).toBe("before workspace");
});

it("routes pre-creation Worktree switch locally and deletion through Workspace previews", async () => {
  const view = setup();
  const preview = vi
    .spyOn(view.services.api, "previewWorktreeDelete")
    .mockRejectedValue(new Error("protected"));
  const status = vi.spyOn(view.services.api, "getWorktreeStatus");
  const resolve = vi.spyOn(view.services.api, "resolveWorktreeSelector");
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  const command = async (text: string) => {
    act(() => {
      view.result.current.composer.edit(text);
    });
    await act(async () => {
      view.result.current.composer.submit("send");
    });
  };
  await command("/wt switch topic");
  await command("/wt delete explicit");
  await command("/wt delete");
  const scope = { kind: "workspace", projectID: opening.projectID, workspaceID: opening.workspace.id };
  expect(preview).toHaveBeenNthCalledWith(1, scope, "explicit");
  expect(preview).toHaveBeenNthCalledWith(2, scope, "topic");
  await command("/wt leave");
  const fixture = createTestServices([
    worktreeBrowserFixtureRoute([worktreeBrowserFixtureEntry("mainWorkspace", true)]),
  ]);
  const listed = await fixture.api.listWorktrees({
    kind: "session",
    sessionID: "33333333-3333-4333-8333-333333333333",
  });
  const inventory = vi.spyOn(view.services.api, "listWorktrees").mockResolvedValue({
    ...listed,
    target: null,
  });
  await command("/wt delete");
  expect(inventory).toHaveBeenCalledWith(scope);
  expect(preview).toHaveBeenNthCalledWith(3, scope, "main");
  inventory.mockResolvedValue({ target: null, branchSuggestion: undefined, worktrees: [] });
  await command("/wt delete");
  expect(preview).toHaveBeenCalledTimes(3);
  expect(status).not.toHaveBeenCalled();
  expect(resolve).not.toHaveBeenCalled();
  expect(view.steer).not.toHaveBeenCalled();
  expect(view.result.current.target?.kind).toBe("new_chat");
});

it("captures Project Processes before creation and Session Processes on reopening after adoption", async () => {
  const view = setup();
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("/ps");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  expect(view.steer).not.toHaveBeenCalled();
  expect(view.result.current.target?.kind).toBe("new_chat");
  const projectDestination = view.opened.mock.calls[0]?.[0];
  expect(projectDestination).toEqual({
    kind: "processes",
    scope: { kind: "project", projectID: opening.projectID, workspace: newChatTarget.workspace },
  });
  view.steer.mockResolvedValue({
    sessionID: "created-session",
    outcome: {
      kind: "accepted",
      disposition: "started_turn",
      queueItemID: pendingWorkItemIDFromProto("99999999-9999-4999-8999-999999999999"),
      diagnostic: null,
    },
  });
  act(() => {
    view.result.current.composer.edit("create Session");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.result.current.target?.kind).toBe("session");
  });
  act(() => {
    view.result.current.composer.edit("/ps");
  });
  expect(view.result.current.composer.suggestions).toMatchObject([
    { token: "/ps", execution: { kind: "direct" } },
  ]);
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  expect(view.opened.mock.calls[1]?.[0]).toEqual({
    kind: "processes",
    scope: { kind: "session", projectID: opening.projectID, sessionID: "created-session" },
  });
  if (projectDestination?.kind !== "processes") throw new Error("Expected Processes destination");
  expect(projectDestination.scope.kind).toBe("project");
});

it("keeps New Chat draft persistence after a local command without materializing a Session", async () => {
  const view = setup();
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("/ps");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.result.current.composer.inputPending).toBe(false);
  });
  act(() => {
    view.result.current.composer.edit("still saved");
  });
  await act(async () => {
    await view.result.current.composer.flushDraft();
  });
  expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({ ok: true, value: "still saved" });
  expect(view.steer).not.toHaveBeenCalled();
  expect(view.result.current.target?.kind).toBe("new_chat");
});

it("loads the selected command snapshot without blocking built-ins or ordinary editing", async () => {
  const view = setup();
  const loading = deferred<readonly { name: string; preview: string }[]>();
  view.commandsRead.mockReturnValue(loading.promise);
  act(() => {
    view.result.current.selectWorkspace({ ...opening.workspace, id: "workspace-2" });
  });
  await waitFor(() => {
    expect(view.commandsRead).toHaveBeenLastCalledWith({
      ...newChatTarget,
      workspace: { workspaceID: "workspace-2" },
    });
  });
  act(() => {
    view.result.current.composer.edit("/");
  });
  expect(view.result.current.composer.suggestions.map((command) => command.token)).toContain(
    "/prompt:review",
  );
  expect(view.result.current.composer.catalog?.isFetching).toBe(true);
  await act(async () => {
    loading.resolve([{ name: "prompt:workspace2", preview: "workspace two" }]);
  });
  await waitFor(() => {
    expect(view.result.current.composer.suggestions.map((command) => command.token)).toContain(
      "/prompt:workspace2",
    );
  });
});

it("keeps scope replacement isolated and retries a failed catalog without replaying input", async () => {
  const view = setup();
  const oldRead = deferred<readonly { name: string; preview: string }[]>();
  view.commandsRead
    .mockReturnValueOnce(oldRead.promise)
    .mockRejectedValueOnce(new Error("catalog unavailable"));
  act(() => {
    view.result.current.selectWorkspace({ ...opening.workspace, id: "workspace-old" });
  });
  await waitFor(() => {
    expect(view.commandsRead).toHaveBeenCalledTimes(2);
  });
  act(() => {
    view.result.current.selectWorkspace({ ...opening.workspace, id: "workspace-current" });
  });
  await waitFor(() => {
    expect(view.result.current.composer.catalog?.isError).toBe(true);
  });
  await act(async () => {
    oldRead.resolve([{ name: "prompt:obsolete", preview: "old scope" }]);
  });
  act(() => {
    view.result.current.composer.edit("/");
  });
  expect(view.result.current.composer.suggestions.map((command) => command.token)).not.toContain(
    "/prompt:obsolete",
  );
  expect(view.result.current.composer.suggestions.map((command) => command.token)).toContain("/prompt:init");
  view.commandsRead.mockResolvedValue([{ name: "prompt:current", preview: "current scope" }]);
  await act(async () => view.result.current.composer.retryCatalog?.());
  await waitFor(() => {
    expect(view.result.current.composer.suggestions.map((command) => command.token)).toContain(
      "/prompt:current",
    );
  });
  expect(view.commandsRead).toHaveBeenCalledTimes(4);
  expect(view.steer).not.toHaveBeenCalled();
  expect(view.queue).not.toHaveBeenCalled();
});

it("refreshes a missing command once, retains its snapshot on failed refresh and preserves ready settings", async () => {
  const selected = { kind: "session", projectID: "project-1", sessionID: "source-session" } as const;
  const view = setup([], selected);
  const commands = [{ name: "prompt:file", preview: "file command" }];
  await waitFor(() => {
    expect(view.result.current.composer.catalog?.isSuccess).toBe(true);
  });
  view.commandsRead.mockResolvedValue(commands);
  await act(async () => view.result.current.composer.retryCatalog?.());
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-session");
  });
  const beforeRead = view.commandsRead.mock.calls.length;
  const beforeSettings = view.settingsRead.mock.calls.length;
  view.steer.mockResolvedValue({
    sessionID: selected.sessionID,
    outcome: { kind: "not_accepted", reason: { kind: "prompt_command_not_found", command: "prompt:file" } },
  });
  view.commandsRead.mockRejectedValue(new Error("refresh failed"));
  act(() => {
    view.result.current.composer.edit("/prompt:file args");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.commandsRead).toHaveBeenCalledTimes(beforeRead + 1);
  });
  expect(view.result.current.composer.catalog?.isError).toBe(true);
  expect(view.result.current.composer.catalog?.data).toEqual(commands);
  expect(view.result.current.composer.text).toBe("/prompt:file args");
  expect(view.result.current.settings.kind).toBe("ready-session");
  expect(view.settingsRead).toHaveBeenCalledTimes(beforeSettings);
  expect(view.steer).toHaveBeenCalledTimes(1);
});

it("keeps the current catalog and ready settings on same-Session prompt success", async () => {
  const selected = { kind: "session", projectID: "project-1", sessionID: "same-session" } as const;
  const view = setup([], selected);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-session");
  });
  const reads = view.commandsRead.mock.calls.length;
  const settingsReads = view.settingsRead.mock.calls.length;
  view.steer.mockResolvedValue({
    sessionID: selected.sessionID,
    outcome: {
      kind: "accepted",
      disposition: "started_turn",
      queueItemID: pendingWorkItemIDFromProto("99999999-9999-4999-8999-999999999999"),
      diagnostic: null,
    },
  });
  act(() => {
    view.result.current.composer.edit("/review args");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.steer).toHaveBeenCalledTimes(1);
  });
  expect(view.result.current.settings.kind).toBe("ready-session");
  expect(view.commandsRead).toHaveBeenCalledTimes(reads);
  expect(view.settingsRead).toHaveBeenCalledTimes(settingsReads);
});

it("uses only the opening catalog read when missing-command delivery materializes New Chat", async () => {
  const view = setup();
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  view.steer.mockResolvedValue({
    sessionID: "created-session",
    outcome: { kind: "not_accepted", reason: { kind: "prompt_command_not_found", command: "prompt:review" } },
  });
  act(() => {
    view.result.current.composer.edit("/review args");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.commandsRead).toHaveBeenCalledTimes(2);
  });
  expect(view.commandsRead).toHaveBeenLastCalledWith({
    kind: "session",
    projectID: "project-1",
    sessionID: "created-session",
  });
  expect(view.steer).toHaveBeenCalledTimes(1);
});

it("opens an accepted child with new typing and preserves an independently saved New Chat draft", async () => {
  const selected = { kind: "session", projectID: "project-1", sessionID: "parent-session" } as const;
  const view = setup([], selected);
  writeBrowserStorage("local", "desktop.newChatDraft", "independent New Chat");
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-session");
  });
  const request = deferred<ChatInputMutationResult>();
  view.steer.mockReturnValue(request.promise);
  act(() => {
    view.result.current.composer.edit("/review args");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  expect(view.result.current.composer.text).toBe("/review args");
  expect(view.result.current.composer.interactionRestricted).toBe(true);
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("new typing");
  });
  await act(async () => {
    request.resolve({
      sessionID: "child-session",
      outcome: {
        kind: "accepted",
        disposition: "started_turn",
        queueItemID: pendingWorkItemIDFromProto("99999999-9999-4999-8999-999999999999"),
        diagnostic: null,
      },
    });
  });
  await waitFor(() => {
    expect(view.result.current.target).toMatchObject({ kind: "session", sessionID: "child-session" });
  });
  expect(view.result.current.composer.text).toBe("new typing");
  expect(view.draft).toHaveBeenCalledWith(
    expect.objectContaining({ sessionID: "child-session" }),
    "new typing",
    null,
  );
  expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({
    ok: true,
    value: "independent New Chat",
  });
});

it("opens a rejected child after restoring exact command text and preserves the independent New Chat draft", async () => {
  const selected = { kind: "session", projectID: "project-1", sessionID: "parent-session" } as const;
  const view = setup([], selected);
  writeBrowserStorage("local", "desktop.newChatDraft", "independent New Chat");
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-session");
  });
  const request = deferred<ChatInputMutationResult>();
  view.queue.mockReturnValue(request.promise);
  const command = "/init\t  exact args ";
  act(() => {
    view.result.current.composer.edit(command);
  });
  await act(async () => {
    view.result.current.composer.submit("queue");
  });
  expect(view.result.current.composer.text).toBe(command);
  expect(view.result.current.composer.interactionRestricted).toBe(true);
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("new typing");
  });
  await act(async () => {
    request.resolve({
      sessionID: "rejected-child",
      outcome: { kind: "not_accepted", reason: { kind: "runtime_unavailable" } },
    });
  });
  await waitFor(() => {
    expect(view.result.current.target).toMatchObject({ sessionID: "rejected-child" });
  });
  expect(view.result.current.composer.text).toBe(`new typing\n${command}`);
  expect(view.draft).toHaveBeenCalledWith(
    expect.objectContaining({ sessionID: "rejected-child" }),
    `new typing\n${command}`,
    null,
  );
  expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({
    ok: true,
    value: "independent New Chat",
  });
});

it.each(["creation", "transport"])(
  "keeps the initiating Chat and restores input after %s failure without child delivery",
  async (failure) => {
    const selected = { kind: "session", projectID: "project-1", sessionID: "parent-session" } as const;
    const view = setup([], selected);
    writeBrowserStorage("local", "desktop.newChatDraft", "independent New Chat");
    await waitFor(() => {
      expect(view.result.current.settings.kind).toBe("ready-session");
    });
    if (failure === "creation")
      view.steer.mockResolvedValue({
        sessionID: selected.sessionID,
        outcome: {
          kind: "not_accepted",
          reason: { kind: "internal_failure", operation: "chat_steer", cause: "child creation failed" },
        },
      });
    else view.steer.mockRejectedValue(new Error("response lost"));
    act(() => {
      view.result.current.composer.edit("/review args");
    });
    await act(async () => {
      view.result.current.composer.submit("send");
    });
    await waitFor(() => {
      expect(view.result.current.composer.text).toBe("/review args");
    });
    expect(view.result.current.target).toEqual(selected);
    expect(view.steer).toHaveBeenCalledTimes(1);
    expect(view.commandsRead).toHaveBeenCalledTimes(1);
    expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({
      ok: true,
      value: "independent New Chat",
    });
  },
);

it("applies an existing-Session command's late result against the currently displayed Session", async () => {
  const selected = { kind: "session", projectID: "project-1", sessionID: "parent-session" } as const;
  const view = setup([], selected);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-session");
  });
  const first = deferred<ChatInputMutationResult>();
  const second = deferred<ChatInputMutationResult>();
  view.steer.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);
  for (const command of ["/review first", "/init second"]) {
    act(() => {
      view.result.current.composer.edit(command);
    });
    await act(async () => {
      view.result.current.composer.submit("send");
    });
    await waitFor(
      () => {
        expect(view.result.current.composer.interactionRestricted).toBe(false);
      },
      {
        timeout: 3000,
      },
    );
  }
  const accepted = (sessionID: string): ChatInputMutationResult => ({
    sessionID,
    outcome: {
      kind: "accepted",
      disposition: "started_turn",
      queueItemID: pendingWorkItemIDFromProto("99999999-9999-4999-8999-999999999999"),
      diagnostic: null,
    },
  });
  await act(async () => {
    first.resolve(accepted("child-session"));
  });
  await waitFor(() => {
    expect(view.result.current.target).toMatchObject({ sessionID: "child-session" });
  });
  await act(async () => {
    second.resolve(accepted(selected.sessionID));
  });
  await waitFor(() => {
    expect(view.result.current.target).toEqual(selected);
  });
  expect(view.commandsRead).toHaveBeenCalledTimes(3);
});

it.each(["settings", "workspace"] as const)(
  "replaces mounted Chat on cached %s failure and restores its unsent input after Retry",
  async (source) => {
    const services = createTestServices([workspaceWorktreeBrowserFixtureRoute()]);
    const settings = vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(catalog);
    const workspaces = vi.spyOn(services.api, "listWorkspaces").mockResolvedValue({
      projectID: opening.projectID,
      offset: 0,
      workspaces: [opening.workspace],
      nextOffset: null,
    });
    const read = source === "settings" ? settings : workspaces;
    const send = vi.spyOn(services.api.chat, "steer");
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderDestination(services, client, opening);
    const user = userEvent.setup({ delay: null });
    await user.type(await screen.findByRole("textbox"), "unsent input");
    if (source === "workspace") {
      await user.click(screen.getByRole("button", { name: opening.workspace.name, expanded: false }));
      await waitFor(() => {
        expect(workspaces).toHaveBeenCalledTimes(1);
      });
    }
    read.mockRejectedValueOnce(new Error("offline"));
    await act(async () => {
      await client.refetchQueries({
        queryKey:
          source === "settings" ? ["chat-settings"] : queryKeys.projectWorkspaceCatalog(opening.projectID),
      });
    });
    expect(await screen.findByTestId("error-state")).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: appI18n.t("app.retry") }));
    expect(await screen.findByDisplayValue("unsent input")).toBeInTheDocument();
    expect(read).toHaveBeenCalledTimes(3);
    expect(send).not.toHaveBeenCalled();
  },
);

it("keeps Workspace opening failure owned by Chat and retries with selection and input retained", async () => {
  const view = setup();
  const read = vi
    .spyOn(view.services.api, "listWorkspaces")
    .mockRejectedValueOnce(new Error("offline"))
    .mockResolvedValue({
      projectID: opening.projectID,
      offset: 0,
      workspaces: [opening.workspace],
      nextOffset: null,
    });
  expect(read).not.toHaveBeenCalled();
  act(() => {
    view.result.current.composer.edit("keep");
    view.result.current.setWorkspaceOpen(true);
  });
  await waitFor(() => {
    expect(view.result.current.workspaceCatalog.isError).toBe(true);
  });
  await act(async () => {
    await view.result.current.workspaceCatalog.refetch();
  });
  await waitFor(() => {
    expect(view.result.current.workspaceCatalog.isSuccess).toBe(true);
  });
  expect(view.result.current.workspaceOpen).toBe(true);
  expect(view.result.current.workspace).toEqual(opening.workspace);
  expect(view.result.current.composer.text).toBe("keep");
  expect(read).toHaveBeenCalledTimes(2);
  expect(view.steer).not.toHaveBeenCalled();
});

it("retains Workspace rows on directional failure and retries only that page", async () => {
  const view = setup();
  const first = { projectID: opening.projectID, offset: 0, workspaces: [opening.workspace], nextOffset: 100 };
  const read = vi
    .spyOn(view.services.api, "listWorkspaces")
    .mockResolvedValueOnce(first)
    .mockRejectedValueOnce(new Error("offline"))
    .mockResolvedValue({ projectID: opening.projectID, offset: 100, workspaces: [], nextOffset: null });
  act(() => {
    view.result.current.setWorkspaceOpen(true);
  });
  await waitFor(() => {
    expect(view.result.current.workspaceCatalog.isSuccess).toBe(true);
  });
  await act(async () => {
    await view.result.current.workspaceCatalog.fetchNextPage();
  });
  await waitFor(() => {
    expect(view.result.current.workspaceCatalog.isFetchNextPageError).toBe(true);
  });
  expect(view.result.current.workspaceCatalog.data?.pages).toEqual([first]);
  await act(async () => {
    await view.result.current.workspaceCatalog.fetchNextPage();
  });
  await waitFor(() => {
    expect(view.result.current.workspaceCatalog.isSuccess).toBe(true);
  });
  expect(read.mock.calls).toEqual([
    [opening.projectID, 0],
    [opening.projectID, 100],
    [opening.projectID, 100],
  ]);
  expect(view.steer).not.toHaveBeenCalled();
});

it("keeps opening, text, settings edits and abandonment entirely client-only", async () => {
  const view = setup();
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("unsent");
    const settings = view.result.current.settings;
    if (settings.kind !== "ready-new-chat") throw new Error("Settings unavailable");
    settings.activate({ kind: "supervisor", value: "off" });
  });
  expect(view.result.current.composer.text).toBe("unsent");
  expect(view.result.current.target).toEqual(newChatTarget);
  view.unmount();
  for (const operation of [
    view.draft,
    view.read,
    view.observe,
    view.steer,
    view.queue,
    view.goal,
    view.compact,
  ])
    expect(operation).not.toHaveBeenCalled();
});

it.each(["registered", "compact"])("adopts the identified rejection of a %s command", async (kind) => {
  const view = setup([
    {
      token: "/custom-review",
      aliases: [],
      description: null,
      preview: null,
      execution: { kind: "prompt", catalogIdentity: "test:review" },
    },
  ]);
  const rejected = {
    sessionID: "command-session",
    outcome: { kind: "not_accepted", reason: { kind: "too_soon" } },
  } as const;
  view.steer.mockResolvedValue(rejected);
  view.compact.mockResolvedValue(rejected);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  const text = kind === "registered" ? "/custom-review\tchanges" : "/compact keep decisions";
  act(() => {
    view.result.current.composer.edit(text);
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.result.current.target).toMatchObject({ kind: "session", sessionID: "command-session" });
  });
  expect(view.result.current.composer.text).toBe(text);
  if (kind === "registered")
    expect(view.steer).toHaveBeenCalledWith(
      expect.objectContaining({ kind: "new_chat" }),
      {
        kind: "command",
        catalogIdentity: "test:review",
        token: "/custom-review",
        separatorWhitespace: "\t",
        arguments: "changes",
      },
      expect.anything(),
    );
  else
    expect(view.compact).toHaveBeenCalledWith(expect.objectContaining({ kind: "new_chat" }), {
      token: "/compact",
      separatorWhitespace: " ",
      rawGuidance: "keep decisions",
    });
});

it("adopts accepted Send in place and saves only the visible unsent editor to its Session", async () => {
  const view = setup();
  const request = deferred<ChatInputMutationResult>();
  view.steer.mockReturnValue(request.promise);
  await waitFor(() => {
    expect(view.result.current.composer.draft.kind).toBe("ready");
  });
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("submitted");
  });
  act(() => {
    view.result.current.composer.submit("send");
  });
  expect(view.result.current.composer.text).toBe("submitted");
  expect(view.result.current.composer.interactionRestricted).toBe(true);
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  expect(view.result.current.composer.text).toBe("");
  act(() => {
    view.result.current.composer.edit("later typing");
  });
  await act(async () => {
    request.resolve({
      sessionID: "session-created",
      outcome: {
        kind: "accepted",
        disposition: "started_turn",
        queueItemID: pendingWorkItemIDFromProto("79f762c8-0998-402a-bc80-6b42f3e241ed"),
        diagnostic: null,
      },
    });
  });
  expect(view.result.current.target).toEqual({
    kind: "session",
    projectID: opening.projectID,
    sessionID: "session-created",
  });
  expect(view.result.current.composer.text).toBe("later typing");
  await waitFor(() => {
    expect(view.draft).toHaveBeenCalledWith(
      expect.objectContaining({ sessionID: "session-created" }),
      "later typing",
      null,
    );
  });
  expect(view.read).not.toHaveBeenCalled();
});

it("adopts an identified rejection and restores submitted text once without comparing its content", async () => {
  const view = setup();
  const request = deferred<ChatInputMutationResult>();
  view.queue.mockReturnValue(request.promise);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("repeat");
  });
  act(() => {
    view.result.current.composer.submit("queue");
  });
  expect(view.result.current.composer.text).toBe("repeat");
  expect(view.result.current.composer.interactionRestricted).toBe(true);
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("repeat");
  });
  await act(async () => {
    request.resolve({
      sessionID: "rejected-session",
      outcome: { kind: "not_accepted", reason: { kind: "runtime_unavailable" } },
    });
  });
  expect(view.result.current.target).toMatchObject({ kind: "session", sessionID: "rejected-session" });
  expect(view.result.current.composer.text).toBe("repeat\nrepeat");
  await waitFor(() => {
    expect(view.draft).toHaveBeenCalledWith(
      expect.objectContaining({ sessionID: "rejected-session" }),
      "repeat\nrepeat",
      null,
    );
  });
  expect(view.read).not.toHaveBeenCalled();
});

it.each(["creation failed", "response lost"])(
  "retains New Chat text without discovery or replay when %s",
  async (message) => {
    const view = setup();
    const request = deferred<ChatInputMutationResult>();
    view.steer.mockReturnValue(request.promise);
    await waitFor(() => {
      expect(view.result.current.settings.kind).toBe("ready-new-chat");
    });
    act(() => {
      view.result.current.composer.edit("original");
    });
    act(() => {
      view.result.current.composer.submit("send");
    });
    expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({ ok: true, value: "original" });
    expect(view.result.current.composer.interactionRestricted).toBe(true);
    await waitFor(
      () => {
        expect(view.result.current.composer.interactionRestricted).toBe(false);
      },
      {
        timeout: 3000,
      },
    );
    act(() => {
      view.result.current.composer.edit("later");
    });
    await act(async () => {
      request.reject(new Error(message));
    });
    expect(view.result.current.target).toEqual(newChatTarget);
    expect(view.result.current.composer.text).toBe("later\noriginal");
    expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({
      ok: true,
      value: "later\noriginal",
    });
    expect(view.steer).toHaveBeenCalledTimes(1);
    expect(view.draft).not.toHaveBeenCalled();
    expect(view.services.transport.descriptorCalls).toHaveLength(0);
  },
);

it("applies concurrent results in delivery order while draft writes retain captured targets", async () => {
  const view = setup();
  const first = deferred<ChatInputMutationResult>();
  const second = deferred<ChatInputMutationResult>();
  const firstSave = deferred<undefined>();
  view.steer.mockReturnValue(first.promise);
  view.queue.mockReturnValue(second.promise);
  view.draft.mockReturnValueOnce(firstSave.promise);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("first");
  });
  act(() => {
    view.result.current.composer.submit("send");
  });
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("second");
  });
  act(() => {
    view.result.current.composer.submit("queue");
  });
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("during");
  });
  await act(async () => {
    second.resolve({
      sessionID: "second",
      outcome: { kind: "not_accepted", reason: { kind: "runtime_unavailable" } },
    });
  });
  expect(view.result.current.target).toMatchObject({ sessionID: "second" });
  expect(view.result.current.composer.text).toBe("during\nsecond");
  await act(async () => {
    first.resolve({
      sessionID: "first",
      outcome: { kind: "not_accepted", reason: { kind: "runtime_unavailable" } },
    });
  });
  expect(view.result.current.target).toMatchObject({ sessionID: "first" });
  expect(view.result.current.composer.text).toBe("during\nsecond\nfirst");
  expect(view.draft).toHaveBeenCalledTimes(1);
  await act(async () => {
    firstSave.resolve(undefined);
  });
  await waitFor(() => {
    expect(view.draft).toHaveBeenCalledWith(
      expect.objectContaining({ sessionID: "first" }),
      "during\nsecond\nfirst",
      null,
    );
  });
  expect(view.draft.mock.calls[0]).toEqual([
    expect.objectContaining({ sessionID: "second" }),
    "during\nsecond",
    null,
  ]);
});

it("restores a late creation failure into the Session already adopted by another action", async () => {
  const view = setup();
  const first = deferred<ChatInputMutationResult>();
  const second = deferred<ChatInputMutationResult>();
  view.steer.mockReturnValue(first.promise);
  view.queue.mockReturnValue(second.promise);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("first");
  });
  act(() => {
    view.result.current.composer.submit("send");
  });
  await waitFor(
    () => {
      expect(view.result.current.composer.interactionRestricted).toBe(false);
    },
    {
      timeout: 3000,
    },
  );
  act(() => {
    view.result.current.composer.edit("second");
  });
  act(() => {
    view.result.current.composer.submit("queue");
  });
  await act(async () => {
    second.resolve({
      sessionID: "second",
      outcome: {
        kind: "accepted",
        disposition: "started_turn",
        queueItemID: pendingWorkItemIDFromProto("79f762c8-0998-402a-bc80-6b42f3e241ed"),
        diagnostic: null,
      },
    });
  });
  await act(async () => {
    first.reject(new Error("lost"));
  });
  expect(view.result.current.target).toMatchObject({ kind: "session", sessionID: "second" });
  expect(view.result.current.composer.text).toBe("first");
  expect(readBrowserStorage("local", "desktop.newChatDraft")).toEqual({ ok: true, value: "" });
});

it("keeps text but replaces edited settings when selecting another workspace before dispatch", async () => {
  const view = setup();
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  act(() => {
    view.result.current.composer.edit("/name Keep");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  act(() => {
    view.result.current.composer.edit("/wt switch topic");
  });
  await act(async () => {
    view.result.current.composer.submit("send");
  });
  act(() => {
    view.result.current.composer.edit("keep me");
    const settings = view.result.current.settings;
    if (settings.kind !== "ready-new-chat") throw new Error("Settings unavailable");
    settings.activate({ kind: "supervisor", value: "off" });
  });
  const changed = { ...baseline, agentRole: "other", supervisor: "all" as const };
  const choice = catalog.catalog.choices[0];
  if (choice === undefined) throw new Error("Missing choice");
  const loading = deferred<ChatSettingsRead>();
  vi.spyOn(view.services.api.chat, "getSettings").mockReturnValueOnce(loading.promise);
  act(() => {
    view.result.current.selectWorkspace({
      id: "workspace-2",
      name: "Second",
      rootPath: "/second",
      isDefault: false,
    });
  });
  expect(view.result.current.composer.text).toBe("keep me");
  expect(view.result.current.composer.canSubmit).toBe(false);
  await act(async () => {
    loading.resolve({
      kind: "new_chat",
      catalog: {
        initialAgentRole: changed.agentRole,
        choices: [{ ...choice, agent: { ...choice.agent, role: "other" }, baseline: changed }],
      },
    });
  });
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  expect(view.result.current.composer.canSubmit).toBe(true);
  view.steer.mockReturnValue(deferred<ChatInputMutationResult>().promise);
  act(() => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.steer).toHaveBeenCalledWith(
      {
        kind: "new_chat",
        projectID: opening.projectID,
        workspace: { workspaceID: "workspace-2" },
        initialSettings: changed,
        name: "Keep",
        worktreeSelector: null,
      },
      { kind: "text", text: "keep me" },
      expect.anything(),
    );
  });
});

it("rejects a previously rendered workspace action while any first input request is pending", async () => {
  const view = setup();
  view.steer.mockReturnValue(deferred<ChatInputMutationResult>().promise);
  await waitFor(() => {
    expect(view.result.current.settings.kind).toBe("ready-new-chat");
  });
  const selectWorkspace = view.result.current.selectWorkspace;
  act(() => {
    view.result.current.composer.edit("pending input");
  });
  act(() => {
    view.result.current.composer.submit("send");
  });
  await waitFor(() => {
    expect(view.steer).toHaveBeenCalledTimes(1);
  });
  act(() => {
    selectWorkspace({ id: "workspace-2", name: "Second", rootPath: "/second", isDefault: false });
  });
  expect(view.result.current.target).toEqual(newChatTarget);
});
