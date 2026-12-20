import { useMemo, useState, type ReactElement, type ReactNode } from "react";

import {
  AnimatedReveal,
  InfiniteListBoundary,
  VirtualizedInfiniteList,
  type VirtualizedEndAnchoring,
  type VirtualizedInfiniteListBoundaryState,
  type VisibleReadingItem,
  useStableCallback,
} from "@/ui";
import {
  compareTranscriptLocators,
  type ChatTranscriptPresentationUpdate,
  type TranscriptReasoningDisplayGroup,
  type TranscriptDirection,
  type TranscriptRenderItem,
  type TranscriptRenderSlots,
  type TranscriptWindowInput,
  type TranscriptWindowSnapshot,
} from "@/app-facade";
import "./transcriptWindow.css";

type TranscriptWindowViewInput = Extract<
  TranscriptWindowInput,
  { kind: "edge-visit" | "retry" | "retry-gap" | "history-viewport" | "history-scroll" }
>;

export type TranscriptWindowViewProps = Readonly<{
  snapshot: TranscriptWindowSnapshot | null;
  localMessages?: readonly Readonly<{ inputID: string; content: ReactElement }>[] | undefined;
  slots: TranscriptRenderSlots<ReactElement | null>;
  estimateSize: () => number;
  retryLabel: string;
  boundaryErrorMessage: (error: Error) => string;
  onInput: (input: TranscriptWindowViewInput) => void;
  onTailFollowingChange?: ((following: boolean) => void) | undefined;
  presentationUpdate?: ChatTranscriptPresentationUpdate | undefined;
  scrollRequest?: symbol | null | undefined;
  bottomInset?: number | undefined;
  overlay?: ((following: boolean) => ReactNode) | undefined;
  tailFailure?: ReactElement | undefined;
}>;

type AuxiliaryItem =
  | Readonly<{ kind: "local-message"; key: string; content: ReactElement }>
  | Readonly<{ kind: "status"; key: "thinking-status-tail" }>
  | Readonly<{ kind: "failure"; key: "transcript-failure-tail" }>
  | Readonly<{ kind: "history-gap"; key: string; boundary: VirtualizedInfiniteListBoundaryState }>;
type ViewItem =
  | Exclude<TranscriptRenderItem, { kind: "reasoning_trace" }>
  | TranscriptReasoningDisplayGroup
  | AuxiliaryItem;
type TranscriptSourceItem = TranscriptRenderItem | AuxiliaryItem;
type ReasoningGroupIdentity = Readonly<{ key: string; memberKeys: readonly string[] }>;
type ReasoningTraceItem = TranscriptReasoningDisplayGroup["members"][number];
type ReasoningMembers = Readonly<{
  kind: "reasoning_members";
  members: readonly [ReasoningTraceItem, ...ReasoningTraceItem[]];
}>;
type GroupableTranscriptItem = Exclude<TranscriptSourceItem, { kind: "reasoning_trace" }> | ReasoningMembers;
const statusItem = { kind: "status", key: "thinking-status-tail" } as const;
const failureItem = { kind: "failure", key: "transcript-failure-tail" } as const;
const transcriptContentClassName = "mx-auto w-full max-w-[var(--chat-content-max-width)]";
const noLocalMessages: NonNullable<TranscriptWindowViewProps["localMessages"]> = [];

function presentationKey(item: ViewItem): string {
  const id = item.kind === "user" ? item.value.QueueItemIDs[0] : undefined;
  return id === undefined ? item.key : `input:${id}`;
}

