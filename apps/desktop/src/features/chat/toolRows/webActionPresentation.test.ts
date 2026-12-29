import { expect, it, vi } from "bun:test";
import { ToolPresentationKind } from "@/api";
import { committed } from "@/test-support/transcript-window";
import { resolveToolPresentation, type ToolPresentationStrings } from "./toolPresentation";
import type { TranscriptCommittedTool, TranscriptToolSlotItem } from "./toolSlotTypes";

type ToolInit = Extract<Parameters<typeof committed>[1], { case: "tool" }>["value"];

function fixture(
  action: NonNullable<NonNullable<ToolInit["webSearch"]>["action"]>,
  toolName = "web_search",
  family = ToolPresentationKind.WEB_SEARCH,
) {
  const raw = committed(1, {
    case: "tool",
    value: {
      toolName,
      toolCallId: "web-activity",
      presentation: { presentation: family, renderBehavior: ToolPresentationKind.DEFAULT },
      webSearch: { action },
    },
  });
  const item: TranscriptToolSlotItem = { kind: "committed", locator: raw.locator, tool: raw.row.value };
  const meta = raw.row.value.presentation;
  if (meta === undefined) throw new Error("Expected tool presentation.");
  const strings = {
    backgrounded: "backgrounded",
    editFailed: "edit-failed",
    exitCode: String,
    moreLines: String,
    patchFailed: "patch-failed",
    searchedWeb: vi.fn((query: string) => query),
    openedWebPage: vi.fn((url: string) => url),
    foundInWebPage: vi.fn((url: string, pattern: string) => JSON.stringify({ url, pattern })),
    webActivity: "web",
    searchingWeb: "pending-web-activity",
    sentToShell: String,
    polledShell: String,
    input: "input label",
    output: "output label",
    viewedImage: (path: string) => path,
    formatPath: (path: string) => path,
  };
  return { item, strings, meta };
}

it.each([
  ["provider-display-name", ToolPresentationKind.WEB_SEARCH, "web-search"],
  ["web_search", ToolPresentationKind.DEFAULT, "generic"],
  ["ordinary-tool", ToolPresentationKind.DEFAULT, "generic"],
] as const)("selects the supplied family for %s", (name, family, expected) => {
  const { item, strings } = fixture({ case: "search", value: { queries: [] } }, name, family);
  expect(resolveToolPresentation(item, strings).kind).toBe(expected);
});

function webPresentation(item: TranscriptToolSlotItem, strings: ToolPresentationStrings) {
  const presentation = resolveToolPresentation(item, strings);
  if (presentation.kind !== "web-search") throw new Error("Expected web activity presentation");
  return presentation;
}

it("labels a page opening with its actual destination rather than a search query", () => {
  const url = "https://github.com/respawn-llc/kent/pull/1023";
  const { item, strings } = fixture({ case: "openPage", value: { url } });
  const result = webPresentation(item, strings);
  expect(result.compact).toBe(url);
  expect(strings.searchedWeb).not.toHaveBeenCalled();
});

it("uses the completed search queries even when the start had no query metadata", () => {
  const queries = ["native recording timeline", "AVAssetWriter timestamps"];
  const { item, strings } = fixture({ case: "search", value: { queries } });
  const result = webPresentation(item, strings);
  expect(result.compact).toBe(queries.join("; "));
});

it("keeps page text matching distinct from a web query", () => {
  const url = "https://example.com/reference";
  const pattern = "sample timestamps";
  const { item, strings } = fixture({ case: "findInPage", value: { url, pattern } });
  const result = webPresentation(item, strings);
  if (result.compact === null) throw new Error("Missing web activity summary");
  expect(JSON.parse(result.compact)).toEqual({ url, pattern });
  expect(strings.searchedWeb).not.toHaveBeenCalled();
});

it("does not claim a query while a native web action is still unknown", () => {
  const { strings, meta } = fixture({ case: "search", value: { queries: [] } });
  const result = webPresentation(
    {
      kind: "call",
      activity: "active",
      tool: running(meta),
    },
    strings,
  );
  expect(result.compact).toBe(strings.searchingWeb);
  expect(strings.searchedWeb).not.toHaveBeenCalled();
});

it("shows the supplied target while a web action runs", () => {
  const { strings, meta } = fixture({ case: "search", value: { queries: [] } });
  const target = "https://example.com/reference";
  const result = webPresentation(
    {
      kind: "call",
      activity: "active",
      tool: running({ ...meta, command: target }),
    },
    strings,
  );
  expect(result.compact).toBe(target);
});

function running(presentation: NonNullable<TranscriptCommittedTool["presentation"]>) {
  return committed(1, {
    case: "toolCall",
    value: { stepId: "step", toolCallId: "web-activity", toolName: "web_search", presentation },
  }).row.value;
}
