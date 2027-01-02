import { afterEach, expect, it, vi } from "bun:test";
import { act, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { toBeVisible } from "@testing-library/jest-dom/matchers";
import userEvent from "@testing-library/user-event";
import { createElement } from "react";
import { QueryClient } from "@tanstack/react-query";
import { queryKeys } from "@/app-facade";
import { mainViewRead } from "@/test-support/chat-runtime";

import {
  ChatOperationError,
  RpcError,
  type ChatContext,
  type ChatSettings,
  type ChatSettingsMutationResponse,
  type ChatSettingsRead,
  type ChatMainView,
  type InitialChatSettings,
} from "@/api";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import type { ChatSettingsFeature } from "./index";
import { useChatSettings, type ChatSettingsOptions } from "./chatSettingsTestOwner";
import * as ui from "@/ui";
import { appI18n } from "@/i18n";
import { ChatContextControl } from "./ChatContextControl";

afterEach(() => {
  vi.restoreAllMocks();
});

const sessionID = "123e4567-e89b-42d3-a456-426614174000";
const target = {
  kind: "session",
  projectID: "project-1",
  sessionID,
} as const;
const navigation = {
  projectID: target.projectID,
  openTask: vi.fn<(taskID: string) => void>(),
  openParentSession: vi.fn<(previousSessionID: string) => void>(),
};
const connected = {
  ...navigation,
  authoritativeRefreshGeneration: Symbol("initial"),
} as const;
const settings: ChatSettings = {
  selectedAgent: { role: "default", model: "model", thinking: "medium" },
  agentChoices: [
    {
      role: "default",
      model: "model",
      thinking: "medium",
    },
  ],
  agentEditability: { kind: "editable" },
  agentLocked: false,
  cachingLocked: false,
  workflowLocked: false,
  supervisor: { value: "off", baseline: "off", editability: { kind: "editable" } },
  thinking: { kind: "custom", value: "medium", baselineValue: "medium", editability: { kind: "editable" } },
  fast: { kind: "supported", value: false, editability: { kind: "editable" } },
  questions: { capable: true, enabled: true, editability: { kind: "editable" } },
  autoCompaction: { policy: "optional", stored: true, effective: true, editability: { kind: "editable" } },
};
const initialRead: Extract<ChatSettingsRead, { kind: "session" }> = {
  kind: "session",
  settings,
  session: { sessionID, shortID: null, previousSessionID: null, task: null },
};
const context: ChatContext = {
  contextWindowTokens: 100,
  usedTokens: 20,
  remainingTokens: 80,
  automaticThresholdTokens: 80,
  autoCompactionEnabled: true,
  compactionMode: "local",
  completedCompactionCount: 0,
  compactionRunning: false,
  manualCompactAvailable: true,
};
function contextClient() {
  const client = new QueryClient();
  client.setQueryData(queryKeys.chatMainView(sessionID), { ...mainViewRead().mainView, sessionID });
  return client;
}
function displayedContext(client: QueryClient) {
  return client.getQueryData<ChatMainView>(queryKeys.chatMainView(sessionID))?.status;
}
function response(value: ChatSettings = settings): ChatSettingsMutationResponse {
  return {
    settings: value,
    session: initialRead.session,
    context,
    result: { kind: "applied", changed: true },
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((resolveValue, rejectError) => {
    resolve = resolveValue;
    reject = rejectError;
  });
  return { promise, resolve, reject };
}

const settingsFailureOperation = "settings.commit";
const settingsFailureCause = "disk full";

function typedSettingsFailure() {
  return new ChatOperationError(
    new RpcError({
      code: "internal_failure",
      message: "settings.commit (internal_failure)",
      method: "kent.api.chat_settings.chat_settings_service.mutate",
    }),
    {
      kind: "internal_failure",
      operation: settingsFailureOperation,
      cause: settingsFailureCause,
    },
  );
}

function SessionSettingsChipHost() {
  const feature = useChatSettings({ ...connected, target });
  return feature.kind === "ready-session" ? feature.settingsChip : null;
}

it("requires confirmation before switching a cached Session Agent", async () => {
  const services = createTestServices([]);
  const agent = settings.agentChoices[0];
  if (agent === undefined) throw new Error("Missing Agent fixture.");
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue({
    ...initialRead,
    settings: { ...settings, cachingLocked: true, agentChoices: [agent, { ...agent, role: "reviewer" }] },
  });
  const pending = deferred<ChatSettingsMutationResponse>();
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(pending.promise);
  const user = userEvent.setup({ skipHover: true, delay: null });
  render(
    <TestAppProviders skipAnimations services={services}>
      <SessionSettingsChipHost />
    </TestAppProviders>,
  );
  await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  await user.click(screen.getByText("default"));
  await user.click(await screen.findByText("reviewer"));
  expect(mutate).not.toHaveBeenCalled();
  let dialog = await screen.findByRole("dialog", { name: appI18n.t("chatSettings.switchAgent") });
  expect(within(dialog).getByRole("button", { name: appI18n.t("chatSettings.cancelSwitch") })).toHaveFocus();
  await user.keyboard("{Enter}");
  await waitFor(() => {
    expect(dialog.isConnected).toBe(false);
  });
  expect(mutate).not.toHaveBeenCalled();
  await user.hover(screen.getByRole("button", { name: appI18n.t("chatSettings.open") }));
  await user.click(screen.getByText("default"));
  await user.click(await screen.findByText("reviewer"));
  dialog = await screen.findByRole("dialog", { name: appI18n.t("chatSettings.switchAgent") });
  await user.click(within(dialog).getByRole("button", { name: appI18n.t("chatSettings.confirmSwitch") }));
  expect(mutate).toHaveBeenCalledTimes(1);
  expect(mutate).toHaveBeenCalledWith(target, { kind: "agent", role: "reviewer" });
  expect(
    within(dialog).getByRole("button", { name: appI18n.t("chatSettings.confirmSwitch") }),
  ).toBeDisabled();
  await act(async () => {
    pending.resolve(response());
    await pending.promise;
  });
  await waitFor(() => {
    expect(dialog.isConnected).toBe(false);
  });
});

it.each(["subscription", "api_key", "no_auth"] as const)(
  "shows the saved Session Connection mode %s in Settings",
  async (mode) => {
    const services = createTestServices([]);
    const connection = { id: "saved-connection", mode };
    vi.spyOn(services.api.chat, "getSettings").mockResolvedValue({
      ...initialRead,
      session: { ...initialRead.session, connection },
    });
    render(<SessionSettingsChipHost />, {
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, skipAnimations: true, children }),
    });
    const user = userEvent.setup({ skipHover: true });
    await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
    const connectionRow = await screen.findByText(
      appI18n.t("chatSettings.sessionConnection", {
        id: connection.id,
        mode: appI18n.t(`chatSettings.connectionModes.${mode}`),
      }),
    );
    await waitFor(() => {
      expect(toBeVisible(connectionRow).pass).toBe(true);
    });
  },
);