export function TranscriptWindowView({
  snapshot,
  localMessages = noLocalMessages,
  slots,
  estimateSize,
  retryLabel,
  boundaryErrorMessage,
  onInput,
  onTailFollowingChange,
  presentationUpdate,
  scrollRequest,
  overlay,
  bottomInset = 0,
  tailFailure,
}: TranscriptWindowViewProps) {
  const [atEnd, setAtEnd] = useState(false);
  const [atTail, setAtTail] = useState(false);
  const emitInput = useStableCallback(onInput);
  const boundaryCopy = { retryLabel, errorMessage: boundaryErrorMessage };
  const sourceItems = transcriptViewItems(snapshot, tailFailure !== undefined, localMessages);
  const items = useReasoningDisplayGroups(
    insertGapBoundaries(sourceItems, snapshot, boundaryCopy, emitInput),
  );
  const entering = useArrivals(items, presentationUpdate, localMessages);
  const observeViewport = useHistoryViewportObserver(snapshot, emitInput);
  const edges = windowEdges(snapshot);
  const { olderAvailable, newerAvailable, older, newer, opening, thinkingStatus } = edges;
  const olderPage = transcriptPagination(older);
  const newerPage = transcriptPagination(newer);
  const following = atEnd && !newerAvailable;
  const nativeRequest = useTranscriptEndRequest(
    {
      opening,
      update: presentationUpdate,
      explicit: scrollRequest,
      selection: snapshot?.selection,
      bottomInset,
      newerAvailable,
      localMessages,
      transcriptRowArrived: items.some(
        (item) => isTranscriptRow(item) && entering.has(presentationKey(item)),
      ),
    },
    following,
    atTail && !newerAvailable,
  );
  const visit = useStableCallback((direction: TranscriptDirection) => {
    emitInput({
      kind: "edge-visit",
      direction,
      older: direction === "older" && olderAvailable,
      newer: direction === "newer" && newerAvailable,
    });
  });
  const previousBoundary = transcriptBoundary(older, boundaryCopy, () => {
    emitInput({ kind: "retry", direction: "older" });
  });
  const nextBoundary = transcriptBoundary(newer, boundaryCopy, () => {
    emitInput({ kind: "retry", direction: "newer" });
  });
  const pinnedItemKeys = useMemo(
    () => new Set(snapshot?.activeAssistants.map((item) => item.key)),
    [snapshot?.activeAssistants],
  );

  return (
    <div className="relative h-full min-h-0">
      <VirtualizedInfiniteList
        className="hide-scrollbar h-full min-h-0 w-full min-w-0 overflow-x-hidden overflow-y-auto"
        endAnchoring={{
          followEnabled: !newerAvailable,
          threshold: 80,
          scrollRequest: nativeRequest,
          onEndChange: setAtEnd,
          onTailFollowingChange: (atTail) => {
            setAtTail(atTail);
            onTailFollowingChange?.(atTail);
          },
        }}
        estimateSize={estimateSize}
        paddingEnd={bottomInset}
        rowSpacing="tight"
        getItemKey={presentationKey}
        getItemWrapperProps={(item) => itemWrapperProps(item, snapshot)}
        hasNextPage={newerPage.available}
        hasPreviousPage={olderPage.available}
        isFetchingNextPage={newerPage.fetching}
        isFetchingPreviousPage={olderPage.fetching}
        items={items}
        onViewportItems={observeViewport}
        readingAnchorSelection={readingSelection(snapshot?.selection, atTail && !newerAvailable, emitInput)}
        pinnedItemKeys={pinnedItemKeys}
        loadMoreKey={newerPage.key}
        nextBoundary={nextBoundary}
        onLoadMore={() => {
          visit("newer");
        }}
        onLoadPrevious={() => {
          visit("older");
        }}
        previousBoundary={previousBoundary}
        previousLoadKey={olderPage.key}
        renderItem={(item) => {
          if (item.kind === "history-gap") {
            return <InfiniteListBoundary direction="interior" state={item.boundary} />;
          }
          const enter = entering.has(presentationKey(item));
          if (item.kind === "assistant") {
            return <div className={transcriptContentClassName}>{slots.assistant(item, enter)}</div>;
          }
          return (
            <AnimatedReveal className={transcriptContentClassName} enter={enter}>
              <ViewItemContent
                item={item}
                tailFailure={tailFailure}
                slots={slots}
                thinkingStatus={thinkingStatus}
              />
            </AnimatedReveal>
          );
        }}
      />
      {overlay?.(following)}
    </div>
  );
}

function visibleCommittedRows(
  item: ViewItem | ReasoningMembers["members"][number],
): Extract<TranscriptRenderItem, { state: "committed" }>["row"][] {
  if (item.kind === "reasoning_group") return item.members.flatMap(visibleCommittedRows);
  return "row" in item ? [item.row] : [];
}

function useHistoryViewportObserver(
  snapshot: TranscriptWindowSnapshot | null,
  onInput: (input: TranscriptWindowViewInput) => void,
) {
  const observe = useStableCallback(
    (visible: readonly ViewItem[], edges: Readonly<Record<TranscriptDirection, boolean>>) => {
      onInput({
        kind: "history-viewport",
        rows: visible.flatMap((item) => visibleCommittedRows(item).map(({ Locator }) => ({ Locator }))),
        ...(snapshot?.showsLive && visible.some(isLiveTailRow) ? { liveRowsVisible: true } : {}),
        edges,
      });
    },
  );
  return snapshot?.selection !== undefined || snapshot?.canTrimHistory ? observe : undefined;
}

