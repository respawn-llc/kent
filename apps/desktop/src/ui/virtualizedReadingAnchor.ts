import { useLayoutEffect, useRef, useState } from "react";
import type { Virtualizer } from "@tanstack/react-virtual";
import type { VirtualizedEndAnchoring } from "./virtualizedEndAnchoring";

type ListVirtualizer = Virtualizer<HTMLDivElement, Element>;

export type VisibleReadingItem<T> = Readonly<{ item: T; top: number }>;
export type ReadingAnchor = Readonly<{ key: string; top: number; provisional?: boolean }>;
type ReadingAnchorResolver<T> = (current: readonly T[], hasNewer: boolean) => ReadingAnchor | null;
type ReadingOrigin<T> = Readonly<{
  resolve: ReadingAnchorResolver<T>;
  anchor: ReadingAnchor | null;
}>;
export type ReadingAnchorSelection<T> = Readonly<{
  revision: object;
  following: boolean;
  hasNewer: boolean;
  deferAnchor: boolean;
  isReadable: (item: T) => boolean;
  capture: (
    visible: readonly VisibleReadingItem<T>[],
    items: readonly T[],
  ) => ReadingAnchorResolver<T> | null;
  onScrollIntent: () => void;
}>;

function resolveReadingOrigin<T>(
  origin: ReadingOrigin<T> | null,
  items: readonly T[],
  hasNewer: boolean,
  getItemKey: (item: T) => string,
): ReadingOrigin<T> | null {
  if (origin === null) return null;
  const { anchor: pinned, resolve } = origin;
  if (pinned !== null && !pinned.provisional && items.some((item) => getItemKey(item) === pinned.key)) {
    return origin;
  }
  const anchor = resolve(items, hasNewer);
  return sameAnchor(pinned, anchor) ? origin : { resolve, anchor };
}

function sameAnchor(left: ReadingAnchor | null, right: ReadingAnchor | null) {
  return left?.key === right?.key && left?.top === right?.top && left?.provisional === right?.provisional;
}

export function useReadingAnchor<T>(
  selection: ReadingAnchorSelection<T> | undefined,
  items: readonly T[],
  request: VirtualizedEndAnchoring["scrollRequest"] | undefined,
  getItemKey: (item: T) => string,
) {
  const visible = useRef<ReadingAnchorResolver<T> | null>(null);
  const [origin, setOrigin] = useState<ReadingOrigin<T> | null>(null);
  const revision = selection?.revision;
  const hasNewer = selection?.hasNewer === true;
  const committed = useRef({ revision, request });
  const following = selection?.following === true;
  const readable = selection === undefined ? items : items.filter(selection.isReadable);
  const emptyProjection = selection !== undefined && readable.length === 0;
  const defer = selection?.deferAnchor === true;
  const resolvedOrigin = following
    ? null
    : defer
      ? origin
      : resolveReadingOrigin(origin, readable, hasNewer, getItemKey);
  const anchor = resolvedOrigin?.anchor ?? null;

  const initialAnchor = (resolve: ReadingAnchorResolver<T>) => (defer ? null : resolve(readable, hasNewer));
  const update = () => {
    const previous = committed.current;
    committed.current = { revision, request };
    const jumped = request !== previous.request && request?.kind === "jump";
    if (jumped) visible.current = null;
    if (following || jumped) {
      if (origin === null) return false;
      setOrigin(null);
      return true;
    }
    if (previous.revision !== revision) {
      // Measure against the preceding committed layout. A second layout pass
      // pins the resolved row before it can be scrolled into the visible range.
      const resolve = visible.current ?? origin?.resolve;
      // An unloaded interior page can contain a closer match than either neighbor.
      setOrigin(resolve === undefined ? null : { resolve, anchor: initialAnchor(resolve) });
      return true;
    }
    // A history read can replace a provisional row. Once the search is complete,
    // a live append must not move the reader to a different message.
    if (resolvedOrigin !== origin) setOrigin(resolvedOrigin);
    return false;
  };
  return {
    anchor,
    top: anchor?.top,
    enabled: selection !== undefined,
    emptyProjection,
    update,
    capture: (next: readonly VisibleReadingItem<T>[]) => {
      if (selection === undefined) return;
      const rows = next.filter(({ item }) => selection.isReadable(item));
      if (rows.length > 0) visible.current = selection.capture(rows, readable);
    },
    cancel: () => {
      if (emptyProjection) visible.current = null;
      setOrigin(null);
      selection?.onScrollIntent();
    },
  };
}

export function readingAnchorIndex<T>(
  anchor: ReadingAnchor | null,
  items: readonly T[],
  itemStartIndex: number,
  getItemKey: (item: T) => string,
): number | null {
  if (anchor === null) return null;
  const index = items.findIndex((item) => getItemKey(item) === anchor.key);
  return index < 0 ? null : itemStartIndex + index;
}

export function useRestoreReadingAnchor<T>({
  anchorIndex,
  anchorTop,
  capture,
  update,
  enabled,
  itemStartIndex,
  items,
  scrollElement,
  virtualizer,
}: Readonly<{
  anchorIndex: number | null;
  anchorTop: number | undefined;
  capture: (visible: readonly VisibleReadingItem<T>[]) => void;
  update: () => boolean;
  enabled: boolean;
  itemStartIndex: number;
  items: readonly T[];
  scrollElement: Readonly<{ current: HTMLDivElement | null }>;
  virtualizer: ListVirtualizer;
}>) {
  const captureViewport = () => {
    const element = scrollElement.current;
    if (element === null || !enabled) return;
    const start = element.scrollTop;
    const end = start + element.clientHeight;
    capture(
      virtualizer.getVirtualItems().flatMap((measurement) => {
        const item = items[measurement.index - itemStartIndex];
        return item !== undefined && measurement.start < end && measurement.end > start
          ? [{ item, top: measurement.start - start }]
          : [];
      }),
    );
  };
  useLayoutEffect(() => {
    if (update()) return;
    const element = scrollElement.current;
    if (element !== null && anchorIndex !== null && anchorTop !== undefined) {
      const start = virtualizer.getVirtualItems().find((item) => item.index === anchorIndex)?.start;
      if (start !== undefined) {
        const maximum = Math.max(0, element.scrollHeight - element.clientHeight);
        restoreVerticalAnchor(virtualizer, element, { start, top: anchorTop, maximum });
      }
    }
    captureViewport();
  });
  return captureViewport;
}

export function restoreVerticalAnchor(
  virtualizer: ListVirtualizer,
  element: HTMLDivElement,
  row: Readonly<{ start: number; top: number; maximum: number | null }>,
) {
  const offset = row.start - row.top;
  const target = row.maximum === null ? offset : Math.min(row.maximum, Math.max(0, offset));
  if (row.maximum !== null && element.scrollTop === target) return;
  element.scrollTop = target;
  virtualizer.scrollToOffset(target, { behavior: "auto" });
}