it("omits the Session Connection row when the server does not project it", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  render(<SessionSettingsChipHost />, {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  await userEvent.setup().hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  expect(
    screen.queryByText(
      appI18n.t("chatSettings.sessionConnection", {
        id: "saved-connection",
        mode: appI18n.t("chatSettings.connectionModes.subscription"),
      }),
    ),
  ).toBeNull();
});

it("keeps Auto-compaction changes and rollback in Settings, outside Context", async () => {
  const services = createTestServices([]);
  const read = vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const contextRead = vi.spyOn(services.api.chat, "getContext");
  const mutation = deferred<ChatSettingsMutationResponse>();
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(mutation.promise);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  function Host() {
    const feature = useChatSettings({ ...connected, target });
    return (
      <>
        {feature.kind === "ready-session" ? feature.settingsChip : null}
        <ChatContextControl
          used={20}
          window={100}
          compacting={false}
          policyDisabled={false}
          compact={vi.fn()}
        />
      </>
    );
  }
  const user = userEvent.setup({ skipHover: true });
  render(
    <TestAppProviders skipAnimations services={services}>
      <Host />
    </TestAppProviders>,
  );
  await screen.findByRole("button", { name: appI18n.t("chatSettings.open") });
  await user.hover(screen.getByRole("button", { name: "20%" }));
  expect(screen.queryByRole("switch")).not.toBeInTheDocument();
  await user.hover(screen.getByRole("button", { name: appI18n.t("chatSettings.open") }));
  const toggle = screen.getByRole("switch", { name: appI18n.t("chatSettings.autoCompaction") });
  expect(toggle).toBeChecked();
  await user.click(toggle);
  expect(toggle).not.toBeChecked();
  expect(mutate).toHaveBeenCalledTimes(1);
  expect(mutate).toHaveBeenCalledWith(target, { kind: "auto_compaction", enabled: false });
  await act(async () => {
    mutation.reject(typedSettingsFailure());
  });
  expect(screen.getByRole("switch", { name: appI18n.t("chatSettings.autoCompaction") })).toBeChecked();
  expect(notice).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(1);
  expect(contextRead).not.toHaveBeenCalled();
});

it("activates nested Settings controls once", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockResolvedValue(response());
  const user = userEvent.setup({ skipHover: true });
  render(
    <TestAppProviders skipAnimations services={services}>
      <SessionSettingsChipHost />
    </TestAppProviders>,
  );
  await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  const popover = screen.getByRole("dialog");
  await user.click(within(popover).getByRole("radio", { name: appI18n.t("chatSettings.supervisorAlways") }));
  expect(mutate).toHaveBeenCalledTimes(1);
  expect(mutate).toHaveBeenCalledWith(target, { kind: "supervisor", value: "all" });
  mutate.mockClear();
  for (const [label, operation] of [
    [appI18n.t("chatSettings.fast"), { kind: "fast", enabled: true }],
    [appI18n.t("chatSettings.questions"), { kind: "questions", enabled: false }],
    [appI18n.t("chatSettings.autoCompaction"), { kind: "auto_compaction", enabled: false }],
  ] as const) {
    await user.click(within(popover).getByRole("switch", { name: label }));
    expect(mutate).toHaveBeenCalledTimes(1);
    expect(mutate).toHaveBeenCalledWith(target, operation);
    mutate.mockClear();
  }
  const thinkingInput = within(popover).getByRole("textbox", { name: appI18n.t("chatSettings.thinking") });
  await user.clear(thinkingInput);
  await user.type(thinkingInput, "custom value");
  await user.click(within(popover).getByRole("button", { name: appI18n.t("chatSettings.commitThinking") }));
  expect(mutate).toHaveBeenCalledTimes(1);
  expect(mutate).toHaveBeenCalledWith(target, { kind: "thinking", value: "custom value" });
  mutate.mockClear();
});