function isLiveTailRow(item: ViewItem): boolean {
  if (item.kind === "local-message") return true;
  if (item.kind === "reasoning_group") return item.members.some((member) => member.state === "live");
  return "state" in item && item.state === "live";
}

function isMessage(item: ViewItem): boolean {
  return item.kind === "user" || item.kind === "assistant" || item.kind === "local-message";
}

function isTranscriptRow(item: ViewItem) {
  return "state" in item || item.kind === "reasoning_group";
}

function readingSelection(
  selection: TranscriptWindowSnapshot["selection"],
  following: boolean,
  onInput: (input: TranscriptWindowViewInput) => void,
) {
  return selection === undefined
    ? undefined
    : {
        revision: selection,
        following,
        capture: captureReadingAnchor,
        onScrollIntent: () => {
          onInput({ kind: "history-scroll" });
        },
      };
}

function captureReadingAnchor(visible: readonly VisibleReadingItem<ViewItem>[]) {
  const captured = visible.flatMap(({ item, top }) =>
    item.kind === "status" || item.kind === "failure" || item.kind === "history-gap"
      ? []
      : [
          {
            key: presentationKey(item),
            memberKeys: item.kind === "reasoning_group" ? item.members.map((member) => member.key) : [],
            message: isMessage(item),
            top,
          },
        ],
  );
  if (captured.length === 0) return null;
  const locator = visible.flatMap(({ item }) => visibleCommittedRows(item))[0]?.Locator;
  return (current: readonly ViewItem[]) => resolveReadingAnchor(captured, locator, current);
}

function resolveReadingAnchor(
  captured: readonly Readonly<{
    key: string;
    memberKeys: readonly string[];
    message: boolean;
    top: number;
  }>[],
  locator: ReturnType<typeof visibleCommittedRows>[number]["Locator"] | undefined,
  current: readonly ViewItem[],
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
  if (locator === undefined) return null;
  let predecessor: ViewItem | undefined;
  for (const item of current) {
    if (!isMessage(item) || !("row" in item)) continue;
    const order = compareTranscriptLocators(item.row.Locator, locator);
    if (order >= 0) return { key: presentationKey(item), top: 0 };
    predecessor = item;
  }
  return predecessor === undefined ? null : { key: presentationKey(predecessor), top: 0 };
}

function windowEdges(snapshot: TranscriptWindowSnapshot | null) {
  return {
    olderAvailable: snapshot !== null && snapshot.older.cursor !== null,
    newerAvailable: snapshot !== null && snapshot.newer.cursor !== null,
    older: snapshot?.older ?? null,
    newer: snapshot?.newer ?? null,
    opening: snapshot?.opening.kind ?? "local",
    thinkingStatus: snapshot?.thinkingStatus ?? null,
  } as const;
}

function useArrivals(
  items: readonly ViewItem[],
  presentationUpdate: TranscriptWindowViewProps["presentationUpdate"],
  localMessages: NonNullable<TranscriptWindowViewProps["localMessages"]>,
) {
  const [arrivals, setArrivals] = useState(() => ({
    update: presentationUpdate,
    localMessages,
    keys: new Set(items.map(presentationKey)),
    entering: new Set<string>(),
  }));
  let entering = arrivals.entering;
  if (arrivals.update !== presentationUpdate || arrivals.localMessages !== localMessages) {
    const keys = new Set(items.map(presentationKey));
    entering =
      presentationUpdate?.kind === "content" ||
      presentationUpdate?.kind === "append" ||
      arrivals.localMessages !== localMessages
        ? new Set([...keys].filter((key) => !arrivals.keys.has(key)))
        : new Set<string>();
    setArrivals({ update: presentationUpdate, localMessages, keys, entering });
  }
  return entering;
}

function itemWrapperProps(item: ViewItem, snapshot: TranscriptWindowSnapshot | null) {
  return {
    // display:none would restart character animations when returning to live output.
    style:
      item.kind === "assistant" && item.state === "live" && snapshot?.showsLive === false
        ? { height: 0, overflow: "hidden", padding: 0, visibility: "hidden" as const }
        : undefined,
    className:
      item.kind === "tool" || item.kind === "tool_call" || item.kind === "notice"
        ? "transcript-window-disclosure-row"
        : item.kind === "user" || item.kind === "assistant" || item.kind === "local-message"
          ? "transcript-window-message-row"
          : undefined,
  };
}

