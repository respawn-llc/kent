import type { Virtualizer } from "@tanstack/react-virtual";

export function resolveVirtualizedResizePolicy(
  fixedOffset: boolean,
  endAnchored: boolean,
): Virtualizer<HTMLDivElement, Element>["shouldAdjustScrollPositionOnItemSizeChange"] {
  if (fixedOffset) return () => false;
  if (!endAnchored) return undefined;
  return (item, delta, instance) =>
    // First measurements replace estimates, including the estimated row that
    // spans the fold. Later resizes must not drag a reader inside a growing row.
    instance.scrollOffset !== null &&
    !instance.hasUnobservedScrollAwayFromEnd() &&
    (instance.itemSizeCache.has(item.key) ? item.end + delta : item.start) <=
      instance.scrollOffset + instance.scrollAdjustments;
}
