import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  type AriaRole,
  type HTMLAttributes,
  type ReactNode,
} from "react";
import { useVirtualizer } from "@tanstack/react-virtual";
import { useVirtualizedEndAnchoring, type VirtualizedEndAnchoring } from "./virtualizedEndAnchoring";

import {
  useVirtualizedListBoundaries,
  type VirtualizedInfiniteListBoundaryState,
} from "./InfiniteListBoundary";
import { resolveVirtualizedInitialScroll } from "./virtualizedInfiniteListInitialScroll";
import {
  resolveNextLoadEdge,
  resolvePreviousLoadEdge,
  useHistoryPagingDirection,
  useVirtualizedLoadMore,
} from "./virtualizedInfiniteListLoadMore";
import {
  pinnedVirtualRangeExtractor,
  usePinnedIndexes,
  useViewportItems,
  type ViewportEdges,
  virtualizedVisibleIndexes,
  resolveVirtualizedFlowBlock,
} from "./virtualizedPinnedRange";
import { resolveVirtualizedResizePolicy } from "./virtualizedResizePolicy";
import {
  requireVirtualizedPixelOffsetRequest,
  type VirtualizedPixelOffsetRequest,
} from "./virtualizedPixelOffsetRequest";
import {
  useVirtualizedItemVisibilityTriggers,
  type VirtualizedItemVisibilityTrigger,
} from "./virtualizedItemVisibilityTriggers";
import { useVirtualizedLeadingAnchor } from "./virtualizedLeadingAnchor";
import {
  readingAnchorIndex,
  useReadingAnchor,
  useRestoreReadingAnchor,
  type ReadingAnchorSelection,
} from "./virtualizedReadingAnchor";
import {
  renderVirtualizedInfiniteListRow,
  resolveVirtualizedInfiniteListLayout,
  resolveHorizontalBoundary,
  resolveVirtualizedContainerClassName,
  resolveVirtualizedInnerClassName,
  resolveVirtualizedInnerStyle,
  renderVirtualizedRowsContent,
  renderVirtualizedRow,
  type VirtualizedInfiniteListLayout,
  virtualizedScrollOffsetProperty,
  virtualizedRowKey,
} from "./virtualizedInfiniteListRows";

export type { VirtualizedInfiniteListBoundaryState } from "./InfiniteListBoundary";
export type { VirtualizedItemVisibilityTrigger } from "./virtualizedItemVisibilityTriggers";
export type { VirtualizedEndAnchoring } from "./virtualizedEndAnchoring";
export type { VisibleReadingItem } from "./virtualizedReadingAnchor";

type LayoutChangeScrollBehavior = "preserve-leading-item" | "natural" | "fixed-offset";

export type VirtualizedInfiniteListProps<TItem> = Readonly<{
  items: readonly TItem[];
  getItemKey: (item: TItem) => string;
  getItemAnchorKey?: ((item: TItem) => string) | undefined;
  getItemOccurrenceKey?: ((item: TItem) => string) | undefined;
  renderItem: (item: TItem, itemIndex: number) => ReactNode;
  header?: ReactNode | undefined;
  footer?: ReactNode | undefined;
  empty?: ReactNode | undefined;
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  loadMoreKey?: string | undefined;
  onLoadMore: () => void;
  estimateSize: () => number;
  id?: string | undefined;
  ariaLabel?: string | undefined;
  role?: AriaRole | undefined;
  itemRole?: AriaRole | undefined;
  getItemWrapperProps?: ((item: TItem, itemIndex: number) => HTMLAttributes<HTMLDivElement>) | undefined;
  rowSpacing?: "default" | "compact" | "tight" | undefined;
  testId?: string | undefined;
  initialScrollKey?: string | undefined;
  initialScrollRequestKey?: string | undefined;
  initialScrollAlign?: "auto" | "start" | undefined;
  layoutChangeScrollBehavior?: LayoutChangeScrollBehavior | undefined;
  paddingEnd?: number | undefined;
  paddingStart?: number | undefined;
  className?: string | undefined;
  hasPreviousPage?: boolean | undefined;
  isFetchingPreviousPage?: boolean | undefined;
  previousLoadKey?: string | undefined;
  previousLoadItemKey?: string | undefined;
  onLoadPrevious?: (() => void) | undefined;
  previousBoundary?: VirtualizedInfiniteListBoundaryState | undefined;
  nextBoundary?: VirtualizedInfiniteListBoundaryState | undefined;
  onScrollElementChange?: ((element: HTMLDivElement | null) => void) | undefined;
  pinnedItemKeys?: ReadonlySet<string> | undefined;
  stickyItemKeys?: ReadonlySet<string> | undefined;
  visibilityTriggers?: readonly VirtualizedItemVisibilityTrigger[] | undefined;
  onViewportItems?: ((items: readonly TItem[], edges: ViewportEdges) => void) | undefined;
  pixelOffsetRequest?: VirtualizedPixelOffsetRequest | undefined;
  orientation?: "vertical" | "horizontal" | undefined;
  endAnchoring?: VirtualizedEndAnchoring | undefined;
  readingAnchorSelection?: ReadingAnchorSelection<TItem> | undefined;
}>;