function ViewItemContent({
  item,
  tailFailure,
  slots,
  thinkingStatus,
}: Readonly<{
  item: Exclude<ViewItem, { kind: "assistant" | "history-gap" }>;
  tailFailure: ReactElement | undefined;
  slots: TranscriptWindowViewProps["slots"];
  thinkingStatus: TranscriptWindowSnapshot["thinkingStatus"];
}>) {
  switch (item.kind) {
    case "failure":
      return tailFailure;
    case "local-message":
      return item.content;
    case "status":
      return slots.thinkingStatus(thinkingStatus);
    case "user":
      return slots.user(item);
    case "tool":
    case "tool_call":
      return slots.tool(item);
    case "reasoning_group":
      return slots.reasoning(item);
    case "notice":
    case "reviewer_feedback":
    case "reviewer_error":
      return slots.notice(item);
  }
}

function transcriptPagination(boundary: TranscriptWindowSnapshot["older"] | null) {
  return {
    available: boundary !== null && boundary.cursor !== null && boundary.kind !== "error",
    fetching: boundary?.kind === "loading",
    key: boundary?.cursor?.toString(),
  };
}

type TranscriptEndInput = Readonly<{
  selection: TranscriptWindowSnapshot["selection"];
  opening: TranscriptWindowSnapshot["opening"]["kind"] | "local";
  update: ChatTranscriptPresentationUpdate | undefined;
  explicit: symbol | null | undefined;
  bottomInset: number;
  newerAvailable: boolean;
  localMessages: NonNullable<TranscriptWindowViewProps["localMessages"]>;
  transcriptRowArrived: boolean;
}>;

function sameLocalMessageMembership(
  previous: TranscriptEndInput["localMessages"],
  current: TranscriptEndInput["localMessages"],
): boolean {
  return (
    previous.length === current.length &&
    previous.every((message, index) => message.inputID === current[index]?.inputID)
  );
}

function transcriptViewItems(
  snapshot: TranscriptWindowSnapshot | null,
  failed: boolean,
  localMessages: NonNullable<TranscriptWindowViewProps["localMessages"]>,
): readonly TranscriptSourceItem[] {
  const committedIDs = new Set(
    snapshot?.items.flatMap((item) => (item.kind === "user" ? item.value.QueueItemIDs : [])) ?? [],
  );
  const previews: readonly TranscriptSourceItem[] =
    snapshot?.newer.cursor != null
      ? []
      : localMessages
          .filter((message) => !committedIDs.has(message.inputID))
          .map((message) => ({
            kind: "local-message",
            key: `input:${message.inputID}`,
            content: message.content,
          }));
  if (snapshot === null) return failed ? [...previews, failureItem] : previews;
  const items = !snapshot.showsLive ? [...snapshot.items, ...snapshot.activeAssistants] : snapshot.items;
  if (failed) return [...items, ...previews, failureItem];
  return snapshot.showsLive ? [...items, ...previews, statusItem] : [...items, ...previews];
}

function useReasoningDisplayGroups(items: readonly TranscriptSourceItem[]): readonly ViewItem[] {
  const [previousGroups, setPreviousGroups] = useState<readonly ReasoningGroupIdentity[]>([]);
  const projection = projectReasoningDisplayGroups(items, previousGroups);
  if (!sameReasoningGroupIdentities(previousGroups, projection.groups)) {
    setPreviousGroups(projection.groups);
  }
  return projection.items;
}

function projectReasoningDisplayGroups(
  items: readonly TranscriptSourceItem[],
  previousGroups: readonly ReasoningGroupIdentity[],
): Readonly<{ items: readonly ViewItem[]; groups: readonly ReasoningGroupIdentity[] }> {
  const previousGroupByMember = indexPreviousGroupMembers(previousGroups);
  const groupedItems = groupAdjacentReasoningMembers(items);
  const currentGroupByMember = indexCurrentReasoningGroups(groupedItems);
  const previousGroupsByCurrent = indexPreviousGroupOwners(previousGroups, currentGroupByMember);
  const groups: ReasoningGroupIdentity[] = [];
  const projected: ViewItem[] = [];

  groupedItems.forEach((item, index) => {
    if (item.kind !== "reasoning_members") {
      projected.push(item);
      return;
    }

    const { members } = item;
    const continued = continuingReasoningGroup(
      members,
      previousGroupByMember,
      previousGroupsByCurrent,
      index,
    );
    const key = continued?.key ?? members[0].key;
    groups.push({ key, memberKeys: members.map((member) => member.key) });
    projected.push({ kind: "reasoning_group", key, members });
  });

  return { items: projected, groups };
}

