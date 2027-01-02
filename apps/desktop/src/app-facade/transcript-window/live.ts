import { ContractError } from "@/api";

import {
  committedItem,
  locatorKey,
  type TranscriptProvisionalItem,
  type TranscriptRenderItem,
} from "./renderSlots";
import { mergeRows, residentRows } from "./segments";
import { includesTranscriptItem, type TranscriptSelection } from "./selection";
import type { CommittedRow, Hydration, ResidentSegments, TranscriptLiveFact } from "./types";

type Reasoning = Hydration["ActiveReasoningTraces"][number];

function reasoningKey(stepID: string, identity: Reasoning["Identity"]): string {
  const branch = identity.identity;
  switch (branch.case) {
    case "provider":
      return JSON.stringify([
        "reasoning",
        stepID,
        "provider",
        branch.value.itemId,
        String(branch.value.summaryIndex),
      ]);
    case "kentTraceId":
      return JSON.stringify(["reasoning", stepID, "kent", branch.value]);
    case undefined:
      throw new ContractError("Reasoning trace identity is missing.");
  }
}

function assistantKey(streamID: string): string {
  return JSON.stringify(["assistant", streamID]);
}

function toolKey(toolCallID: string): string {
  return JSON.stringify(["tool", toolCallID]);
}

export function committedCorrelation(row: CommittedRow): string | null {
  const branch = row.row;
  switch (branch.case) {
    case "assistant":
      return branch.value.streamId === undefined ? null : assistantKey(branch.value.streamId);
    case "tool":
      return branch.value.toolCallId === undefined ? null : toolKey(branch.value.toolCallId);
    case "toolCall":
      return toolKey(branch.value.toolCallId);
    case "reasoningTrace":
      return branch.value.provisionalIdentity !== undefined
        ? reasoningKey(branch.value.stepId, branch.value.provisionalIdentity)
        : null;
    case "user":
    case "notice":
    case "reviewerFeedback":
    case "reviewerError":
      return null;
  }
}

function assistant(value: Hydration["ActiveAssistants"][number]): TranscriptProvisionalItem {
  return { kind: "assistant", state: "live", key: assistantKey(value.StreamID), value };
}

function tool(value: Hydration["InFlightTools"][number]): TranscriptProvisionalItem {
  return { kind: "tool", state: "live", key: toolKey(value.toolCallId), value };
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
      return items.filter((item) => liveStep(item) !== fact.payload.stepId);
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
  if (liveStep(previous) !== liveStep(next)) {
    throw new ContractError("Live correlation changed its owning Step.");
  }
  return items.map((item) => (item.key === next.key ? next : item));
}

function orderProviderItems(
  items: readonly TranscriptProvisionalItem[],
): readonly TranscriptProvisionalItem[] {
  return [...items].sort((a, b) => {
    if (liveStep(a) !== liveStep(b)) return 0;
    const left = liveOutputIndex(a);
    const right = liveOutputIndex(b);
    if (left === undefined) return right === undefined ? 0 : -1;
    return right === undefined ? 1 : left - right;
  });
}

function liveStep(item: TranscriptProvisionalItem): string {
  return item.kind === "tool" ? item.value.stepId : item.value.StepID;
}

function liveOutputIndex(item: TranscriptProvisionalItem): number | undefined {
  if (item.kind !== "tool") return item.value.OutputIndex;
  return item.value.outputIndex === undefined ? undefined : Number(item.value.outputIndex);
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
    if (row.row.case !== "toolCall") committedCorrelations.add(key);
    if (liveKeys.has(key)) promotions.set(locatorKey(row), key);
  }
  const remaining = provisional.filter((item) => !committedCorrelations.has(item.key));
  const activities = new Map(
    remaining.flatMap((item) => (item.kind === "tool" ? [[item.key, item.value] as const] : [])),
  );
  const items: TranscriptRenderItem[] = rows
    .map(projectCommittedRows(previous, promotions, activities))
    .filter((item) => includesTranscriptItem(selection, item));
  if (showLive)
    items.push(
      ...remaining.filter((item) => !represented.has(item.key) && includesTranscriptItem(selection, item)),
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
      row.row.case === "toolCall" ? (activities.get(toolKey(row.row.value.toolCallId)) ?? null) : null;
    // Keep unchanged history renderable by reference as new work arrives at the tail.
    if (prior?.row === row && (prior.kind !== "tool_call" || prior.value.Activity === activity)) {
      return prior;
    }
    return committedItem(row, prior?.key ?? promotions.get(locator), activity);
  };
}
