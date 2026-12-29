import {
  ToolPresentationKind,
  ToolRenderKind,
  ToolShellDialect,
  ViewedImageKind,
  type PatchFileChangeValid,
  type ToolPresentationValid,
} from "@/api";
import type { TranscriptDisclosureIconTone } from "@/ui";
import type { TranscriptCommittedTool, TranscriptToolSlotItem } from "./toolSlotTypes";

type ToolMeta = ToolPresentationValid;
type ChatToolIdentityKind = "edit" | "patch" | "shell-command" | "shell-input" | "view-image";
type ChatToolIdentity = Readonly<{
  kind: ChatToolIdentityKind;
}>;
export type PatchChangedFile = Readonly<PatchFileChangeValid>;
type CommittedTool = TranscriptCommittedTool;
type ResolutionContext = Readonly<{
  committed: CommittedTool | undefined;
  input: string | undefined;
  item: TranscriptToolSlotItem;
  meta: ToolMeta | null | undefined;
  output: string | undefined;
  tool: TranscriptToolSlotItem["tool"];
}>;

export type ToolPresentation =
  | Readonly<{
      kind: "generic";
      body: readonly ToolTextSection[];
      compact: string | null;
      copyPayload?: string | undefined;
      icon: "wrench" | "broom-sparkles";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
      status?: string | undefined;
    }>
  | Readonly<{
      kind: "shell-command";
      command: string | null;
      commandLanguage?: string | undefined;
      compact: string | null;
      copyPayload?: string | undefined;
      exitCode?: number | undefined;
      icon: "terminal";
      iconTone: TranscriptDisclosureIconTone;
      output?: string | undefined;
      outputLanguage?: string | undefined;
      running: boolean;
      status?: string | undefined;
    }>
  | Readonly<{
      kind: "shell-input";
      body: readonly ToolTextSection[];
      compact: string | null;
      copyPayload?: string | undefined;
      icon: "terminal";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
      status?: string | undefined;
    }>
  | Readonly<{
      kind: "view-image";
      body: readonly ToolTextSection[];
      compact: string;
      path: string;
      outcome: "running" | "pending" | "failed" | "raster" | "pdf";
      icon: "image";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
      status?: string | undefined;
    }>
  | Readonly<{
      kind: "web-search";
      compact: string | null;
      detail: CommittedTool["webSearch"];
      failure: string | undefined;
      icon: "globe";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
    }>
  | Readonly<{
      kind: "patch-changes";
      diagnostic?: string | undefined;
      files: readonly PatchChangedFile[];
      icon: "pen-line";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
    }>
  | Readonly<{
      kind: "patch-invalid-input";
      compact: string;
      detail?: string | undefined;
      icon: "pen-line";
      iconTone: TranscriptDisclosureIconTone;
      running: boolean;
    }>;

export type ToolTextSection = Readonly<{
  content: string;
  id: "input" | "output";
  label?: string;
}> &
  (Readonly<{ kind: "plain" }> | Readonly<{ kind: "source"; languageHint: string }>);

export type ToolPresentationStrings = Readonly<{
  backgrounded: string;
  editFailed: string;
  exitCode(code: number): string;
  moreLines(count: number): string;
  patchFailed: string;
  searchedWeb(query: string): string;
  openedWebPage(url: string): string;
  foundInWebPage(url: string, pattern: string): string;
  webActivity: string;
  searchingWeb: string;
  sentToShell(id: bigint, input: string): string;
  polledShell(id: bigint, ms: bigint): string;
  input: string;
  output: string;
  viewedImage(path: string): string;
  formatPath(path: string): string;
}>;