it.each([
  {
    policy: "disabled" as const,
    autoCompaction: {
      policy: "disabled" as const,
      stored: true,
      effective: false as const,
      editability: { kind: "policy_disabled" as const },
    },
  },
  {
    policy: "required" as const,
    autoCompaction: {
      policy: "required" as const,
      stored: false,
      effective: true as const,
      editability: { kind: "workflow_lock" as const },
    },
  },
])("shows authoritative $policy Auto-compaction as on while unavailable", async ({ autoCompaction }) => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue({
    ...initialRead,
    settings: { ...settings, autoCompaction },
  });
  const user = userEvent.setup({ skipHover: true });
  render(
    <TestAppProviders skipAnimations services={services}>
      <SessionSettingsChipHost />
    </TestAppProviders>,
  );
  await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  const control = within(screen.getByRole("dialog")).getByRole("switch", {
    name: appI18n.t("chatSettings.autoCompaction"),
  });
  expect(control).toBeChecked();
  expect(control).toBeDisabled();
});

it("sends repeated Supervisor segment activations while an earlier request is pending", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const first = deferred<ChatSettingsMutationResponse>();
  const second = deferred<ChatSettingsMutationResponse>();
  const mutate = vi
    .spyOn(services.api.chat, "mutateSettings")
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const user = userEvent.setup({ skipHover: true });
  render(
    <TestAppProviders skipAnimations services={services}>
      <SessionSettingsChipHost />
    </TestAppProviders>,
  );
  await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  const always = within(screen.getByRole("dialog")).getByRole("radio", {
    name: appI18n.t("chatSettings.supervisorAlways"),
  });
  await user.click(always);
  expect(always).toBeChecked();
  await user.click(always);
  await waitFor(() => {
    expect(mutate).toHaveBeenCalledTimes(2);
  });
  expect(mutate).toHaveBeenNthCalledWith(1, target, { kind: "supervisor", value: "all" });
  expect(mutate).toHaveBeenNthCalledWith(2, target, { kind: "supervisor", value: "all" });
  await act(async () => {
    first.resolve(response());
    second.resolve(response());
    await Promise.all([first.promise, second.promise]);
  });
});

it("omits Thinking when the Agent offers only one level", async () => {
  const services = createTestServices([]);
  const singleValueThinking: ChatSettings = {
    ...settings,
    thinking: {
      kind: "enumerated",
      value: "medium",
      baselineValue: "medium",
      values: ["medium"],
      editability: { kind: "editable" },
    },
  };
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue({
    ...initialRead,
    settings: singleValueThinking,
  });
  const mutate = vi
    .spyOn(services.api.chat, "mutateSettings")
    .mockResolvedValue(response(singleValueThinking));
  const user = userEvent.setup({ skipHover: true });
  render(
    <TestAppProviders skipAnimations services={services}>
      <SessionSettingsChipHost />
    </TestAppProviders>,
  );
  await user.hover(await screen.findByRole("button", { name: appI18n.t("chatSettings.open") }));
  const popover = screen.getByRole("dialog");
  expect(within(popover).queryByRole("slider")).not.toBeInTheDocument();
  expect(within(popover).queryByText(appI18n.t("chatSettings.thinking"))).not.toBeInTheDocument();
  expect(mutate).not.toHaveBeenCalled();
});

