import { ContractError } from "@/api";

import {
  committedItem,
  locatorKey,
  type TranscriptProvisionalItem,
  type TranscriptRenderItem,
} from "./renderSlots";
import { mergeRows, residentRows } from "./segments";
import { includesTranscriptItem, type TranscriptSelection } from "./selection";
import { toolDisplay } from "./toolDisplay";
import type { CommittedRow, Hydration, ResidentSegments, TranscriptLiveFact } from "./types";

type Reasoning = Hydration["ActiveReasoningTraces"][number];

function reasoningKey(stepID: string, identity: Reasoning["Identity"]): string {
  const provider = identity.Provider;
  const kent = identity.Kent;
  return provider != null
    ? JSON.stringify(["reasoning", stepID, "provider", provider.ItemID, provider.SummaryIndex])
    : JSON.stringify(["reasoning", stepID, "kent", kent]);
}

function assistantKey(streamID: string): string {
  return JSON.stringify(["assistant", streamID]);
}

function toolKey(toolCallID: string): string {
  return JSON.stringify(["tool", toolCallID]);
}

export function committedCorrelation(row: CommittedRow): string | null {
  const item = committedItem(row);
  switch (item.kind) {
    case "assistant":
      return item.value.StreamID != null ? assistantKey(item.value.StreamID) : null;
    case "tool":
      return item.value.ToolCallID === null ? null : toolKey(item.value.ToolCallID);
    case "tool_call":
      return toolKey(item.value.Call.ToolCallID);
    case "reasoning_trace":
      return item.value.ProvisionalIdentity != null
        ? reasoningKey(item.value.StepID, item.value.ProvisionalIdentity)
        : null;
    case "user":
    case "notice":
    case "reviewer_feedback":
    case "reviewer_error":
      return null;
  }
}

function assistant(value: Hydration["ActiveAssistants"][number]): TranscriptProvisionalItem {
  return { kind: "assistant", state: "live", key: assistantKey(value.StreamID), value };
}

function tool(value: Hydration["InFlightTools"][number]): TranscriptProvisionalItem {
  return {
    kind: "tool",
    state: "live",
    key: toolKey(value.ToolCallID),
    value,
    display: toolDisplay(value.Presentation),
  };
}

function reasoning(value: Reasoning): TranscriptProvisionalItem {
  return { kind: "reasoning_trace", state: "live", key: reasoningKey(value.StepID, value.Identity), value };
}

export function hydratedLive(hydration: Hydration): readonly TranscriptProvisionalItem[] {
  const items = [
    ...hydration.ActiveReasoningTraces.map(reasoning),
    ...hydration.ActiveAssistants.map(assistant),
    ...hydration.InFlightTools.map(tool),
  ];
  if (new Set(items.map((item) => item.key)).size !== items.length) {
    throw new ContractError("Hydration contains duplicate live correlations.");
  }
  return orderProviderItems(items);
}

export function reduceLive(
  items: readonly TranscriptProvisionalItem[],
  fact: Exclude<TranscriptLiveFact, { kind: "thinking_status_update" }>,
): readonly TranscriptProvisionalItem[] {
  let next: TranscriptProvisionalItem;
  switch (fact.kind) {
    case "assistant_delta":
      next = appendAssistantDelta(items, fact.payload);
      break;
    case "assistant_source_complete":
      next = assistant(fact.payload);
      break;
    case "tool_start":
      next = tool(fact.payload);
      break;
    case "reasoning_trace_update":
      next = reasoning(fact.payload);
      break;
    case "assistant_stream_abort":
      return items.filter((item) => item.key !== assistantKey(fact.payload.StreamID));
    case "tool_abort":
      return items.filter((item) => item.key !== toolKey(fact.payload.ToolCallID));
    case "reasoning_trace_reset":
      return items.filter(
        (item) => item.kind !== "reasoning_trace" || item.value.StepID !== fact.payload.StepID,
      );
    case "step_state":
      return fact.payload.Lifecycle === "finished"
        ? items.filter((item) => item.value.StepID !== fact.payload.StepID)
        : items;
  }
  return updateLiveItem(items, next);
}

