import { afterEach, beforeEach, expect, it, vi } from "bun:test";
import { act, renderHook, waitFor } from "@testing-library/react";
import { useAtomSet } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import * as Atom from "effect/reactivity/Atom";
import { useState } from "react";
import { createTestServices } from "@/test-support/app-services";
import { composerWrapper } from "@/test-support/composer";
import { appI18n } from "@/i18n";
import { useChatComposer, target } from "./chatComposerTestFixture";
import { createComposerPendingViewModel } from "./ComposerPendingViewModel";
import { useComposerPendingWork } from "./useComposerPendingWork";
import { installChatStorageFixture } from "./chatStorageFixture";
import { createNameCommand } from "./nameCommand";
import { deferred } from "@/test-support/chat-runtime";
import {
  ChatOperationError,
  pendingWorkItemIDFromProto,
  RpcError,
  type ChatSettingsTarget,
  type PendingWorkItem,
  type PendingWorkRestoration,
} from "@/api";
import * as ui from "@/ui";

let restoreStorage: (() => void) | undefined;
beforeEach(() => {
  restoreStorage = installChatStorageFixture();
});
afterEach(() => {
  restoreStorage?.();
  restoreStorage = undefined;
});

it("keeps repeated compactions distinct and restores only the discarded canonical command", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "draft", protectedInput: null });
  const first = pendingWorkItemIDFromProto("79f762c8-0998-402a-bc80-6b42f3e241ed");
  const second = pendingWorkItemIDFromProto("99f762c8-0998-402a-bc80-6b42f3e241ed");
  const items = [first, second].map((id) => ({
    id,
    kind: "manual_compaction" as const,
    state: "pending" as const,
    lane: "steer" as const,
    canonicalInput: "/compact",
    manualCompaction: { guidance: null },
  }));
  const read = vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValue({ items });
  vi.spyOn(services.api.chat, "stop").mockResolvedValue("stopped");
  const remove = vi.spyOn(services.api.chat, "removePendingWork").mockImplementation(async () => {
    read.mockResolvedValue({ items: items.slice(1) });
    return { kind: "manual_compaction", canonicalInput: "/compact" };
  });
  const { result } = renderHook(() => useChatComposer({ ...target }), {
    wrapper: composerWrapper(services),
  });
  await waitFor(() => {
    expect(result.current.pending.query.data?.items).toHaveLength(2);
  });
  await act(async () => {
    result.current.pending.stop();
  });
  expect(result.current.pending.query.data?.items).toEqual(items);
  expect(result.current.text).toBe("draft");
  await act(async () => {
    result.current.pending.discard(first);
  });
  await waitFor(() => {
    expect(result.current.pending.query.data?.items).toEqual(items.slice(1));
  });
  expect(remove).toHaveBeenCalledWith(target, first);
  expect(result.current.text).toBe("draft\n/compact");
});

it.each(["refresh succeeds", "refresh fails", "discard fails"] as const)(
  "keeps the draft and sends one Discard request when %s",
  async (outcome) => {
    const services = createTestServices([]);
    vi.spyOn(services.api.chat, "getPromptHistory").mockResolvedValue([]);
    vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({
      input: "unsent",
      protectedInput: "protected",
    });
    vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
    const id = pendingWorkItemIDFromProto(crypto.randomUUID());
    const initial = {
      items: [
        {
          id,
          kind: "manual_compaction" as const,
          state: "pending" as const,
          lane: "steer" as const,
          canonicalInput: "/compact",
          manualCompaction: { guidance: null },
        },
      ],
    };
    const read = vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValueOnce(initial);
    const readError = new Error("Pending Work read unavailable");
    if (outcome === "refresh fails") read.mockRejectedValueOnce(readError);
    read.mockResolvedValue({ items: [] });
    const detail =
      outcome === "discard fails"
        ? { kind: "runtime_unavailable" as const, sessionID: target.sessionID }
        : { kind: "pending_work_not_pending" as const };
    const remove = vi.spyOn(services.api.chat, "removePendingWork").mockRejectedValue(
      new ChatOperationError(
        new RpcError({
          code: detail.kind,
          method: "kent.api.runtime.turn_service.remove_pending_work",
          message: detail.kind,
        }),
        detail,
      ),
    );
    const notice = vi.spyOn(ui, "showStatusToast").mockImplementation(() => undefined);
    try {
      const { result } = renderHook(() => useChatComposer(target), { wrapper: composerWrapper(services) });
      await waitFor(() => {
        expect(result.current.pending.query.data?.items).toHaveLength(1);
        expect(result.current.text).toBe("unsent");
      });
      act(() => {
        result.current.pending.discard(id);
      });
      if (outcome === "discard fails") {
        await waitFor(() => {
          expect(notice).toHaveBeenCalledWith(expect.objectContaining({ tone: "danger" }));
        });
        expect(read).toHaveBeenCalledTimes(1);
        expect(result.current.pending.query.data).toEqual(initial);
      } else {
        if (outcome === "refresh fails") {
          await waitFor(() => {
            expect(result.current.pending.query.error).toBe(readError);
          });
          expect(read).toHaveBeenCalledTimes(2);
          act(() => {
            result.current.pending.refresh();
          });
        }
        await waitFor(() => {
          expect(result.current.pending.query.data?.items).toEqual([]);
        });
        expect(read).toHaveBeenCalledTimes(outcome === "refresh fails" ? 3 : 2);
        expect(notice.mock.calls).toEqual([]);
      }
      expect(read).toHaveBeenLastCalledWith(target);
      expect(remove).toHaveBeenCalledTimes(1);
      expect(remove).toHaveBeenCalledWith(target, id);
      expect(result.current.draftPair).toEqual({ text: "unsent", protectedInput: "protected" });
    } finally {
      notice.mockRestore();
    }
  },
);