it("reports an ordinary settings mutation failure without exposing internal diagnostics", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const failure = typedSettingsFailure();
  vi.spyOn(services.api.chat, "mutateSettings").mockRejectedValue(failure);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  await act(async () => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    await result.current.activate({ kind: "questions", enabled: false }).catch(() => undefined);
  });
  expect(notice).toHaveBeenCalledWith(expect.objectContaining({ tone: "danger" }));
  const failureNotice = notice.mock.lastCall?.[0];
  expect(failureNotice?.body).toBeTruthy();
  expect(failureNotice?.body).not.toContain(settingsFailureOperation);
  expect(failureNotice?.body).not.toContain(settingsFailureCause);
  expect(failureNotice?.onAction).toBeUndefined();
  notice.mockRestore();
});

it("loads ordinary Session Settings through the same feature boundary", async () => {
  const services = createTestServices([]);
  const read = deferred<ChatSettingsRead>();
  const getSettings = vi.spyOn(services.api.chat, "getSettings").mockReturnValue(read.promise);
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  expect(result.current).toMatchObject({ kind: "loading-session" });
  await act(async () => {
    read.resolve(initialRead);
    await read.promise;
  });
  expect(result.current).toMatchObject({
    kind: "ready-session",
    settings,
    session: initialRead.session,
  });
  expect(getSettings).toHaveBeenCalledTimes(1);
  expect(getSettings).toHaveBeenCalledWith(target);
});

it("keeps the current Agent until the server completes the switch and exposes request loading", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const pending = deferred<ChatSettingsMutationResponse>();
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(pending.promise);
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected Session.");
    void result.current.activate({ kind: "agent", role: "reviewer" });
  });
  await waitFor(() => {
    expect(result.current).toMatchObject({ agentPending: true });
  });
  expect(result.current).toMatchObject({ settings: { selectedAgent: settings.selectedAgent } });
  await act(async () => {
    if (result.current.kind !== "ready-session") throw new Error("Expected Session.");
    await expect(result.current.activate({ kind: "fast", enabled: true })).rejects.toBeInstanceOf(Error);
    await expect(result.current.activate({ kind: "agent", role: "reviewer" })).rejects.toBeInstanceOf(Error);
  });
  expect(result.current).toMatchObject({ agentPending: true });
  expect(mutate).toHaveBeenCalledTimes(1);
  const switched = response({ ...settings, selectedAgent: { ...settings.selectedAgent, role: "reviewer" } });
  await act(async () => {
    pending.resolve(switched);
    await pending.promise;
  });
  await waitFor(() => {
    expect(result.current).toMatchObject({
      agentPending: false,
      settings: { selectedAgent: switched.settings.selectedAgent },
    });
  });
});

it("does not manufacture a Main View from a Settings response before one has loaded", async () => {
  const services = createTestServices([]);
  const queryClient = new QueryClient();
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  vi.spyOn(services.api.chat, "mutateSettings").mockResolvedValue(response());
  const read = vi.spyOn(services.api.chat, "getMainView");
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, queryClient, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  await act(async () => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    await result.current.activate({ kind: "questions", enabled: false });
  });
  expect(displayedContext(queryClient)).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
});

it("applies overlapping successes and their Context in delivery order", async () => {
  const services = createTestServices([]);
  const read = vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const first = deferred<ChatSettingsMutationResponse>();
  const second = deferred<ChatSettingsMutationResponse>();
  const mutate = vi
    .spyOn(services.api.chat, "mutateSettings")
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const queryClient = contextClient();
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) =>
      createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    void result.current.activate({ kind: "questions", enabled: false });
    void result.current.activate({ kind: "fast", enabled: true });
  });
  await waitFor(() => {
    expect(mutate).toHaveBeenCalledTimes(2);
  });
  expect(result.current).toMatchObject({
    settings: { questions: { enabled: false }, fast: { value: true } },
  });
  const deliveredSecond = response({ ...settings, supervisor: { ...settings.supervisor, value: "all" } });
  await act(async () => {
    second.resolve(deliveredSecond);
    await second.promise;
  });
  expect(result.current).toMatchObject({ settings: deliveredSecond.settings });
  expect(displayedContext(queryClient)?.contextUsage.usedTokens).toBe(deliveredSecond.context.usedTokens);
  const deliveredFirst = {
    ...response({ ...settings, questions: { ...settings.questions, enabled: false } }),
    context: { ...context, usedTokens: 30, remainingTokens: 70 },
  };
  await act(async () => {
    first.resolve(deliveredFirst);
    await first.promise;
  });
  expect(result.current).toMatchObject({ settings: deliveredFirst.settings });
  expect(displayedContext(queryClient)?.contextUsage.usedTokens).toBe(deliveredFirst.context.usedTokens);
  expect(read).toHaveBeenCalledTimes(1);
});

