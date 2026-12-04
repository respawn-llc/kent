import type { Virtualizer } from "@tanstack/react-virtual";

export function hasUnobservedUpwardScroll(instance: Virtualizer<HTMLDivElement, Element>): boolean {
  const { scrollElement, scrollOffset } = instance;
  if (scrollElement === null || scrollOffset === null) return false;
  const nativeOffset = scrollElement.scrollTop + 1;
  return (
    nativeOffset < scrollOffset && nativeOffset < scrollElement.scrollHeight - scrollElement.clientHeight
  );
}

export function resolveVirtualizedResizePolicy(
  nonAdjustingItemKey: string | undefined,
  endAnchored: boolean,
): Virtualizer<HTMLDivElement, Element>["shouldAdjustScrollPositionOnItemSizeChange"] {
  if (nonAdjustingItemKey === undefined && !endAnchored) return undefined;
  return (item, delta, instance) =>
    nonAdjustingItemKey !== item.key &&
    // First measurements replace estimates, including the estimated row that
    // spans the fold. Later resizes must not drag a reader inside a growing row.
    (!endAnchored ||
      (instance.scrollOffset !== null &&
        !hasUnobservedUpwardScroll(instance) &&
        (instance.itemSizeCache.has(item.key) ? item.end + delta : item.start) <=
          instance.scrollOffset + instance.scrollAdjustments));
}