type VirtualizedInfiniteListResolvedProps<TItem> = Omit<
  VirtualizedInfiniteListProps<TItem>,
  | "role"
  | "rowSpacing"
  | "initialScrollAlign"
  | "layoutChangeScrollBehavior"
  | "paddingEnd"
  | "paddingStart"
  | "hasPreviousPage"
  | "isFetchingPreviousPage"
  | "orientation"
> & {
  role: AriaRole;
  itemRole: AriaRole;
  rowSpacing: "default" | "compact" | "tight";
  initialScrollAlign: "auto" | "start";
  layoutChangeScrollBehavior: LayoutChangeScrollBehavior;
  paddingEnd: number;
  paddingStart: number;
  hasPreviousPage: boolean;
  isFetchingPreviousPage: boolean;
  orientation: "vertical" | "horizontal";
};

function resolveVirtualizedInfiniteListProps<TItem>(
  props: VirtualizedInfiniteListProps<TItem>,
): VirtualizedInfiniteListResolvedProps<TItem> {
  return {
    ...props,
    role: props.role ?? "list",
    itemRole: props.itemRole ?? (props.role === "listbox" ? "presentation" : "listitem"),
    rowSpacing: props.rowSpacing ?? "default",
    initialScrollAlign: props.initialScrollAlign ?? "start",
    layoutChangeScrollBehavior: props.layoutChangeScrollBehavior ?? "preserve-leading-item",
    paddingEnd: props.paddingEnd ?? 0,
    paddingStart: props.paddingStart ?? 0,
    hasPreviousPage: props.hasPreviousPage ?? false,
    isFetchingPreviousPage: props.isFetchingPreviousPage ?? false,
    orientation: props.orientation ?? "vertical",
  };
}

export function VirtualizedInfiniteList<TItem>(props: VirtualizedInfiniteListProps<TItem>) {
  return <VirtualizedInfiniteListContent {...resolveVirtualizedInfiniteListProps(props)} />;
}

