import { expect, vi } from "bun:test";
import { act, screen, waitFor } from "@testing-library/react";
import type { ChatTranscriptPage } from "@/api";
import type { transcriptDetails } from "@/app-facade";
import { appI18n } from "@/i18n";
import { deferred, transcriptPage } from "@/test-support/chat-runtime";
import {
  closeOptions,
  measureOffsets,
  menuTrigger,
  mountedChat,
  rowTop,
  scroll,
  settleLayout,
  type Chat,
  type User,
} from "./conversation";

export type PageRead = NonNullable<Parameters<Chat["services"]["api"]["chat"]["getTranscriptPage"]>[1]>;
export const rowHeight = 40;

export function transcriptRowHeight(element: HTMLElement, height = rowHeight) {
  return element.getAttribute("role") === "listitem" ? height : undefined;
}

export function boundedPage(
  older: number | null,
  newer: number | null,
  entries: ChatTranscriptPage["entries"],
): ChatTranscriptPage {
  return { ...transcriptPage(older), newerCursor: newer, hasMoreBelow: newer !== null, entries };
}

export async function setHistoryDetail(
  user: User,
  detail: (typeof transcriptDetails)[number],
  checked = true,
) {
  await user.click(menuTrigger());
  const option = await screen.findByRole("menuitemcheckbox", {
    name: appI18n.t(`chat.history.${detail}`),
    checked: !checked,
  });
  await user.click(option);
  await closeOptions(user);
}

export function mountPagedHistory(tail: ChatTranscriptPage, height: number, itemHeight = rowHeight) {
  const measureObservedHeight = (element: HTMLElement) =>
    element.firstElementChild?.hasAttribute("data-virtual-boundary")
      ? 48
      : transcriptRowHeight(element, itemHeight);
  measureOffsets(measureObservedHeight);
  const requests: (PageRead | null)[] = [];
  const pending: ReturnType<typeof deferred<ChatTranscriptPage>>[] = [];
  const mounting = mountedChat(
    tail.entries,
    (services) => {
      vi.spyOn(services.api.chat, "getTranscriptPage").mockImplementation(async (_, read) => {
        requests.push(read ?? null);
        if (requests.length === 1 && read === undefined) return tail;
        const request = deferred<ChatTranscriptPage>();
        pending.push(request);
        return request.promise;
      });
    },
    { olderCursor: tail.olderCursor, height, measureObservedHeight },
  );
  let observed = 1; // mountedChat.hydrate waits for the opening request.
  async function take(read: PageRead | null) {
    await waitFor(() => {
      expect(requests.slice(observed)).toEqual([read]);
    });
    observed++;
    expect(pending).toHaveLength(1);
    const request = pending.shift();
    if (request === undefined) throw new Error("Missing admitted page read.");
    return request;
  }
  async function deliverPage(read: PageRead | null, page: ChatTranscriptPage) {
    const request = await take(read);
    await act(async () => {
      request.resolve(page);
    });
    await settleLayout();
  }
  async function stable() {
    await settleLayout();
    expect(requests[0]).toBeNull();
    expect(requests.slice(observed)).toEqual([]);
    expect(pending).toHaveLength(0);
  }
  return { ...mounting, requests, take, deliverPage, stable };
}

export async function olderEdge(list: HTMLElement) {
  scroll(list, 0, "older");
  await settleLayout();
}

export async function newerEdge(list: HTMLElement) {
  scroll(list, Math.max(0, list.scrollHeight - list.clientHeight), "newer");
  await settleLayout();
}

export function expectOnScreen(list: HTMLElement, marker: string | HTMLElement) {
  const top = rowTop(list, marker);
  expect(top).toBeGreaterThanOrEqual(0);
  expect(top).toBeLessThan(list.clientHeight);
}