it("applies a late typed rejection as complete authoritative state and reports its diagnostic without Retry", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const first = deferred<ChatSettingsMutationResponse>();
  const second = deferred<ChatSettingsMutationResponse>();
  vi.spyOn(services.api.chat, "mutateSettings")
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  const queryClient = contextClient();
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) =>
      createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    void result.current.activate({ kind: "thinking", value: "unsupported request" });
    void result.current.activate({ kind: "questions", enabled: false });
  });
  await act(async () => {
    second.resolve(response());
    await second.promise;
  });
  const rejected: ChatSettingsMutationResponse = {
    ...response({ ...settings, supervisor: { ...settings.supervisor, value: "all" } }),
    result: { kind: "rejected", reason: "thinking_unavailable" },
    context: { ...context, usedTokens: 30, remainingTokens: 70 },
  };
  await act(async () => {
    first.resolve(rejected);
    await first.promise;
  });
  expect(result.current).toMatchObject({ settings: rejected.settings, session: rejected.session });
  expect(displayedContext(queryClient)?.contextUsage.usedTokens).toBe(rejected.context.usedTokens);
  expect(notice).toHaveBeenCalledTimes(1);
  expect(notice.mock.lastCall?.[0].onAction).toBeUndefined();
  notice.mockRestore();
});

it.each(["applied", "rejected"] as const)(
  "rolls an ordinary failure back to the last-delivered %s projection",
  async (outcome) => {
    const services = createTestServices([]);
    const read = vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
    const first = deferred<ChatSettingsMutationResponse>();
    const second = deferred<ChatSettingsMutationResponse>();
    const third = deferred<ChatSettingsMutationResponse>();
    vi.spyOn(services.api.chat, "mutateSettings")
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise)
      .mockReturnValueOnce(third.promise);
    const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
    const queryClient = contextClient();
    const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
    });
    await waitFor(() => {
      expect(result.current.kind).toBe("ready-session");
    });
    act(() => {
      if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
      void result.current.activate({ kind: "thinking", value: "will fail" }).catch(() => undefined);
      void result.current.activate({ kind: "questions", enabled: false });
    });
    const delivered: ChatSettingsMutationResponse = {
      ...response({ ...settings, supervisor: { ...settings.supervisor, value: "all" } }),
      result:
        outcome === "applied"
          ? { kind: "applied", changed: true }
          : { kind: "rejected", reason: "agent_locked" },
    };
    await act(async () => {
      second.resolve(delivered);
      await second.promise;
    });
    await act(async () => {
      if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
      void result.current.activate({ kind: "questions", enabled: false });
    });
    expect(result.current).toMatchObject({ settings: { questions: { enabled: false } } });
    await act(async () => {
      first.reject(new Error("disk full"));
      await first.promise.catch(() => undefined);
    });
    await waitFor(() => {
      expect(result.current).toMatchObject({ settings: delivered.settings, session: delivered.session });
    });
    expect(displayedContext(queryClient)?.contextUsage.usedTokens).toBe(delivered.context.usedTokens);
    expect(notice).toHaveBeenCalledTimes(outcome === "applied" ? 1 : 2);
    expect(notice.mock.lastCall?.[0].onAction).toBeUndefined();
    await act(async () => {
      third.resolve(response());
      await third.promise;
    });
    expect(result.current).toMatchObject({ settings });
    expect(read).toHaveBeenCalledTimes(1);
    notice.mockRestore();
  },
);

it("drops old Session completions after target replacement and installs the newly read Agent lock", async () => {
  const services = createTestServices([]);
  const newSessionID = "223e4567-e89b-42d3-a456-426614174000";
  const nextRead = deferred<ChatSettingsRead>();
  vi.spyOn(services.api.chat, "getSettings")
    .mockResolvedValueOnce(initialRead)
    .mockReturnValueOnce(nextRead.promise);
  const mutation = deferred<ChatSettingsMutationResponse>();
  vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(mutation.promise);
  const queryClient = contextClient();
  const originalContext = displayedContext(queryClient);
  const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
    (options) => useChatSettings(options),
    {
      initialProps: { ...connected, target },
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
    },
  );
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    void result.current.activate({ kind: "questions", enabled: false });
  });
  rerender({ ...connected, target: { ...target, sessionID: newSessionID } });
  expect(result.current).toMatchObject({ kind: "loading-session" });
  const rebased: Extract<ChatSettingsRead, { kind: "session" }> = {
    kind: "session",
    settings: {
      ...settings,
      agentLocked: true,
      workflowLocked: true,
      agentEditability: { kind: "workflow_lock" },
      supervisor: { ...settings.supervisor, value: "all" },
    },
    session: { sessionID: newSessionID, shortID: null, previousSessionID: sessionID, task: null },
  };
  await act(async () => {
    nextRead.resolve(rebased);
    await nextRead.promise;
  });
  expect(result.current).toMatchObject({
    kind: "ready-session",
    settings: rebased.settings,
    session: rebased.session,
  });
  await act(async () => {
    mutation.resolve(response());
    await mutation.promise;
  });
  expect(result.current).toMatchObject({ settings: rebased.settings, session: rebased.session });
  expect(displayedContext(queryClient)).toEqual(originalContext);
});