function groupAdjacentReasoningMembers(
  items: readonly TranscriptSourceItem[],
): readonly GroupableTranscriptItem[] {
  const grouped: GroupableTranscriptItem[] = [];
  for (let index = 0; index < items.length;) {
    const item = items[index];
    if (item === undefined) throw new Error("Transcript view item disappeared during grouping.");
    if (item.kind !== "reasoning_trace") {
      grouped.push(item);
      index += 1;
      continue;
    }
    const members: [ReasoningTraceItem, ...ReasoningTraceItem[]] = [item];
    let nextIndex = index + 1;
    while (nextIndex < items.length) {
      const next = items[nextIndex];
      if (next === undefined) throw new Error("Transcript view item disappeared during grouping.");
      if (next.kind !== "reasoning_trace" || next.value.StepID !== item.value.StepID) break;
      members.push(next);
      nextIndex += 1;
    }
    grouped.push({ kind: "reasoning_members", members });
    index = nextIndex;
  }
  return grouped;
}

function indexPreviousGroupMembers(
  groups: readonly ReasoningGroupIdentity[],
): ReadonlyMap<string, ReasoningGroupIdentity> {
  const indexed = new Map<string, ReasoningGroupIdentity>();
  for (const group of groups) {
    for (const key of group.memberKeys) indexed.set(key, group);
  }
  return indexed;
}

function indexCurrentReasoningGroups(items: readonly GroupableTranscriptItem[]): ReadonlyMap<string, number> {
  const indexed = new Map<string, number>();
  items.forEach((item, index) => {
    if (item.kind !== "reasoning_members") return;
    for (const member of item.members) indexed.set(member.key, index);
  });
  return indexed;
}

function indexPreviousGroupOwners(
  previousGroups: readonly ReasoningGroupIdentity[],
  currentGroupByMember: ReadonlyMap<string, number>,
): ReadonlyMap<number, readonly ReasoningGroupIdentity[]> {
  const owners = new Map<number, ReasoningGroupIdentity[]>();
  for (const group of previousGroups) {
    const owner =
      currentGroupByMember.get(group.key) ?? firstCurrentGroup(group.memberKeys, currentGroupByMember);
    if (owner === undefined) continue;
    const groups = owners.get(owner) ?? [];
    groups.push(group);
    owners.set(owner, groups);
  }
  return owners;
}

function firstCurrentGroup(
  memberKeys: readonly string[],
  currentGroupByMember: ReadonlyMap<string, number>,
): number | undefined {
  for (const key of memberKeys) {
    const currentGroup = currentGroupByMember.get(key);
    if (currentGroup !== undefined) return currentGroup;
  }
  return undefined;
}

function continuingReasoningGroup(
  members: TranscriptReasoningDisplayGroup["members"],
  previousGroupByMember: ReadonlyMap<string, ReasoningGroupIdentity>,
  previousGroupsByCurrent: ReadonlyMap<number, readonly ReasoningGroupIdentity[]>,
  currentGroupIndex: number,
): ReasoningGroupIdentity | undefined {
  const availablePreviousGroups = previousGroupsByCurrent.get(currentGroupIndex) ?? [];
  for (const member of members) {
    const previousGroup = previousGroupByMember.get(member.key);
    if (previousGroup !== undefined && availablePreviousGroups.includes(previousGroup)) return previousGroup;
  }
  return undefined;
}

function sameReasoningGroupIdentities(
  previous: readonly ReasoningGroupIdentity[],
  current: readonly ReasoningGroupIdentity[],
): boolean {
  if (previous.length !== current.length) return false;
  for (let index = 0; index < previous.length; index += 1) {
    const previousGroup = previous[index];
    const currentGroup = current[index];
    if (previousGroup === undefined || currentGroup === undefined) return false;
    if (
      previousGroup.key !== currentGroup.key ||
      previousGroup.memberKeys.length !== currentGroup.memberKeys.length
    ) {
      return false;
    }
    for (let memberIndex = 0; memberIndex < previousGroup.memberKeys.length; memberIndex += 1) {
      if (previousGroup.memberKeys[memberIndex] !== currentGroup.memberKeys[memberIndex]) return false;
    }
  }
  return true;
}

