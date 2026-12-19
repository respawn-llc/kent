import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import type { VirtualizedEndAnchoring } from "./virtualizedEndAnchoring";

const verticalScrollKeys = new Map([
  ["ArrowUp", -1],
  ["PageUp", -1],
  ["Home", -1],
  ["ArrowDown", 1],
  ["PageDown", 1],
  ["End", 1],
]);

function keyboardScrollDelta(event: KeyboardEvent<HTMLDivElement>): number {
  if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return 0;
  const { key, target } = event;
  if (!(target instanceof Element) || target.closest("input, textarea, select, [contenteditable]")) return 0;
  if (key !== " ") return verticalScrollKeys.get(key) ?? 0;
  if (target.closest("button, [role=button], summary")) return 0;
  return event.shiftKey ? -1 : 1;
}

type PagingSelection = Readonly<{ revision: object; following: boolean }>;
type ScrollRequest = VirtualizedEndAnchoring["scrollRequest"] | undefined;

function usePagingIntent(selection: PagingSelection | undefined, request: ScrollRequest) {
  const revision = selection?.revision;
  const jump = request?.kind === "jump" ? request : undefined;
  const [intent, setIntent] = useState<{
    direction: "older" | "newer";
    revision: object | undefined;
    jump: object | undefined;
  }>({ direction: "older", revision, jump });
  // Jump replaces the reading window. A selection change at the tail can
  // also expose the older edge as the content shrinks.
  const windowChanged = jump !== undefined && intent.jump !== jump;
  const direction =
    windowChanged || (intent.revision !== revision && selection?.following === true)
      ? "older"
      : intent.direction;
  if (intent.revision !== revision || intent.jump !== jump) setIntent({ direction, revision, jump });
  return {
    direction,
    setDirection: (next: typeof direction) => {
      if (next !== direction) setIntent({ direction: next, revision, jump });
    },
  };
}

export function useHistoryPagingDirection({
  enabled,
  hasOlder,
  hasNewer,
  scrollRequest,
  onKeyboardScroll,
  selection,
}: Readonly<{
  enabled: boolean;
  hasOlder: boolean;
  hasNewer: boolean;
  scrollRequest: ScrollRequest;
  onKeyboardScroll: () => void;
  selection: PagingSelection | undefined;
}>) {
  const { direction, setDirection } = usePagingIntent(selection, scrollRequest);
  const touchY = useRef<number | null>(null);
  const move = (delta: number) => {
    if (enabled && delta !== 0) setDirection(delta < 0 ? "older" : "newer");
  };
  return {
    older: hasOlder && (!enabled || direction === "older"),
    newer: hasNewer && (!enabled || direction === "newer"),
    wheel: move,
    keyDown: enabled
      ? (event: KeyboardEvent<HTMLDivElement>) => {
          const delta = keyboardScrollDelta(event);
          if (delta !== 0) onKeyboardScroll();
          move(delta);
        }
      : undefined,
    touchStart: (y: number | undefined) => {
      touchY.current = y ?? null;
    },
    touchMove: (y: number | undefined) => {
      if (y === undefined || touchY.current === null) return;
      move(touchY.current - y);
      touchY.current = y;
    },
  };
}

export type LoadMoreDecision = Readonly<{
  shouldLoad: boolean;
  lastLoadMoreKey: string | null;
}>;

// resolveLoadMore decides whether to request the next page. loadMoreKey only
// advances when a fetch succeeds, so a fetch that settles without advancing it
// (failed or canceled) releases the suppression — otherwise the same key would
// stay permanently blocked and scrolling could never retry the failed page.
export function resolveLoadMore({
  atBottom,
  hasNextPage,
  isFetchingNextPage,
  lastLoadMoreKey,
  loadMoreKey,
  orientation,
  wasFetchingNextPage,
}: Readonly<{
  atBottom: boolean;
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  lastLoadMoreKey: string | null;
  loadMoreKey: string;
  orientation: "vertical" | "horizontal";
  wasFetchingNextPage: boolean;
}>): LoadMoreDecision {
  if (orientation === "horizontal" && !atBottom && lastLoadMoreKey !== null) {
    return { shouldLoad: false, lastLoadMoreKey: null };
  }
  if (
    orientation === "vertical" &&
    wasFetchingNextPage &&
    !isFetchingNextPage &&
    lastLoadMoreKey === loadMoreKey
  ) {
    return { shouldLoad: false, lastLoadMoreKey: null };
  }
  if (atBottom && hasNextPage && !isFetchingNextPage && lastLoadMoreKey !== loadMoreKey) {
    return { shouldLoad: true, lastLoadMoreKey: loadMoreKey };
  }
  return { shouldLoad: false, lastLoadMoreKey };
}

export function resolvePreviousLoadEdge<TItem>({
  exactEdge,
  getItemKey,
  itemStartIndex,
  items,
  previousLoadItemKey,
  visibleIndexes,
}: Readonly<{
  exactEdge?: boolean | undefined;
  getItemKey: (item: TItem) => string;
  itemStartIndex: number;
  items: readonly TItem[];
  previousLoadItemKey: string | undefined;
  visibleIndexes: readonly number[];
}>): boolean {
  if (exactEdge !== undefined) return exactEdge;
  const firstVisibleIndex = visibleIndexes[0];
  if (previousLoadItemKey === undefined) {
    return firstVisibleIndex !== undefined && firstVisibleIndex <= itemStartIndex;
  }
  return visibleIndexes.some((virtualIndex) => {
    const item =
      virtualIndex >= itemStartIndex && virtualIndex < itemStartIndex + items.length
        ? items[virtualIndex - itemStartIndex]
        : undefined;
    return item !== undefined && getItemKey(item) === previousLoadItemKey;
  });
}

export function resolveNextLoadEdge(
  itemStartIndex: number,
  itemCount: number,
  visibleIndexes: readonly number[],
  exactEdge?: boolean,
): boolean {
  if (exactEdge !== undefined) return exactEdge;
  const lastVisibleIndex = visibleIndexes.at(-1);
  const lastDataIndex = itemStartIndex + itemCount - 1;
  return lastVisibleIndex !== undefined && lastVisibleIndex >= lastDataIndex;
}

export function useVirtualizedLoadMore({
  atEdge,
  hasNextPage,
  isFetchingNextPage,
  lastLoadMoreKeyRef,
  loadMoreKey,
  onLoadMore,
  orientation,
  wasFetchingNextPageRef,
}: Readonly<{
  atEdge: boolean;
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  lastLoadMoreKeyRef: { current: string | null };
  loadMoreKey: string;
  onLoadMore: (() => void) | undefined;
  orientation: "vertical" | "horizontal";
  wasFetchingNextPageRef: { current: boolean };
}>): void {
  useEffect(() => {
    if (onLoadMore === undefined) {
      return;
    }
    const decision = resolveLoadMore({
      atBottom: atEdge,
      hasNextPage,
      isFetchingNextPage,
      lastLoadMoreKey: lastLoadMoreKeyRef.current,
      loadMoreKey,
      orientation,
      wasFetchingNextPage: wasFetchingNextPageRef.current,
    });
    wasFetchingNextPageRef.current = isFetchingNextPage;
    lastLoadMoreKeyRef.current = decision.lastLoadMoreKey;
    if (decision.shouldLoad) {
      onLoadMore();
    }
  }, [
    atEdge,
    hasNextPage,
    isFetchingNextPage,
    lastLoadMoreKeyRef,
    loadMoreKey,
    onLoadMore,
    orientation,
    wasFetchingNextPageRef,
  ]);
}