it("replaces New Chat selection with ordinary Session loading before installing creation-time rebase", async () => {
  const services = createTestServices([]);
  const initialSettings: InitialChatSettings = {
    agentRole: "default",
    supervisor: "off",
    thinking: "medium",
    fast: false,
    questionsEnabled: true,
    autoCompactionEnabled: true,
  };
  const agent = settings.agentChoices[0];
  if (agent === undefined) throw new Error("Incomplete fixture.");
  const newRead: ChatSettingsRead = {
    kind: "new_chat",
    catalog: {
      initialAgentRole: initialSettings.agentRole,
      choices: [
        {
          agent: { ...agent, model: settings.selectedAgent.model, thinking: settings.selectedAgent.thinking },
          baseline: initialSettings,
          supervisor: settings.supervisor,
          thinking: settings.thinking,
          fast: settings.fast,
          questions: settings.questions,
          autoCompaction: settings.autoCompaction,
        },
      ],
    },
  };
  const sessionRead = deferred<ChatSettingsRead>();
  vi.spyOn(services.api.chat, "getSettings")
    .mockResolvedValueOnce(newRead)
    .mockReturnValueOnce(sessionRead.promise);
  const seen: string[] = [];
  const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
    (options: ChatSettingsOptions) => {
      const value = useChatSettings(options);
      seen.push(value.kind);
      return value;
    },
    {
      initialProps: {
        target: { kind: "new_chat", projectID: target.projectID, workspace: { workspaceID: "workspace-1" } },
        onInitialSettingsChange: vi.fn(),
      },
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, skipAnimations: true, children }),
    },
  );
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-new-chat");
  });
  act(() => {
    if (result.current.kind !== "ready-new-chat") throw new Error("Expected New Chat.");
    result.current.activate({ kind: "thinking", value: "transient input" });
  });
  seen.length = 0;
  rerender({ ...connected, target });
  expect(seen.every((kind) => kind === "loading-session")).toBe(true);
  expect(result.current).toMatchObject({ kind: "loading-session" });
  const rebased: ChatSettingsRead = {
    ...initialRead,
    settings: {
      ...settings,
      agentLocked: true,
      workflowLocked: true,
      agentEditability: { kind: "workflow_lock" },
      thinking: { kind: "unsupported" },
    },
  };
  await act(async () => {
    sessionRead.resolve(rebased);
    await sessionRead.promise;
  });
  expect(result.current).toMatchObject({
    kind: "ready-session",
    settings: rebased.settings,
    session: initialRead.session,
  });
  expect(result.current).not.toHaveProperty("initialSettings");
  expect(result.current).not.toHaveProperty("catalog");
});

it("exposes whole-Chat Session read failure without retained Settings", async () => {
  const services = createTestServices([]);
  const read = deferred<ChatSettingsRead>();
  vi.spyOn(services.api.chat, "getSettings").mockReturnValue(read.promise);
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  const failure = new Error("Session unavailable");
  await act(async () => {
    read.reject(failure);
    await read.promise.catch(() => undefined);
  });
  expect(result.current).toMatchObject({ kind: "failed-session", error: failure });
});