function useTranscriptEndRequest(
  input: TranscriptEndInput,
  following: boolean,
  followingTail: boolean,
): VirtualizedEndAnchoring["scrollRequest"] {
  const [previous, setPrevious] = useState(input);
  const [request, setRequest] = useState<VirtualizedEndAnchoring["scrollRequest"]>(() =>
    input.opening === "ready" ? { kind: "open" } : null,
  );
  if (sameEndInput(previous, input)) return request;
  setPrevious(input);
  const kind = transcriptEndRequestKind(
    previous,
    input,
    previous.update === input.update ? undefined : input.update?.kind,
    {
      near: following && !previous.newerAvailable,
      exact: followingTail && !previous.newerAvailable,
    },
  );
  if (kind !== null) setRequest({ kind });
  return request;
}

function sameEndInput(left: TranscriptEndInput, right: TranscriptEndInput): boolean {
  return (
    left.update === right.update &&
    left.selection === right.selection &&
    left.explicit === right.explicit &&
    left.opening === right.opening &&
    left.bottomInset === right.bottomInset &&
    left.newerAvailable === right.newerAvailable &&
    sameLocalMessageMembership(left.localMessages, right.localMessages)
  );
}

function transcriptEndRequestKind(
  previous: TranscriptEndInput,
  current: TranscriptEndInput,
  update: ChatTranscriptPresentationUpdate["kind"] | undefined,
  following: Readonly<{ near: boolean; exact: boolean }>,
): NonNullable<VirtualizedEndAnchoring["scrollRequest"]>["kind"] | null {
  if (current.explicit != null && previous.explicit !== current.explicit) return "jump";
  if (previous.opening !== "ready" && current.opening === "ready") return "open";
  if (following.exact && needsExactTailFollow(previous, current, update)) return "follow";
  if (!following.near) return null;
  if (previous.bottomInset !== current.bottomInset) return "follow";
  if (!sameLocalMessageMembership(previous.localMessages, current.localMessages)) return "follow";
  if (update === "replacement") return "follow";
  return null;
}

function needsExactTailFollow(
  previous: TranscriptEndInput,
  current: TranscriptEndInput,
  update: ChatTranscriptPresentationUpdate["kind"] | undefined,
) {
  // New rows go before Thinking Status, so the virtualizer's last key is stable.
  return (
    previous.selection !== current.selection ||
    update === "append" ||
    (update === "content" && current.transcriptRowArrived)
  );
}

type BoundaryCopy = Readonly<{
  retryLabel: string;
  errorMessage: (error: Error) => string;
}>;

function insertGapBoundaries(
  items: readonly TranscriptSourceItem[],
  snapshot: TranscriptWindowSnapshot | null,
  copy: BoundaryCopy,
  onInput: (input: TranscriptWindowViewInput) => void,
): readonly TranscriptSourceItem[] {
  const gaps = snapshot?.historyGaps;
  if (!gaps?.length) return items;
  return items.flatMap<TranscriptSourceItem>((item) => {
    if (!("row" in item)) return [item];
    const adjacent = gaps.filter(({ anchor }) => compareTranscriptLocators(anchor, item.row.Locator) === 0);
    if (adjacent.length === 0) return [item];
    const placement: Record<"before" | "after", AuxiliaryItem[]> = { before: [], after: [] };
    for (const gap of adjacent) {
      const boundary = transcriptBoundary(gap.boundary, copy, () => {
        onInput({ kind: "retry-gap", leftCursor: gap.leftCursor });
      });
      if (boundary !== undefined) {
        placement[gap.side].push({
          kind: "history-gap",
          key: `history-gap:${String(gap.leftCursor)}`,
          boundary,
        });
      }
    }
    return [...placement.before, item, ...placement.after];
  });
}

function transcriptBoundary(
  boundary: TranscriptWindowSnapshot[TranscriptDirection] | null,
  copy: BoundaryCopy,
  onRetry: () => void,
): VirtualizedInfiniteListBoundaryState | undefined {
  if (boundary?.kind === "loading") return { state: "loading" };
  if (boundary?.kind !== "error") return undefined;
  return { state: "error", message: copy.errorMessage(boundary.error), retryLabel: copy.retryLabel, onRetry };
}
