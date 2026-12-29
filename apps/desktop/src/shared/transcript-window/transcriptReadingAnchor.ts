import type { ReactElement } from "react";
import type { VirtualizedInfiniteListBoundaryState, VisibleReadingItem } from "@/ui";
import {
  compareTranscriptLocators,
  type TranscriptReasoningDisplayGroup,
  type TranscriptRenderItem,
} from "@/app-facade";

export type AuxiliaryItem =
  | Readonly<{ kind: "local-message"; key: string; content: ReactElement }>
  | Readonly<{ kind: "status"; key: "thinking-status-tail" }>
  | Readonly<{ kind: "failure"; key: "transcript-failure-tail" }>
  | Readonly<{ kind: "history-gap"; key: string; boundary: VirtualizedInfiniteListBoundaryState }>;
export type ViewItem =
  | Exclude<TranscriptRenderItem, { kind: "reasoning_trace" }>
  | TranscriptReasoningDisplayGroup
  | AuxiliaryItem;

export function presentationKey(item: ViewItem): string {
  const id = item.kind === "user" ? item.value.queueItemIds[0] : undefined;
  return id === undefined ? item.key : `input:${id}`;
}

export function visibleCommittedRows(
  item: ViewItem | TranscriptReasoningDisplayGroup["members"][number],
): Extract<TranscriptRenderItem, { state: "committed" }>["row"][] {
  if (item.kind === "reasoning_group") return item.members.flatMap(visibleCommittedRows);
  return "row" in item ? [item.row] : [];
}

function isMessage(item: ViewItem): boolean {
  return item.kind === "user" || item.kind === "assistant" || item.kind === "local-message";
}

export function captureReadingAnchor(
  visible: readonly VisibleReadingItem<ViewItem>[],
  items: readonly ViewItem[],
) {
  const first = visible[0];
  if (first === undefined) return null;
  const captured = visible.map(({ item, top }) => ({
    key: presentationKey(item),
    memberKeys: item.kind === "reasoning_group" ? item.members.map((member) => member.key) : [],
    message: isMessage(item),
    top,
  }));
  const locator = visible.flatMap(({ item }) => visibleCommittedRows(item))[0]?.locator;
  const follows =
    locator === undefined
      ? liveSuccessors(items, first.item)
      : (item: ViewItem) => !("row" in item) || compareTranscriptLocators(item.row.locator, locator) >= 0;
  return (current: readonly ViewItem[], hasNewer: boolean) =>
    resolveReadingAnchor(captured, follows, current, hasNewer);
}

function liveSuccessors(items: readonly ViewItem[], first: ViewItem) {
  // A live row has no committed locator. Keep the keys of later messages in the
  // pre-filter order so an earlier live answer cannot displace the next one.
  const keys = new Set(
    items
      .slice(items.indexOf(first) + 1)
      .filter(isMessage)
      .map(presentationKey),
  );
  return (item: ViewItem) => keys.has(presentationKey(item));
}

function resolveReadingAnchor(
  captured: readonly Readonly<{
    key: string;
    memberKeys: readonly string[];
    message: boolean;
    top: number;
  }>[],
  follows: (item: ViewItem) => boolean,
  current: readonly ViewItem[],
  hasNewer: boolean,
) {
  const keys = new Map(current.map((item) => [presentationKey(item), item] as const));
  const survivors = captured.flatMap(({ key, top, message, memberKeys }) => {
    if (keys.has(key)) return [{ key, top, message }];
    if (memberKeys.length === 0) return [];
    const group = current.find(
      (candidate) =>
        candidate.kind === "reasoning_group" &&
        candidate.members.some((member) => memberKeys.includes(member.key)),
    );
    return group === undefined ? [] : [{ key: presentationKey(group), top, message: false }];
  });
  const survivor = survivors.find((candidate) => candidate.message) ?? survivors[0];
  if (survivor !== undefined) return survivor;
  let predecessor: ViewItem | undefined;
  for (const item of current) {
    if (!isMessage(item)) continue;
    if (follows(item)) {
      return { key: presentationKey(item), top: 0 };
    }
    predecessor = item;
  }
  // A later message on a page still to be read takes precedence over this row.
  return predecessor === undefined
    ? null
    : { key: presentationKey(predecessor), top: 0, provisional: hasNewer };
}
