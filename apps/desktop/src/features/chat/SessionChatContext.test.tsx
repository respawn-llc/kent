import { transcriptSource, type ChatTranscriptHandler } from "@/test-support/chat-runtime";
import { expect, it, vi } from "bun:test";
import { useAtomSet } from "@effect/atom-react";
import { act, fireEvent, isInaccessible, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { ChatRuntimeProvider, queryKeys, useChatRuntimeOwner } from "@/app-facade";
import { appI18n } from "@/i18n";
import { openCodeGoQuotaRoute } from "@/test-support/api";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import {
  deferred,
  hydration,
  mainViewRead,
  runtimeHost,
  target,
  transcriptPage,
} from "@/test-support/chat-runtime";
import { SessionChatContext } from "./SessionChatContext";
import { ChatComposerSurface } from "./ChatComposerSurface";
import { SpeechDestinationProvider } from "@/shared/speech-input";
import { ChatComposer } from "./ChatComposer";
import { useChatComposer } from "./useChatComposer";
import { useState } from "react";
import * as Atom from "effect/reactivity/Atom";
import { QueryClient, useQueryClient } from "@tanstack/react-query";
import { createChatComposerViewModel } from "./ChatComposerViewModel";
import type { ChatSettingsTarget, SubscriptionBinding, SubscriptionUsage } from "@/api";
import type { ComposerSubmission } from "./ComposerInputViewModel";

it("shows the three Go percentages and keeps compaction available in Chat Context", async () => {
  const connectionId = "team-go";
  const quota = openCodeGoQuotaRoute(connectionId);
  const services = createTestServices([quota]);
  vi.spyOn(services.api.chat, "getMainView").mockResolvedValue(mainViewRead());
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  vi.spyOn(services.api.chat, "subscribeTranscript").mockReturnValue(
    transcriptSource(() => ({ close: vi.fn() })),
  );
  render(
    <TestAppProviders skipAnimations services={services}>
      <ChatRuntimeProvider api={services.api} target={target} host={runtimeHost()}>
        <SessionChatContext compact={vi.fn()} />
      </ChatRuntimeProvider>
    </TestAppProviders>,
  );
  const meter = await screen.findByRole("button", { name: "10%" });
  await userEvent.setup({ delay: null }).hover(meter);
  expect(
    await screen.findByRole("button", { name: appI18n.t("chatComposer.context.compact") }),
  ).toBeEnabled();
  expect(await screen.findByText(connectionId)).toBeVisible();
  for (const percent of [100, 70, 0]) {
    const formatted = new Intl.NumberFormat(appI18n.language).format(percent);
    const remaining = appI18n.t("subscriptionUsage.remaining", { percent: formatted });
    expect(
      await screen.findByText(
        (text, element) => text === remaining && element !== null && !isInaccessible(element),
      ),
    ).toBeVisible();
  }
});

it("keeps the same popup and Compact control while subscription availability changes", async () => {
  const services = createTestServices([]);
  const queryClient = new QueryClient();
  const connectionID = "subscription-test-connection";
  queryClient.setQueryData<SubscriptionBinding>(queryKeys.subscriptionBinding(target.sessionID), {
    connectionID,
    supported: false,
  });
  vi.spyOn(services.api.chat, "getMainView").mockResolvedValue(mainViewRead());
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  vi.spyOn(services.api.chat, "subscribeTranscript").mockReturnValue(
    transcriptSource(() => ({ close: vi.fn() })),
  );
  const binding = deferred<SubscriptionBinding>();
  const quota = deferred<SubscriptionUsage | null>();
  vi.spyOn(services.api, "getSubscriptionBinding").mockReturnValue(binding.promise);
  const readQuota = vi.spyOn(services.api, "getSubscriptionUsage").mockReturnValue(quota.promise);
  const compact = vi.fn();
  const user = userEvent.setup({ delay: null });
  render(
    <TestAppProviders services={services} queryClient={queryClient}>
      <ChatRuntimeProvider api={services.api} target={target} host={runtimeHost()}>
        <SessionChatContext compact={compact} />
      </ChatRuntimeProvider>
    </TestAppProviders>,
  );
  const trigger = await screen.findByRole("button", { name: "10%" });
  await user.hover(trigger);
  const compactName = appI18n.t("chatComposer.context.compact");
  const compactButton = await screen.findByRole("button", { name: compactName });
  expect(compactButton).toBeEnabled();
  const popup = screen.getByRole("dialog");
  expect(within(popup).queryByTitle(connectionID)).toBeNull();
  await act(async () => {
    binding.resolve({ connectionID, supported: true });
  });
  expect(await within(popup).findByTitle(connectionID)).toBeInTheDocument();
  expect(readQuota).toHaveBeenCalledWith(connectionID);
  await act(async () => {
    quota.resolve(null);
  });
  await waitFor(() => {
    expect(screen.queryByText(appI18n.t("subscriptionUsage.title"))).toBeNull();
  });
  expect(screen.getByRole("dialog")).toBe(popup);
  expect(within(popup).queryByTitle(connectionID)).toBeNull();
  expect(screen.getByRole("button", { name: compactName })).toBe(compactButton);
  await user.click(compactButton);
  expect(compact).toHaveBeenCalledTimes(1);
});

it("presents admitted usage and policy updates from the ordinary observation", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getMainView").mockResolvedValue(mainViewRead());
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  const handlers: ChatTranscriptHandler[] = [];
  vi.spyOn(services.api.chat, "subscribeTranscript").mockImplementation(() =>
    transcriptSource((handler) => {
      handlers.push(handler);
      return { close: vi.fn() };
    }),
  );
  render(
    <TestAppProviders services={services}>
      <ChatRuntimeProvider api={services.api} target={target} host={runtimeHost()}>
        <SessionChatContext compact={vi.fn()} />
      </ChatRuntimeProvider>
    </TestAppProviders>,
  );
  expect(await screen.findByRole("button", { name: "10%" })).toBeInTheDocument();
  const initial = hydration();
  await act(async () =>
    handlers[0]?.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: {
        ...initial,
        ContextUsage: { UsedTokens: 192000, WindowTokens: 186000, CacheHitPercent: null },
      },
    }),
  );
  expect(await screen.findByRole("button", { name: "103%" })).toBeInTheDocument();
  await act(async () =>
    handlers[0]?.onEvent({
      sequence: 2,
      kind: "context_usage",
      payload: { UsedTokens: 93000, WindowTokens: 186000, CacheHitPercent: null },
    }),
  );
  expect(await screen.findByRole("button", { name: "50%" })).toBeInTheDocument();
  await userEvent.setup({ delay: null }).hover(screen.getByRole("button", { name: "50%" }));
  await waitFor(() => {
    expect(
      screen.getByRole("button", {
        name: appI18n.t("chatComposer.context.compact"),
      }),
    ).toBeEnabled();
  });
  await act(async () =>
    handlers[0]?.onEvent({
      sequence: 3,
      kind: "session_status",
      payload: {
        ...initial.SessionStatus,
        CompactionMode: "disabled",
      },
    }),
  );
  await waitFor(() => {
    expect(
      screen.getByRole("button", {
        name: appI18n.t("chatComposer.context.compact"),
      }),
    ).toBeDisabled();
  });
  await act(async () => {
    handlers[0]?.onEvent({ sequence: 4, kind: "session_status", payload: initial.SessionStatus });
    handlers[0]?.onEvent({
      sequence: 5,
      kind: "runtime_read_model_update",
      payload: {
        Version: { Epoch: "epoch-1", Generation: 1, Sequence: 3 },
        Activity: {
          ...initial.RuntimeReadModelUpdate.Activity,
          ActiveStep: { StepID: "compact", ActiveKind: "compaction" },
        },
      },
    });
  });
  expect(
    await screen.findByRole("button", { name: appI18n.t("chatComposer.context.compacting") }),
  ).toBeInTheDocument();
  expect(screen.getByRole("button", { name: appI18n.t("chatComposer.context.compact") })).toBeDisabled();
});