function VirtualizedInfiniteListContent<TItem>({
  items,
  getItemKey,
  getItemAnchorKey,
  getItemOccurrenceKey,
  renderItem,
  header,
  footer,
  empty,
  hasNextPage,
  isFetchingNextPage,
  loadMoreKey,
  onLoadMore,
  estimateSize,
  id,
  ariaLabel,
  role,
  itemRole,
  getItemWrapperProps,
  rowSpacing,
  testId,
  initialScrollKey,
  initialScrollRequestKey,
  initialScrollAlign,
  layoutChangeScrollBehavior,
  paddingEnd,
  paddingStart,
  className,
  hasPreviousPage,
  isFetchingPreviousPage,
  previousLoadKey,
  previousLoadItemKey,
  onLoadPrevious,
  previousBoundary,
  nextBoundary,
  onScrollElementChange,
  onViewportItems,
  pinnedItemKeys,
  stickyItemKeys,
  visibilityTriggers,
  pixelOffsetRequest,
  orientation,
  endAnchoring,
  readingAnchorSelection,
}: VirtualizedInfiniteListResolvedProps<TItem>) {
  const horizontal = orientation === "horizontal";
  const boundaries = useVirtualizedListBoundaries({
    anchored: endAnchoring !== undefined,
    horizontal,
    hasNextPage,
    previousBoundary,
    nextBoundary,
    paddingStart,
    paddingEnd,
  });
  const getItemAnchorKeyForItem = getItemAnchorKey ?? getItemKey;
  const getItemOccurrenceKeyForItem = getItemOccurrenceKey ?? getItemKey;
  const validatedPixelOffsetRequest = requireVirtualizedPixelOffsetRequest(pixelOffsetRequest);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const setScrollElement = useCallback(
    (element: HTMLDivElement | null) => {
      scrollRef.current = element;
      onScrollElementChange?.(element);
    },
    [onScrollElementChange],
  );
  const lastInitialScrollKeyRef = useRef<string | null>(null);
  const lastPixelOffsetKeyRef = useRef<string | null>(null);
  const pixelOffsetAppliedKeyRef = useRef<string | null>(null);
  const lastLoadPreviousKeyRef = useRef<string | null>(null);
  const lastLoadMoreKeyRef = useRef<string | null>(null);
  const wasFetchingPreviousPageRef = useRef(false);
  const wasFetchingNextPageRef = useRef(false);
  const layout: VirtualizedInfiniteListLayout = resolveVirtualizedInfiniteListLayout({
    empty,
    ...boundaries.layout,
    header,
    horizontal,
    itemsLength: items.length,
  });
  const { count, itemStartIndex } = layout;
  const scrollRequest = endAnchoring?.scrollRequest;
  const reading = useReadingAnchor(readingAnchorSelection, items, scrollRequest, getItemKey);
  const anchorIndex = readingAnchorIndex(reading.anchor, items, itemStartIndex, getItemKey);
  const pinnedIndexes = usePinnedIndexes({
    anchorIndex,
    getItemKey,
    items,
    itemStartIndex,
    pinnedItemKeys,
    stickyItemKeys,
  });
  const {
    applyScrollRequest,
    cancelScrollRequest,
    publishFittingEnd,
    options: endOptions,
  } = useVirtualizedEndAnchoring(endAnchoring, reading.emptyProjection);
  const flowLayout = endAnchoring !== undefined && !horizontal;
  const fixedOffset = layoutChangeScrollBehavior === "fixed-offset";
  const virtualizer = useVirtualizer({
    count,
    getScrollElement: () => scrollRef.current,
    estimateSize,
    paddingEnd: boundaries.paddingEnd,
    paddingStart: boundaries.paddingStart,
    scrollPaddingStart: fixedOffset ? paddingStart : 0,
    useFlushSync: flowLayout,
    getItemKey: (index) =>
      virtualizedRowKey({
        getItemKey,
        index,
        items,
        layout,
      }),
    ...(horizontal ? {} : { overscan: 6 }),
    horizontal,
    rangeExtractor: (range) =>
      pinnedVirtualRangeExtractor(
        endAnchoring === undefined
          ? range
          : { ...range, overscan: Math.max(range.overscan, range.endIndex - range.startIndex + 1) },
        pinnedIndexes,
      ),
    ...endOptions,
  });
  useLayoutEffect(() => {
    applyScrollRequest(virtualizer);
  }, [scrollRequest, applyScrollRequest, virtualizer]);
  virtualizer.shouldAdjustScrollPositionOnItemSizeChange = resolveVirtualizedResizePolicy(
    fixedOffset,
    endAnchoring !== undefined,
  );
  const virtualItems = virtualizer.getVirtualItems();
  const captureReadingViewport = useRestoreReadingAnchor({
    anchorIndex,
    anchorTop: reading.top,
    capture: reading.capture,
    update: reading.update,
    enabled: reading.enabled,
    itemStartIndex,
    items,
    scrollElement: scrollRef,
    virtualizer,
  });
  useLayoutEffect(() => {
    // Filtering can shrink the committed content without a scroll or viewport resize event.
    if (flowLayout) publishFittingEnd(virtualizer);
  });
  const flowBlock = resolveVirtualizedFlowBlock(virtualItems, virtualizer.range, flowLayout);
  const visibleIndexes = virtualizedVisibleIndexes(virtualizer);
  const viewportEdges = useViewportItems(onViewportItems, items, itemStartIndex, virtualizer);

  useEffect(() => {
    if (initialScrollKey === undefined) {
      return;
    }
    const scroll = resolveVirtualizedInitialScroll({
      getItemKey,
      headerCount: itemStartIndex,
      initialScrollKey,
      initialScrollRequestKey,
      items,
      lastRequestKey: lastInitialScrollKeyRef.current,
    });
    if (scroll === null) {
      return;
    }
    lastInitialScrollKeyRef.current = scroll.requestKey;
    virtualizer.scrollToIndex(scroll.scrollIndex, { align: initialScrollAlign, behavior: "auto" });
  }, [
    getItemKey,
    initialScrollAlign,
    initialScrollKey,
    initialScrollRequestKey,
    itemStartIndex,
    items,
    virtualizer,
  ]);

  useLayoutEffect(() => {
    if (
      validatedPixelOffsetRequest === undefined ||
      items.length === 0 ||
      scrollRef.current === null ||
      lastPixelOffsetKeyRef.current === validatedPixelOffsetRequest.key
    )
      return;
    const scrollOffset = validatedPixelOffsetRequest.offsetPx;
    scrollRef.current[virtualizedScrollOffsetProperty(horizontal)] = scrollOffset;
    virtualizer.scrollToOffset(scrollOffset, { behavior: "auto" });
    lastPixelOffsetKeyRef.current = validatedPixelOffsetRequest.key;
    pixelOffsetAppliedKeyRef.current = validatedPixelOffsetRequest.key;
  }, [horizontal, items.length, validatedPixelOffsetRequest, virtualizer]);

  const onScroll = useVirtualizedLeadingAnchor({
    behavior: endAnchoring === undefined && !fixedOffset ? layoutChangeScrollBehavior : "natural",
    getItemAnchorKey: getItemAnchorKeyForItem,
    getItemOccurrenceKey: getItemOccurrenceKeyForItem,
    itemStartIndex,
    items,
    pixelOffsetAppliedKeyRef,
    pixelOffsetRequestKey: validatedPixelOffsetRequest?.key,
    orientation,
    scrollRef,
    virtualItems,
    virtualizer,
  });

  // A short history window can expose both edges. Loading the opposite edge
  // after every prepend would evict the history the reader is scrolling into.
  const historyDirection = useHistoryPagingDirection({
    enabled: endAnchoring !== undefined,
    hasOlder: hasPreviousPage,
    hasNewer: hasNextPage,
    scrollRequest,
    onKeyboardScroll: reading.cancel,
    selection: readingAnchorSelection,
  });
  useVirtualizedLoadMore({
    atEdge: resolvePreviousLoadEdge({
      getItemKey,
      itemStartIndex,
      items,
      previousLoadItemKey,
      visibleIndexes,
      exactEdge: viewportEdges.older,
    }),
    hasNextPage: historyDirection.older,
    isFetchingNextPage: isFetchingPreviousPage,
    lastLoadMoreKeyRef: lastLoadPreviousKeyRef,
    loadMoreKey: previousLoadKey ?? items.length.toString(),
    onLoadMore: onLoadPrevious,
    orientation,
    wasFetchingNextPageRef: wasFetchingPreviousPageRef,
  });

  useVirtualizedItemVisibilityTriggers({
    getItemKey,
    itemStartIndex,
    items,
    triggers: visibilityTriggers,
    visibleIndexes,
  });

  useVirtualizedLoadMore({
    atEdge: resolveNextLoadEdge(itemStartIndex, items.length, visibleIndexes, viewportEdges.newer),
    hasNextPage: historyDirection.newer,
    isFetchingNextPage,
    lastLoadMoreKeyRef,
    loadMoreKey: loadMoreKey ?? items.length.toString(),
    onLoadMore,
    orientation,
    wasFetchingNextPageRef,
  });

  const renderContent = (item: TItem | undefined, virtualIndex: number): ReactNode =>
    renderVirtualizedRow({
      empty,
      header,
      isFetchingNextPage,
      item,
      layout,
      nextBoundary,
      previousBoundary,
      renderItem,
      virtualIndex,
    });
  const renderedRows = virtualItems.map((virtualItem): ReactNode =>
    renderVirtualizedInfiniteListRow({
      getItemKey,
      getItemWrapperProps,
      itemRole,
      items,
      layout,
      measureElement: virtualizer.measureElement,
      orientation,
      paddingStart,
      renderContent,
      rowSpacing,
      stickyItemKeys,
      virtualItem,
      flowBlock,
    }),
  );
  const hasHorizontalBoundary = resolveHorizontalBoundary(horizontal, layout, nextBoundary);
  const containerClassName = resolveVirtualizedContainerClassName(className, horizontal);
  const onScrollIntent = () => {
    cancelScrollRequest(virtualizer);
    reading.cancel();
  };
  return (
    <div
      aria-label={ariaLabel}
      className={containerClassName}
      data-testid={testId}
      id={id}
      onKeyDown={historyDirection.keyDown}
      onScroll={() => {
        onScroll?.();
        captureReadingViewport();
      }}
      onWheel={(event) => {
        onScrollIntent();
        historyDirection.wheel(event.deltaY);
      }}
      onTouchStart={(event) => {
        onScrollIntent();
        historyDirection.touchStart(event.touches[0]?.clientY);
      }}
      onTouchMove={(event) => {
        historyDirection.touchMove(event.touches[0]?.clientY);
      }}
      onPointerDown={(event) => {
        cancelScrollRequest(virtualizer);
        if (event.target === event.currentTarget) reading.cancel();
      }}
      ref={setScrollElement}
      role={role}
      style={scrollContainerStyle(fixedOffset, paddingStart, endAnchoring)}
    >
      <div
        className={resolveVirtualizedInnerClassName(horizontal, hasHorizontalBoundary)}
        style={resolveVirtualizedInnerStyle(horizontal, virtualizer.getTotalSize())}
      >
        {boundaries.leading}
        {renderVirtualizedRowsContent({
          renderedRows,
          hasItems: items.length > 0,
          empty,
          flowBlock,
        })}
        {boundaries.trailing}
      </div>
      {footer}
    </div>
  );
}

function scrollContainerStyle(
  fixedOffset: boolean,
  paddingStart: number,
  endAnchoring?: VirtualizedEndAnchoring,
): React.CSSProperties | undefined {
  if (fixedOffset) return { overflowAnchor: "none", scrollPaddingBlockStart: paddingStart };
  return endAnchoring === undefined ? undefined : { overflowAnchor: "none" };
}