const chatToolIdentities = new Map<string, ChatToolIdentity>([
  ...aliases("shell-command", [
    "exec_command",
    "shell",
    "bash",
    "exec",
    "run_command",
    "run-command",
    "runCommand",
    "shell_command",
    "shell-command",
    "shellCommand",
    "run_shell",
    "run-shell",
    "runShell",
    "bash_command",
    "bash-command",
    "bashCommand",
    "exec-command",
    "execCommand",
  ]),
  ...aliases("shell-input", ["write_stdin", "write-stdin", "writeStdin"]),
  ...aliases("view-image", [
    "view_image",
    "view-image",
    "viewImage",
    "read_image",
    "read-image",
    "readImage",
    "open_image",
    "open-image",
    "openImage",
    "inspect_image",
    "inspect-image",
    "inspectImage",
    "vision",
    "read_pdf",
    "read-pdf",
    "readPdf",
    "open_pdf",
    "open-pdf",
    "openPdf",
    "inspect_pdf",
    "inspect-pdf",
    "inspectPdf",
  ]),
  ...aliases("patch", ["patch", "apply_patch", "apply-patch", "applyPatch"]),
  ...aliases("edit", [
    "edit",
    "replace",
    "write",
    "edit_file",
    "edit-file",
    "editFile",
    "str_replace_editor",
    "str-replace-editor",
    "strReplaceEditor",
    "string_replace",
    "string-replace",
    "stringReplace",
    "replace_text",
    "replace-text",
    "replaceText",
  ]),
]);

function aliases(
  kind: ChatToolIdentityKind,
  names: readonly string[],
): readonly (readonly [string, ChatToolIdentity])[] {
  return names.map((name) => [name, { kind }] as const);
}

function resolveChatToolIdentity(name: string | undefined): ChatToolIdentity | undefined {
  return name === undefined ? undefined : chatToolIdentities.get(name);
}

export function resolveToolPresentation(
  item: TranscriptToolSlotItem,
  strings: ToolPresentationStrings,
): ToolPresentation {
  const context = resolutionContext(item);
  if (context.meta?.presentation === ToolPresentationKind.WEB_SEARCH) {
    return resolveWebSearch(context, strings);
  }
  const identity = resolveChatToolIdentity(context.tool.toolName);
  if (context.meta?.patchPresentation != null) {
    return resolvePatch(context, strings, identity);
  }
  return resolveToolWithoutPatchPresentation(context, strings, identity);
}

function resolveToolWithoutPatchPresentation(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
  identity: ChatToolIdentity | undefined,
): ToolPresentation {
  if (identity?.kind === "patch" || identity?.kind === "edit") {
    return resolveGeneric(context);
  }
  return resolveNonPatchTool(context, strings, identity?.kind);
}

function resolveNonPatchTool(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
  kind: Exclude<ChatToolIdentityKind, "edit" | "patch"> | undefined,
): ToolPresentation {
  switch (kind) {
    case "view-image":
      return resolveViewImage(context, strings) ?? { ...resolveGeneric(context), copyPayload: undefined };
    case "shell-input":
      return resolveShellInput(context, strings);
    case "shell-command":
      return resolveShellCommand(context, strings);
    case undefined:
      return usesShellPresentation(context.meta)
        ? resolveShellCommand(context, strings)
        : resolveGeneric(context);
  }
}

function resolvePatch(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
  identity: ChatToolIdentity | undefined,
): Extract<
  ToolPresentation,
  Readonly<{ kind: "patch-changes" }> | Readonly<{ kind: "patch-invalid-input" }>
> {
  const presentation = context.meta?.patchPresentation;
  if (presentation === undefined) {
    throw new Error("Patch/Edit row requires typed presentation");
  }
  const branch = presentation.presentation;
  const diagnostic = context.committed?.isError === true ? context.output : undefined;
  switch (branch.case) {
    case "changes":
      return {
        kind: "patch-changes",
        diagnostic,
        files: branch.value.files,
        icon: "pen-line",
        iconTone: toolIconTone(context.item, context.meta),
        running: toolIsRunning(context.item),
      };
    case "invalidInput":
      return {
        kind: "patch-invalid-input",
        compact: identity?.kind === "edit" ? strings.editFailed : strings.patchFailed,
        detail: invalidPatchInputDetail(branch.value.inputDetail, diagnostic),
        icon: "pen-line",
        iconTone: toolIconTone(context.item, context.meta),
        running: toolIsRunning(context.item),
      };
    case undefined:
      throw new Error("Patch presentation is missing.");
  }
}