function appendAssistantDelta(
  items: readonly TranscriptProvisionalItem[],
  payload: Extract<TranscriptLiveFact, { kind: "assistant_delta" }>["payload"],
): TranscriptProvisionalItem {
  const { Delta, ...facts } = payload;
  const previous = items.find((item) => item.key === assistantKey(facts.StreamID));
  if (previous !== undefined && (previous.kind !== "assistant" || previous.value.StepID !== facts.StepID)) {
    throw new ContractError("Assistant delta does not match the live stream facts.");
  }
  if (previous?.value.SourceState === "complete") {
    throw new ContractError("Completed assistant source received more deltas.");
  }
  return assistant({ ...facts, Text: (previous?.value.Text ?? "") + Delta, SourceState: "streaming" });
}

function updateLiveItem(
  items: readonly TranscriptProvisionalItem[],
  next: TranscriptProvisionalItem,
): readonly TranscriptProvisionalItem[] {
  const previous = items.find((item) => item.key === next.key);
  if (previous === undefined) return orderProviderItems([...items, next]);
  if (previous.value.StepID !== next.value.StepID) {
    throw new ContractError("Live correlation changed its owning Step.");
  }
  return items.map((item) => (item.key === next.key ? next : item));
}

function orderProviderItems(
  items: readonly TranscriptProvisionalItem[],
): readonly TranscriptProvisionalItem[] {
  return [...items].sort((a, b) => {
    if (a.value.StepID !== b.value.StepID) return 0;
    const left = a.value.OutputIndex;
    const right = b.value.OutputIndex;
    if (left === undefined) return right === undefined ? 0 : -1;
    return right === undefined ? 1 : left - right;
  });
}

/** Presentation identity is retained only for resident rows and current provisional correlations. */
export function present(
  {
    segments,
    pool,
    provisional,
    showLive,
    selection,
  }: Readonly<{
    segments: ResidentSegments;
    pool: readonly CommittedRow[];
    provisional: readonly TranscriptProvisionalItem[];
    showLive: boolean;
    selection: TranscriptSelection;
  }>,
  previous: readonly TranscriptRenderItem[],
  admitted: readonly CommittedRow[] = [],
): Readonly<{ items: readonly TranscriptRenderItem[]; provisional: readonly TranscriptProvisionalItem[] }> {
  const rows = showLive ? mergeRows(residentRows(segments), pool) : residentRows(segments);
  const liveKeys = new Set(provisional.map((item) => item.key));
  const promotions = new Map<string, string>();
  const committedCorrelations = new Set<string>();
  const represented = new Set<string>();
  for (const row of [...rows, ...pool, ...admitted]) {
    const key = committedCorrelation(row);
    if (key === null) continue;
    represented.add(key);
    if (row.Kind !== "tool_call") committedCorrelations.add(key);
    if (liveKeys.has(key)) promotions.set(locatorKey(row), key);
  }
  const remaining = provisional.filter((item) => !committedCorrelations.has(item.key));
  const activities = new Map(
    remaining.flatMap((item) => (item.kind === "tool" ? [[item.key, item.value] as const] : [])),
  );
  const items: TranscriptRenderItem[] = rows
    .map(projectCommittedRows(previous, promotions, activities))
    .filter((item): item is TranscriptRenderItem & { state: "committed" } =>
      includesTranscriptItem(selection, item),
    );
  if (showLive)
    items.push(
      ...remaining.filter(
        (item): item is TranscriptRenderItem & { state: "live" } =>
          !represented.has(item.key) && includesTranscriptItem(selection, item),
      ),
    );
  if (new Set(items.map((item) => item.key)).size !== items.length) {
    throw new ContractError("Transcript rows compete for one live presentation identity.");
  }
  return { items, provisional: remaining };
}

function projectCommittedRows(
  previous: readonly TranscriptRenderItem[],
  promotions: ReadonlyMap<string, string>,
  activities: ReadonlyMap<string, Extract<TranscriptProvisionalItem, { kind: "tool" }>["value"]>,
) {
  const priorItems = new Map(
    previous.flatMap((item) => ("row" in item ? [[locatorKey(item.row), item] as const] : [])),
  );
  return (row: CommittedRow) => {
    const locator = locatorKey(row);
    const prior = priorItems.get(locator);
    const activity =
      row.ToolCall === null ? null : (activities.get(toolKey(row.ToolCall.ToolCallID)) ?? null);
    // Keep unchanged history renderable by reference as new work arrives at the tail.
    if (prior?.row === row && (prior.kind !== "tool_call" || prior.value.Activity === activity)) {
      return prior;
    }
    return committedItem(row, prior?.key ?? promotions.get(locator), activity);
  };
}