it("preserves exact custom Thinking input and returns distinct completions for the later editor", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(initialRead);
  const accepted = deferred<ChatSettingsMutationResponse>();
  const rejected = deferred<ChatSettingsMutationResponse>();
  const error = new Error("write failed");
  const mutate = vi
    .spyOn(services.api.chat, "mutateSettings")
    .mockReturnValueOnce(accepted.promise)
    .mockReturnValueOnce(rejected.promise)
    .mockRejectedValueOnce(error);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  const { result } = renderHook(() => useChatSettings({ ...connected, target }), {
    wrapper: ({ children }) => createElement(TestAppProviders, { services, skipAnimations: true, children }),
  });
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  const activate = async (value: string) => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    return result.current.activate({ kind: "thinking", value });
  };
  const activateInAct = async (value: string) => {
    let completion: Promise<ChatSettingsMutationResponse> | undefined;
    act(() => {
      completion = activate(value);
    });
    if (completion === undefined) throw new Error("Thinking activation did not return its completion.");
    return completion;
  };
  const completion = activateInAct("  submitted exactly  ");
  await waitFor(() => {
    expect(mutate).toHaveBeenLastCalledWith(target, { kind: "thinking", value: "  submitted exactly  " });
  });
  const canonical = response({
    ...settings,
    thinking: {
      kind: "custom",
      value: "canonical",
      baselineValue: "medium",
      editability: { kind: "editable" },
    },
    selectedAgent: { ...settings.selectedAgent, thinking: "canonical" },
  });
  await act(async () => {
    accepted.resolve(canonical);
    await completion;
  });
  expect(await completion).toBe(canonical);
  expect(result.current).toMatchObject({ settings: canonical.settings });
  const rejectedCompletion = activateInAct("  keep this draft  ");
  await waitFor(() => {
    expect(mutate).toHaveBeenCalledTimes(2);
  });
  const rejection: ChatSettingsMutationResponse = {
    ...canonical,
    result: { kind: "rejected", reason: "thinking_unavailable" },
  };
  await act(async () => {
    rejected.resolve(rejection);
    await rejectedCompletion;
  });
  expect(await rejectedCompletion).toBe(rejection);
  expect(result.current).toMatchObject({ settings: canonical.settings });
  const failedCompletion = activateInAct("  keep failed draft  ").then(
    () => {
      throw new Error("Expected the failed settings mutation to reject.");
    },
    (failure: unknown) => failure,
  );
  await waitFor(() => {
    expect(mutate).toHaveBeenCalledTimes(3);
  });
  await act(async () => {
    await failedCompletion;
  });
  expect(await failedCompletion).toBe(error);
  await waitFor(() => {
    expect(notice).toHaveBeenCalledTimes(2);
  });
  expect(result.current).toMatchObject({ settings: canonical.settings });
  expect(notice).toHaveBeenCalledTimes(2);
  notice.mockRestore();
});

it("starts one read per changed host input and keeps mutations available during delivery", async () => {
  const services = createTestServices([]);
  const refresh = deferred<ChatSettingsRead>();
  const getSettings = vi
    .spyOn(services.api.chat, "getSettings")
    .mockResolvedValueOnce(initialRead)
    .mockReturnValue(refresh.promise);
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockResolvedValue(response());
  const initialGeneration = Symbol("initial");
  const nextGeneration = Symbol("refresh");
  const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
    (options) => useChatSettings(options),
    {
      initialProps: {
        target,
        ...navigation,
        authoritativeRefreshGeneration: initialGeneration,
      },
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, skipAnimations: true, children }),
    },
  );
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  const available: ChatSettingsOptions = {
    target,
    ...navigation,
    authoritativeRefreshGeneration: nextGeneration,
  };
  rerender(available);
  expect(getSettings).toHaveBeenCalledTimes(2);
  expect(result.current).toMatchObject({
    kind: "ready-session",
    settings,
  });
  rerender({ ...available, openTask: vi.fn() });
  expect(getSettings).toHaveBeenCalledTimes(2);
  await act(async () => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    await result.current.activate({ kind: "questions", enabled: false });
  });
  expect(mutate).toHaveBeenCalledTimes(1);
  await act(async () => {
    refresh.resolve(initialRead);
    await refresh.promise;
  });
  expect(getSettings).toHaveBeenCalledTimes(2);
});

it("exposes cached refresh failure and retries only the read without replaying a mutation", async () => {
  const services = createTestServices([]);
  const refresh = deferred<ChatSettingsRead>();
  const mutation = deferred<ChatSettingsMutationResponse>();
  const getSettings = vi
    .spyOn(services.api.chat, "getSettings")
    .mockResolvedValueOnce(initialRead)
    .mockReturnValue(refresh.promise);
  const mutate = vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(mutation.promise);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
    (options) => useChatSettings(options),
    {
      initialProps: { ...connected, target },
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, skipAnimations: true, children }),
    },
  );
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  rerender({
    ...connected,
    target,
    authoritativeRefreshGeneration: Symbol("next"),
  });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    void result.current.activate({ kind: "questions", enabled: false });
  });
  const delivered = response({ ...settings, questions: { ...settings.questions, enabled: false } });
  await act(async () => {
    mutation.resolve(delivered);
    await mutation.promise;
  });
  await act(async () => {
    refresh.reject(typedSettingsFailure());
    await refresh.promise.catch(() => undefined);
  });
  expect(result.current.kind).toBe("failed-session");
  expect(notice).not.toHaveBeenCalled();
  expect(getSettings).toHaveBeenCalledTimes(2);
  getSettings.mockResolvedValue({ ...initialRead, settings: delivered.settings });
  act(() => {
    if (result.current.kind !== "failed-session") throw new Error("Expected read failure");
    result.current.retry();
  });
  await waitFor(() => {
    expect(result.current).toMatchObject({ kind: "ready-session", settings: delivered.settings });
  });
  expect(getSettings).toHaveBeenCalledTimes(3);
  expect(mutate).toHaveBeenCalledTimes(1);
  notice.mockRestore();
});