function invalidPatchInputDetail(input: string, diagnostic: string | undefined): string | undefined {
  const inputSection = rawSection(input);
  if (inputSection === undefined) return diagnostic;
  if (diagnostic === undefined) return inputSection;
  return `${inputSection}\n\n${diagnostic}`;
}

function resolutionContext(item: TranscriptToolSlotItem): ResolutionContext {
  const tool = item.tool;
  const meta = tool.presentation;
  const committed = item.kind === "committed" ? item.tool : undefined;
  return {
    committed,
    input: meaningful(meta?.command) ?? meaningful(meta?.compactText),
    item,
    meta,
    output: rawSection(committed?.text),
    tool,
  };
}

function resolveWebSearch(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
): Extract<ToolPresentation, Readonly<{ kind: "web-search" }>> {
  const detail = context.committed?.webSearch;
  const running = toolIsRunning(context.item);
  return {
    kind: "web-search",
    compact: running ? (context.input ?? strings.searchingWeb) : webActionSummary(detail, strings),
    detail,
    failure: context.committed?.isError ? context.output : undefined,
    icon: "globe",
    iconTone: toolIconTone(context.item, context.meta),
    running,
  };
}

function webActionSummary(detail: CommittedTool["webSearch"], strings: ToolPresentationStrings): string {
  const action = detail?.action;
  switch (action?.case) {
    case "search":
      return action.value.queries.length === 0
        ? strings.webActivity
        : strings.searchedWeb(action.value.queries.join("; "));
    case "openPage":
      return action.value.url === undefined ? strings.webActivity : strings.openedWebPage(action.value.url);
    case "findInPage":
      return action.value.url === undefined || action.value.pattern === undefined
        ? strings.webActivity
        : strings.foundInWebPage(action.value.url, action.value.pattern);
    case undefined:
      return strings.webActivity;
  }
}

function resolveViewImage(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
): Extract<ToolPresentation, Readonly<{ kind: "view-image" }>> | undefined {
  if (context.meta?.renderHint?.kind !== ToolRenderKind.PLAIN) return undefined;
  const imagePath = meaningful(context.meta.renderHint.path);
  if (imagePath === undefined) return undefined;
  if (context.committed?.isError === false && context.committed.viewedImageKind === undefined)
    return undefined;
  const outcome = viewImageOutcome(context);
  const displayInput = strings.viewedImage(strings.formatPath(imagePath));
  return {
    kind: "view-image",
    body: textSections(displayInput, context.output),
    compact: displayInput,
    path: imagePath,
    outcome,
    icon: "image",
    iconTone: toolIconTone(context.item, context.meta),
    running: toolIsRunning(context.item),
  };
}

function viewImageOutcome(
  context: ResolutionContext,
): Extract<ToolPresentation, { kind: "view-image" }>["outcome"] {
  if (context.item.kind === "call") return toolIsRunning(context.item) ? "running" : "pending";
  if (context.item.tool.isError) return "failed";
  return context.item.tool.viewedImageKind === ViewedImageKind.PDF ? "pdf" : "raster";
}

