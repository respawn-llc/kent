import { useCallback, useLayoutEffect, useRef } from "react";
import type { VirtualItem, Virtualizer } from "@tanstack/react-virtual";
import { restoreVerticalAnchor } from "./virtualizedReadingAnchor";

type ListVirtualizer = Virtualizer<HTMLDivElement, Element>;

export type VirtualizedLeadingAnchor = Readonly<{
  anchorKey: string;
  occurrenceKey: string;
  inRowOffset: number;
}>;

export type VirtualizedAnchorEntry = Readonly<{
  anchorKey: string;
  occurrenceKey: string;
}>;

export function recoverableLeadingAnchor(
  anchor: VirtualizedLeadingAnchor | null,
  appliedPixelOffsetKey: string | null,
  requestKey: string | undefined,
): VirtualizedLeadingAnchor | null {
  return appliedPixelOffsetKey === requestKey ? null : anchor;
}

function findAnchorEntryIndex(
  entries: readonly VirtualizedAnchorEntry[],
  anchor: VirtualizedLeadingAnchor,
  includeOccurrence: boolean,
): number {
  return entries.findIndex(
    (entry) =>
      entry.anchorKey === anchor.anchorKey &&
      (!includeOccurrence || entry.occurrenceKey === anchor.occurrenceKey),
  );
}

export function resolveAnchorEntryIndex(
  entries: readonly VirtualizedAnchorEntry[],
  anchor: VirtualizedLeadingAnchor,
): number {
  const occurrenceIndex = findAnchorEntryIndex(entries, anchor, true);
  return occurrenceIndex >= 0 ? occurrenceIndex : findAnchorEntryIndex(entries, anchor, false);
}
export function useVirtualizedLeadingAnchor<TItem>({
  behavior,
  getItemAnchorKey,
  getItemOccurrenceKey,
  itemStartIndex,
  items,
  orientation,
  pixelOffsetAppliedKeyRef,
  pixelOffsetRequestKey,
  scrollRef,
  virtualItems,
  virtualizer,
}: Readonly<{
  behavior: "preserve-leading-item" | "natural";
  getItemAnchorKey: (item: TItem) => string;
  getItemOccurrenceKey: (item: TItem) => string;
  itemStartIndex: number;
  items: readonly TItem[];
  orientation: "vertical" | "horizontal";
  pixelOffsetAppliedKeyRef: { current: string | null };
  pixelOffsetRequestKey: string | undefined;
  scrollRef: { current: HTMLDivElement | null };
  virtualItems: readonly VirtualItem[];
  virtualizer: ListVirtualizer;
}>): (() => void) | undefined {
  const leadingAnchorRef = useRef<VirtualizedLeadingAnchor | null>(null);
  const previousAnchorEntriesRef = useRef<readonly VirtualizedAnchorEntry[]>([]);
  const captureLeadingAnchor = useCallback(() => {
    const element = scrollRef.current;
    if (element === null || items.length === 0) {
      leadingAnchorRef.current = null;
      return;
    }
    const scrollOffset = orientation === "horizontal" ? element.scrollLeft : element.scrollTop;
    const virtualItem = virtualizer.getVirtualItems().find((item) => {
      if (item.index < itemStartIndex || item.index >= itemStartIndex + items.length) {
        return false;
      }
      if (orientation === "horizontal") {
        return item.start < scrollOffset + element.clientWidth && item.end > scrollOffset;
      }
      return item.start <= scrollOffset && item.end > scrollOffset;
    });
    if (virtualItem !== undefined) {
      const item = items[virtualItem.index - itemStartIndex];
      leadingAnchorRef.current =
        item === undefined
          ? null
          : {
              anchorKey: getItemAnchorKey(item),
              occurrenceKey: getItemOccurrenceKey(item),
              inRowOffset:
                orientation === "horizontal"
                  ? virtualItem.start - scrollOffset
                  : scrollOffset - virtualItem.start,
            };
      return;
    }
    leadingAnchorRef.current = null;
  }, [getItemAnchorKey, getItemOccurrenceKey, itemStartIndex, items, orientation, scrollRef, virtualizer]);

  useLayoutEffect(() => {
    if (behavior !== "preserve-leading-item") {
      leadingAnchorRef.current = null;
      previousAnchorEntriesRef.current = [];
      return;
    }
    const currentEntries = items.map((item) => ({
      anchorKey: getItemAnchorKey(item),
      occurrenceKey: getItemOccurrenceKey(item),
    }));
    const previousEntries = previousAnchorEntriesRef.current;
    const anchor = recoverableLeadingAnchor(
      leadingAnchorRef.current,
      pixelOffsetAppliedKeyRef.current,
      pixelOffsetRequestKey,
    );
    const element = scrollRef.current;
    const canRestoreAnchor =
      previousEntries.length > 0 &&
      anchor !== null &&
      element !== null &&
      resolveAnchorEntryIndex(previousEntries, anchor) >= 0 &&
      resolveAnchorEntryIndex(currentEntries, anchor) >= 0;
    if (canRestoreAnchor) {
      const restore = () => {
        restoreLeadingAnchor({
          anchor,
          currentEntries,
          element,
          itemStartIndex,
          orientation,
          previousEntries,
          virtualizer,
        });
      };
      restore();
      if (orientation === "horizontal") {
        const window = element.ownerDocument.defaultView;
        if (window !== null) {
          const frame = window.requestAnimationFrame(restore);
          previousAnchorEntriesRef.current = currentEntries;
          pixelOffsetAppliedKeyRef.current = null;
          return () => {
            window.cancelAnimationFrame(frame);
          };
        }
      }
    }
    previousAnchorEntriesRef.current = currentEntries;
    pixelOffsetAppliedKeyRef.current = null;
    if (!canRestoreAnchor || orientation !== "horizontal") {
      captureLeadingAnchor();
    }
  }, [
    behavior,
    captureLeadingAnchor,
    getItemAnchorKey,
    getItemOccurrenceKey,
    itemStartIndex,
    items,
    orientation,
    pixelOffsetAppliedKeyRef,
    pixelOffsetRequestKey,
    scrollRef,
    virtualItems,
    virtualizer,
  ]);

  return behavior === "preserve-leading-item" ? captureLeadingAnchor : undefined;
}