it.each(["refresh-first", "mutation-first"] as const)(
  "applies refresh and mutation results in %s delivery order",
  async (order) => {
    const services = createTestServices([]);
    const refresh = deferred<ChatSettingsRead>();
    const mutation = deferred<ChatSettingsMutationResponse>();
    vi.spyOn(services.api.chat, "getSettings")
      .mockResolvedValueOnce(initialRead)
      .mockReturnValue(refresh.promise);
    vi.spyOn(services.api.chat, "mutateSettings").mockReturnValue(mutation.promise);
    const queryClient = contextClient();
    const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
      (options) => useChatSettings(options),
      {
        initialProps: { ...connected, target },
        wrapper: ({ children }) =>
          createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
      },
    );
    await waitFor(() => {
      expect(result.current.kind).toBe("ready-session");
    });
    rerender({ ...connected, target, authoritativeRefreshGeneration: Symbol("next") });
    act(() => {
      if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
      void result.current.activate({ kind: "questions", enabled: false });
    });
    const refreshValue: ChatSettingsRead = {
      ...initialRead,
      settings: { ...settings, supervisor: { ...settings.supervisor, value: "all" } },
    };
    const mutationValue = response({ ...settings, questions: { ...settings.questions, enabled: false } });
    const deliverRefresh = async () => {
      refresh.resolve(refreshValue);
      await refresh.promise;
    };
    const deliverMutation = async () => {
      mutation.resolve(mutationValue);
      await mutation.promise;
    };
    if (order === "refresh-first") {
      await act(deliverRefresh);
      expect(result.current).toMatchObject({ settings: refreshValue.settings });
      await act(deliverMutation);
      expect(result.current).toMatchObject({ settings: mutationValue.settings });
    } else {
      await act(deliverMutation);
      expect(result.current).toMatchObject({ settings: mutationValue.settings });
      await act(deliverRefresh);
      expect(result.current).toMatchObject({ settings: refreshValue.settings });
    }
    expect(displayedContext(queryClient)?.contextUsage.usedTokens).toBe(mutationValue.context.usedTokens);
  },
);

it("discards old reads and mutations through A to B to A target replacement", async () => {
  const services = createTestServices([]);
  const oldRefresh = deferred<ChatSettingsRead>();
  const oldMutation = deferred<ChatSettingsMutationResponse>();
  const abandonedRead = deferred<ChatSettingsRead>();
  const latestRead = deferred<ChatSettingsRead>();
  const getSettings = vi
    .spyOn(services.api.chat, "getSettings")
    .mockResolvedValueOnce(initialRead)
    .mockReturnValueOnce(oldRefresh.promise)
    .mockReturnValueOnce(abandonedRead.promise)
    .mockReturnValueOnce(latestRead.promise);
  vi.spyOn(services.api.chat, "mutateSettings").mockReturnValueOnce(oldMutation.promise);
  const queryClient = contextClient();
  const originalContext = displayedContext(queryClient);
  const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
  const { result, rerender } = renderHook<ChatSettingsFeature, ChatSettingsOptions>(
    (options) => useChatSettings(options),
    {
      initialProps: { ...connected, target },
      wrapper: ({ children }) =>
        createElement(TestAppProviders, { services, queryClient, skipAnimations: true, children }),
    },
  );
  await waitFor(() => {
    expect(result.current.kind).toBe("ready-session");
  });
  const generation = Symbol("refresh");
  rerender({ ...connected, target, authoritativeRefreshGeneration: generation });
  act(() => {
    if (result.current.kind !== "ready-session") throw new Error("Expected available Session.");
    void result.current.activate({ kind: "questions", enabled: false });
  });
  rerender({
    ...connected,
    target: { ...target, sessionID: "223e4567-e89b-42d3-a456-426614174000" },
  });
  rerender({ ...connected, target, authoritativeRefreshGeneration: generation });
  expect(result.current).toMatchObject({ kind: "loading-session" });
  const latest: ChatSettingsRead = {
    ...initialRead,
    settings: { ...settings, supervisor: { ...settings.supervisor, value: "all" } },
  };
  await act(async () => {
    latestRead.resolve(latest);
    await latestRead.promise;
  });
  await act(async () => {
    oldRefresh.resolve(initialRead);
    oldMutation.resolve(response());
    abandonedRead.reject(new Error("abandoned target read failed"));
    await Promise.all([
      oldRefresh.promise,
      oldMutation.promise,
      abandonedRead.promise.catch(() => undefined),
    ]);
  });
  expect(result.current).toMatchObject({
    kind: "ready-session",
    settings: latest.settings,
    session: initialRead.session,
  });
  expect(getSettings).toHaveBeenCalledTimes(4);
  expect(displayedContext(queryClient)).toEqual(originalContext);
  expect(notice).not.toHaveBeenCalled();
  notice.mockRestore();
});