it("retains admitted usage during a later Main View load", async () => {
  const services = createTestServices([]);
  const later = deferred<ReturnType<typeof mainViewRead>>();
  vi.spyOn(services.api.chat, "getMainView")
    .mockResolvedValueOnce(mainViewRead())
    .mockReturnValue(later.promise);
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  vi.spyOn(services.api.chat, "subscribeTranscript").mockReturnValue(
    transcriptSource(() => ({ close: vi.fn() })),
  );
  function Context() {
    const owner = useChatRuntimeOwner();
    const refresh = useAtomSet(owner.forceMainViewRead);
    return (
      <>
        <button
          onClick={() => {
            refresh(undefined);
          }}
        >
          Reload
        </button>
        <SessionChatContext compact={vi.fn()} />
      </>
    );
  }
  render(
    <TestAppProviders services={services}>
      <ChatRuntimeProvider api={services.api} target={target} host={runtimeHost()}>
        <Context />
      </ChatRuntimeProvider>
    </TestAppProviders>,
  );
  expect(await screen.findByRole("button", { name: "10%" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() => {
    expect(services.api.chat.getMainView).toHaveBeenCalledTimes(2);
  });
  expect(screen.getByRole("button", { name: "10%" })).toBeInTheDocument();
  await act(async () => {
    later.resolve(mainViewRead());
  });
});

it("does not mount Session Context before New Chat creation", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  const context = vi.spyOn(services.api.chat, "getContext");
  function Composer() {
    const client = useQueryClient();
    const [model] = useState(() => {
      const opening = {
        kind: "new_chat" as const,
        projectID: target.projectID,
        workspace: { workspaceID: "workspace-1" },
      };
      return createChatComposerViewModel({
        services,
        client,
        t: appI18n.t,
        opening,
        target: Atom.make<ChatSettingsTarget>(opening),
        submission: Atom.make<ComposerSubmission>({ kind: "loading" }),
      });
    });
    const composer = useChatComposer({ model });
    return (
      <ChatComposerSurface composer={composer}>
        <ChatComposer
          availableHeight={null}
          onHeightChange={vi.fn()}
          settings={{ kind: "loading-new-chat", retry: vi.fn() }}
        />
      </ChatComposerSurface>
    );
  }
  render(
    <TestAppProviders services={services}>
      <SpeechDestinationProvider>
        <Composer />
      </SpeechDestinationProvider>
    </TestAppProviders>,
  );
  expect(await screen.findByRole("textbox")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "0%" })).not.toBeInTheDocument();
  expect(context).not.toHaveBeenCalled();
});