function resolveShellInput(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
): Extract<ToolPresentation, Readonly<{ kind: "shell-input" }>> {
  const { shellSessionId, shellInput, shellPollMs } = context.meta ?? {};
  const compact =
    shellSessionId !== undefined && shellInput !== undefined
      ? strings.sentToShell(shellSessionId, shellInput)
      : shellSessionId !== undefined && shellPollMs !== undefined
        ? strings.polledShell(shellSessionId, shellPollMs)
        : (meaningful(context.meta?.compactText) ?? context.input ?? context.tool.toolName ?? null);
  return {
    kind: "shell-input",
    body: textSections(shellInput, context.output, {
      input: strings.input,
      output: strings.output,
    }),
    compact,
    copyPayload: buildToolCopyPayload("output-only", undefined, context.committed?.text),
    icon: "terminal",
    iconTone: toolIconTone(context.item, context.meta),
    running: toolIsRunning(context.item),
    status: meaningful(context.meta?.inlineMeta),
  };
}

function resolveShellCommand(
  context: ResolutionContext,
  strings: ToolPresentationStrings,
): Extract<ToolPresentation, Readonly<{ kind: "shell-command" }>> {
  const shellCommand = meaningful(context.meta?.command) ?? meaningful(context.meta?.compactText);
  const shellExitCode = shellStatusCode(context.meta);
  const shellFailed = shellExitCode !== undefined && shellExitCode !== 0;
  const command = shellCommand ?? context.tool.toolName ?? null;
  return {
    kind: "shell-command",
    command,
    commandLanguage: shellCommandLanguage(context.meta),
    compact: command === null ? null : firstAuthoredLine(command),
    copyPayload: buildToolCopyPayload("input-output", shellCommand, context.committed?.text),
    exitCode: shellFailed ? shellExitCode : undefined,
    icon: "terminal",
    iconTone: toolIconTone(context.item, context.meta, shellFailed),
    output: context.output,
    outputLanguage: sourceResultLanguage(context.meta),
    running: toolIsRunning(context.item),
    status: shellStatus(command ?? undefined, context.meta, strings),
  };
}

function resolveGeneric(
  context: ResolutionContext,
): Extract<ToolPresentation, Readonly<{ kind: "generic" }>> {
  const compactInput =
    meaningful(context.meta?.compactText) ?? context.input ?? meaningful(context.committed?.condensedText);
  const compactResult = meaningful(context.committed?.resultSummary);
  return {
    kind: "generic",
    body: genericTextSections(context.input, context.output, context.meta),
    compact: compactInput ?? compactResult ?? context.tool.toolName ?? null,
    copyPayload: buildToolCopyPayload("input-output", context.input, context.committed?.text),
    icon: context.tool.toolName === "trigger_handoff" ? "broom-sparkles" : "wrench",
    iconTone: toolIconTone(context.item, context.meta),
    running: toolIsRunning(context.item),
    status: genericStatus(context, compactInput, compactResult),
  };
}

function genericStatus(
  context: ResolutionContext,
  compactInput: string | undefined,
  compactResult: string | undefined,
): string | undefined {
  const inlineMeta = meaningful(context.meta?.inlineMeta);
  if (context.item.kind === "call" || compactInput === undefined) return inlineMeta;
  return compactResult ?? inlineMeta;
}

function usesShellPresentation(meta: ToolMeta | null | undefined): boolean {
  return (
    meta?.presentation === ToolPresentationKind.SHELL ||
    meta?.renderBehavior === ToolPresentationKind.SHELL ||
    meta?.isShell === true
  );
}

function shellStatusCode(meta: ToolMeta | null | undefined): number | undefined {
  return meta?.shellExitCode === undefined ? undefined : Number(meta.shellExitCode);
}

function shellStatus(
  command: string | undefined,
  meta: ToolMeta | null | undefined,
  strings: ToolPresentationStrings,
): string | undefined {
  const parts: string[] = [];
  const continuationCount = authoredLineBreakCount(command);
  if (continuationCount > 0) parts.push(strings.moreLines(continuationCount));
  if (meta?.movedToBackground === true) parts.push(strings.backgrounded);
  const exitCode = shellStatusCode(meta);
  if (exitCode !== undefined && exitCode !== 0) parts.push(strings.exitCode(exitCode));
  return parts.length === 0 ? undefined : parts.join(" · ");
}

