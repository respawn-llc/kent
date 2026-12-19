import {
  defaultRangeExtractor,
  type Range,
  type Virtualizer,
  type VirtualItem,
} from "@tanstack/react-virtual";
import { useEffect, useMemo } from "react";

export function usePinnedIndexes<T>({
  anchorIndex,
  getItemKey,
  items,
  itemStartIndex,
  pinnedItemKeys,
  stickyItemKeys,
}: Readonly<{
  anchorIndex: number | null;
  getItemKey: (item: T) => string;
  items: readonly T[];
  itemStartIndex: number;
  pinnedItemKeys: ReadonlySet<string> | undefined;
  stickyItemKeys: ReadonlySet<string> | undefined;
}>): ReadonlySet<number> {
  return useMemo(() => {
    const indexes = new Set<number>();
    if (anchorIndex !== null) indexes.add(anchorIndex);
    if (pinnedItemKeys?.size || stickyItemKeys?.size) {
      items.forEach((item, index) => {
        const key = getItemKey(item);
        if (pinnedItemKeys?.has(key) || stickyItemKeys?.has(key)) indexes.add(itemStartIndex + index);
      });
    }
    return indexes;
  }, [anchorIndex, getItemKey, items, itemStartIndex, pinnedItemKeys, stickyItemKeys]);
}

export type ViewportEdges = Readonly<{ older: boolean; newer: boolean }>;

function measureViewportEdges(virtualizer: Virtualizer<HTMLDivElement, Element>): ViewportEdges {
  const { scrollRect, scrollOffset: offset } = virtualizer;
  const extent = virtualizer.options.horizontal ? scrollRect?.width : scrollRect?.height;
  if (extent === undefined) return { older: false, newer: false };
  const total = virtualizer.getTotalSize();
  if (total <= extent) return { older: true, newer: true };
  if (offset === null) return { older: false, newer: false };
  return { older: offset <= 1, newer: total - extent - offset <= 1 };
}

export function useViewportItems<TItem>(
  onViewportItems: ((items: readonly TItem[], edges: ViewportEdges) => void) | undefined,
  items: readonly TItem[],
  first: number,
  virtualizer: Virtualizer<HTMLDivElement, Element>,
) {
  const { range } = virtualizer;
  const start = range?.startIndex;
  const end = range?.endIndex;
  const { older, newer } = measureViewportEdges(virtualizer);
  const visible = start !== undefined && end !== undefined && end >= first;
  const observed = virtualizer.scrollRect !== null;
  useEffect(() => {
    if (onViewportItems === undefined || !observed) return;
    onViewportItems(visible ? items.slice(Math.max(0, start - first), end - first + 1) : [], {
      older,
      newer,
    });
  }, [onViewportItems, items, first, start, end, older, newer, observed, visible]);
  return {
    older: onViewportItems === undefined ? undefined : observed && older,
    newer: onViewportItems === undefined ? undefined : observed && newer,
  };
}

export type VirtualizedFlowBlock = Readonly<{
  first: VirtualItem;
  last: VirtualItem;
}>;

export function resolveVirtualizedFlowBlock(
  items: readonly VirtualItem[],
  range: Pick<Range, "startIndex"> | null,
  enabled: boolean,
): VirtualizedFlowBlock | undefined {
  if (!enabled || range === null) return undefined;
  const center = items.findIndex((item) => item.index === range.startIndex);
  let first = items[center];
  if (first === undefined) return undefined;
  let last = first;
  for (let index = center - 1; index >= 0; index--) {
    const previous = items[index];
    if (previous === undefined || previous.index + 1 !== first.index) break;
    first = previous;
  }
  for (let index = center + 1; index < items.length; index++) {
    const next = items[index];
    if (last.index + 1 !== next?.index) break;
    last = next;
  }
  return { first, last };
}

export function virtualizedVisibleIndexes(
  virtualizer: Virtualizer<HTMLDivElement, Element>,
): readonly number[] {
  const range = virtualizer.range;
  return range === null
    ? []
    : defaultRangeExtractor({
        ...range,
        count: virtualizer.options.count,
        overscan: virtualizer.options.overscan,
      });
}

export function pinnedVirtualRangeExtractor(range: Range, pinnedIndexes: ReadonlySet<number>): number[] {
  const indexes = new Set(defaultRangeExtractor(range));
  for (const index of pinnedIndexes) {
    if (index >= 0 && index < range.count) {
      indexes.add(index);
    }
  }
  return [...indexes].sort((left, right) => left - right);
}