it("refreshes the Session that received Discard after the selection changes", async () => {
  const services = createTestServices([]);
  const selection = Atom.make<ChatSettingsTarget>(target);
  const other = { ...target, sessionID: "session-2" };
  const item: PendingWorkItem = {
    id: pendingWorkItemIDFromProto(crypto.randomUUID()),
    kind: "manual_compaction",
    state: "pending",
    lane: "steer",
    canonicalInput: "/compact",
    manualCompaction: { guidance: null },
  };
  let originalItems = [item];
  const otherItem = { ...item, id: pendingWorkItemIDFromProto(crypto.randomUUID()) };
  const read = vi.spyOn(services.api.chat, "listPendingWork").mockImplementation(async (session) => ({
    items: session.sessionID === target.sessionID ? originalItems : [otherItem],
  }));
  const response = deferred<PendingWorkRestoration>();
  const remove = vi.spyOn(services.api.chat, "removePendingWork").mockReturnValue(response.promise);
  const restore = vi.fn();
  const { result } = renderHook(
    () => {
      const client = useQueryClient();
      const [model] = useState(() =>
        createComposerPendingViewModel({
          services,
          client,
          target: selection,
          t: appI18n.t,
          interactionRestricted: Atom.make(false),
        }),
      );
      return { pending: useComposerPendingWork(model, restore), select: useAtomSet(selection) };
    },
    { wrapper: composerWrapper(services) },
  );
  await waitFor(() => {
    expect(result.current.pending.items).toEqual([item]);
  });
  act(() => {
    result.current.pending.discard(item.id);
  });
  await waitFor(() => {
    expect(remove).toHaveBeenCalledWith(target, item.id);
  });
  act(() => {
    result.current.select(other);
  });
  await waitFor(() => {
    expect(result.current.pending.items).toEqual([otherItem]);
  });
  read.mockClear();
  originalItems = [];
  await act(async () => {
    const code = "pending_work_not_pending";
    response.reject(
      new ChatOperationError(
        new RpcError({ code, method: "kent.api.runtime.turn_service.remove_pending_work", message: code }),
        { kind: code },
      ),
    );
  });
  await waitFor(() => {
    expect(read).toHaveBeenCalledWith(target);
  });
  expect(read).not.toHaveBeenCalledWith(other);
  expect(result.current.pending.items).toEqual([otherItem]);
  expect(remove).toHaveBeenCalledTimes(1);
  expect(restore).not.toHaveBeenCalled();
});

it("restores a failed name command after new typing without model delivery", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({
    input: "/name Retry me",
    protectedInput: null,
  });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  const response = deferred<undefined>();
  const setName = vi.spyOn(services.api.chat, "setSessionName").mockReturnValue(response.promise);
  const steer = vi.spyOn(services.api.chat, "steer");
  const command = createNameCommand({
    api: services.api.chat,
    description: null,
    setTemporaryName: vi.fn(),
  });
  const { result } = renderHook(
    () => useChatComposer({ ...target, submission: { kind: "ready" }, commands: [command] }),
    { wrapper: composerWrapper(services) },
  );
  await waitFor(() => {
    expect(result.current.draft.kind).toBe("ready");
  });
  await act(async () => {
    result.current.submit("send");
  });
  await waitFor(() => {
    expect(setName).toHaveBeenCalledTimes(1);
  });
  expect(result.current.text).toBe("");
  act(() => {
    result.current.edit("new text");
  });
  await act(async () => {
    response.reject(
      new ChatOperationError(
        new RpcError({
          code: "internal_failure",
          method: "kent.api.runtime.settings_service.set_session_name",
          message: "kent.api.runtime.settings_service.set_session_name failed with code internal_failure.",
        }),
        { kind: "internal_failure", operation: null, cause: null },
      ),
    );
  });
  await waitFor(() => {
    expect(result.current.text).toBe("new text\n/name Retry me");
  });
  expect(steer).not.toHaveBeenCalled();
  expect(setName).toHaveBeenCalledTimes(1);
});

it("restores exact text in either direction and does not add separators for empty input", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  const { result } = renderHook(() => useChatComposer({ ...target }), {
    wrapper: composerWrapper(services),
  });
  await waitFor(() => {
    expect(result.current.draft.kind).toBe("ready");
  });
  act(() => {
    result.current.restore(" \nfirst ", "append");
  });
  expect(result.current.text).toBe(" \nfirst ");
  act(() => {
    result.current.restore("", "prepend");
  });
  expect(result.current.text).toBe(" \nfirst ");
  act(() => {
    result.current.restore("last\n ", "append");
  });
  expect(result.current.text).toBe(" \nfirst \nlast\n ");
  act(() => {
    result.current.restore("before", "prepend");
  });
  expect(result.current.text).toBe("before\n \nfirst \nlast\n ");
});

it("places a late saved draft before typing without losing exact whitespace", async () => {
  const services = createTestServices([]);
  let deliver!: (text: string) => void;
  vi.spyOn(services.api.chat, "getDraft").mockReturnValue(
    new Promise<Awaited<ReturnType<typeof services.api.chat.getDraft>>>((resolve) => {
      deliver = (input) => {
        resolve({ input, protectedInput: null });
      };
    }),
  );
  const save = vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  const { result } = renderHook(() => useChatComposer({ ...target }), {
    wrapper: composerWrapper(services),
  });
  act(() => {
    result.current.edit(" new\ntext ");
  });
  expect(result.current.draft.kind).toBe("loading");
  expect(save).not.toHaveBeenCalled();
  await act(async () => {
    deliver(" saved\n ");
  });
  await waitFor(() => {
    expect(result.current.text).toBe(" saved\n \n new\ntext ");
  });
  expect(result.current.draft.kind).toBe("ready");
});