function firstAuthoredLine(value: string): string {
  const end = firstLineBreakOffset(value);
  return end === undefined ? value : value.slice(0, end);
}

function authoredLineBreakCount(value: string | undefined): number {
  if (value === undefined) return 0;
  let count = 0;
  for (let index = 0; index < value.length; index += 1) {
    if (value[index] === "\n") {
      count += 1;
    } else if (value[index] === "\r") {
      count += 1;
      if (value[index + 1] === "\n") index += 1;
    }
  }
  return count;
}

function firstLineBreakOffset(value: string): number | undefined {
  for (let index = 0; index < value.length; index += 1) {
    if (value[index] === "\n" || value[index] === "\r") return index;
  }
  return undefined;
}

type CopyPolicy = "input-output" | "output-only";

function buildToolCopyPayload(
  policy: CopyPolicy,
  input: string | undefined,
  output: string | null | undefined,
): string | undefined {
  const outputSection = rawSection(output);
  if (policy === "output-only") return outputSection;
  const inputSection = rawSection(input);
  if (inputSection === undefined) return outputSection;
  if (outputSection === undefined) return inputSection;
  return `${inputSection}\n\n${outputSection}`;
}

function rawSection(value: string | null | undefined): string | undefined {
  return value === undefined || value === null || value.length === 0 ? undefined : value;
}

function shellCommandLanguage(meta: ToolMeta | null | undefined): string | undefined {
  if (meta?.renderHint?.kind !== ToolRenderKind.SHELL) return undefined;
  switch (meta.renderHint.shellDialect) {
    case ToolShellDialect.POSIX:
      return "bash";
    case ToolShellDialect.POWER_SHELL:
      return "powershell";
    case ToolShellDialect.WINDOWS_COMMAND:
      return "batch";
    case ToolShellDialect.UNSPECIFIED:
    case undefined:
      return undefined;
  }
}

function sourceResultLanguage(meta: ToolMeta | null | undefined): string | undefined {
  return meta?.renderHint?.kind === ToolRenderKind.SOURCE ? meta.renderHint.path : undefined;
}

function toolIsRunning(item: TranscriptToolSlotItem): boolean {
  return item.kind === "call" && item.activity === "active";
}

function toolIconTone(
  item: TranscriptToolSlotItem,
  meta: ToolMeta | null | undefined,
  shellFailed = false,
): TranscriptDisclosureIconTone {
  if (item.kind === "call") return "neutral";
  if (item.tool.isError || shellFailed) return "error";
  if (meta?.movedToBackground === true) return "neutral";
  if (meta?.rawOutputRequested === true) return "warning";
  return "success";
}

function textSections(
  input?: string,
  output?: string,
  sectionLabels?: Readonly<Record<"input" | "output", string>>,
): readonly ToolTextSection[] {
  const sections: ToolTextSection[] = [];
  if (input !== undefined) {
    const label = sectionLabels?.input;
    sections.push({
      content: input,
      id: "input",
      kind: "plain",
      ...(label === undefined ? {} : { label }),
    });
  }
  if (output !== undefined) {
    const label = sectionLabels?.output;
    sections.push({
      content: output,
      id: "output",
      kind: "plain",
      ...(label === undefined ? {} : { label }),
    });
  }
  return sections;
}

function genericTextSections(
  input: string | undefined,
  output: string | undefined,
  meta: ToolMeta | null | undefined,
): readonly ToolTextSection[] {
  const sections = textSections(input);
  if (output === undefined) return sections;
  const path = sourceResultLanguage(meta);
  return [
    ...sections,
    path === undefined
      ? { content: output, id: "output", kind: "plain" }
      : { content: output, id: "output", kind: "source", languageHint: path },
  ];
}

function meaningful(value: string | null | undefined): string | undefined {
  return value === undefined || value === null || value.trim().length === 0 ? undefined : value;
}