function restoreLeadingAnchor({
  anchor,
  currentEntries,
  element,
  itemStartIndex,
  orientation,
  previousEntries,
  virtualizer,
}: Readonly<{
  anchor: VirtualizedLeadingAnchor;
  currentEntries: readonly VirtualizedAnchorEntry[];
  element: HTMLDivElement;
  itemStartIndex: number;
  orientation: "vertical" | "horizontal";
  previousEntries: readonly VirtualizedAnchorEntry[];
  virtualizer: ListVirtualizer;
}>): void {
  const previousIndex = resolveAnchorEntryIndex(previousEntries, anchor);
  const currentIndex = resolveAnchorEntryIndex(currentEntries, anchor);
  if (previousIndex < 0 || currentIndex < 0) {
    return;
  }
  const virtualIndex = itemStartIndex + currentIndex;
  if (orientation === "horizontal") {
    const measuredOffset = resolveAnchorOffset(virtualizer, virtualIndex);
    if (measuredOffset === undefined) {
      return;
    }
    const scrollOffset = measuredOffset - anchor.inRowOffset;
    if (element.scrollLeft === scrollOffset) {
      virtualizer.scrollToOffset(scrollOffset, { behavior: "auto" });
      return;
    }
    element.scrollLeft = scrollOffset;
    virtualizer.scrollToOffset(scrollOffset, { behavior: "auto" });
    return;
  }
  const rowOffset = virtualizer.getOffsetForIndex(virtualIndex, "start")?.[0];
  if (rowOffset !== undefined) {
    restoreVerticalAnchor(virtualizer, element, {
      start: rowOffset,
      top: -anchor.inRowOffset,
      maximum: null,
    });
  }
}

function resolveAnchorOffset(virtualizer: ListVirtualizer, virtualIndex: number): number | undefined {
  return (
    virtualizer.getVirtualItems().find((item) => item.index === virtualIndex)?.start ??
    virtualizer.getOffsetForIndex(virtualIndex, "start")?.[0]
  );
}
