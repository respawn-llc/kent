import { createContext, useContext, useMemo, type ComponentProps, type MouseEvent } from "react";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";
import rehypeSanitize, { type Options as SanitizeOptions } from "rehype-sanitize";
import { defaultHandlers } from "remark-rehype";
import type { Data as UnifiedData, Plugin, Processor } from "unified";
import type remarkParse from "remark-parse";
import {
  Streamdown,
  defaultRehypePlugins,
  defaultUrlTransform,
  defaultComponents,
  type AnimateOptions,
  type Components,
  type CustomRendererProps,
  type ExtraProps,
  type PluginConfig,
} from "streamdown";

import { Checkbox } from "./radix/checkbox";
import { markdownLinkTarget } from "./markdownLinkTarget";
import { syntaxHighlightingLanguageHints } from "./syntaxHighlighting";
import { SyntaxHighlightedCode } from "./SyntaxHighlightedCode";
import { projectMarkdownText } from "./taskBodyMarkdownText";
import { markdownStreamingFence } from "./markdownStreamingFence";
import { MarkdownLinkContext, type MarkdownLinkActions } from "./MarkdownLinkContext";
import {
  markdownLocalFilesRemark,
  markdownLocalFilesRehype,
  markdownLocalFileForNode,
  type MarkdownLocalFiles,
} from "./markdownLocalFiles";
import "streamdown/styles.css";
import "./MarkdownText.css";
import "./StreamdownMarkdown.css";

// @streamdown/code@1.1.1 has a lossy unbounded token-result cache; Chat can
// re-evaluate a newer official highlighter when it adopts this seam.
export type SessionLinkSubmission =
  Readonly<{ kind: "url"; value: string; source: "raw" | "os" }> | Readonly<{ kind: "malformed" }>;

export type StaticMarkdownProps = Readonly<{
  disabled?: boolean;
  onSessionLink?: ((submission: SessionLinkSubmission) => void) | undefined;
  onTaskListChange?: (value: string) => void;
  taskListItemToggleLabel?: (checked: boolean) => string;
  value: string;
  localFiles?: MarkdownLocalFiles;
}>;
export type StreamingMarkdownProps = Readonly<{
  onSessionLink?: ((submission: SessionLinkSubmission) => void) | undefined;
  value: string;
  streaming?: boolean;
}>;
export type TaskBodyMarkdownProps = Readonly<{ value: string }>;

type MarkdownTaskListItemContextValue = Readonly<{
  onChange: StaticMarkdownProps["onTaskListChange"];
  sourceOffset: number | undefined;
  taskListItemToggleLabel: StaticMarkdownProps["taskListItemToggleLabel"];
  value: string;
  disabled: boolean;
}>;

const MarkdownTaskListItemContext = createContext<MarkdownTaskListItemContextValue | null>(null);
const LocalFilesContext = createContext<MarkdownLocalFiles | null>(null);
const MarkdownSessionLinkActionContext = createContext<StaticMarkdownProps["onSessionLink"]>(undefined);

const languageHints = syntaxHighlightingLanguageHints();
const linkSafety = { enabled: false };
const markdownPlugins = {
  renderers: [{ component: MarkdownHighlightedCode, language: languageHints }],
} satisfies PluginConfig;
const markdownRemarkPlugins = [[remarkGfm, {}], remarkBreaks] satisfies NonNullable<
  ComponentProps<typeof Streamdown>["remarkPlugins"]
>;
const streamdownSanitize = defaultRehypePlugins.sanitize;
const streamdownRaw = defaultRehypePlugins.raw;
if (streamdownRaw === undefined || !Array.isArray(streamdownSanitize)) {
  throw new Error("Streamdown must supply its raw HTML and sanitizer configuration.");
}
const streamdownSanitizeParameters: readonly unknown[] = streamdownSanitize.slice(1);
const markdownRehypePlugins = [
  streamdownRaw,
  [markdownSanitize, ...streamdownSanitizeParameters],
] satisfies NonNullable<ComponentProps<typeof Streamdown>["rehypePlugins"]>;
const markdownSessionLinkRehypePlugins = [
  streamdownRaw,
  [markdownSanitize, ...streamdownSanitizeParameters],
  bindSessionLinkProvenance,
] satisfies NonNullable<ComponentProps<typeof Streamdown>["rehypePlugins"]>;
const chatMarkdownRemarkPlugins = [
  ...markdownRemarkPlugins,
  captureRawSessionLinkDestinations,
] satisfies NonNullable<ComponentProps<typeof Streamdown>["remarkPlugins"]>;
const streamingRemarkPlugins = [...markdownRemarkPlugins, markdownStreamingFence];
const chatStreamingRemarkPlugins = [...chatMarkdownRemarkPlugins, markdownStreamingFence];
const outputRemarkPlugins = [...markdownRemarkPlugins, markdownLocalFilesRemark];
const outputRehypePlugins = [...markdownRehypePlugins, markdownLocalFilesRehype];
const chatOutputRemarkPlugins = [...chatMarkdownRemarkPlugins, markdownLocalFilesRemark];
const chatOutputRehypePlugins = [...markdownSessionLinkRehypePlugins, markdownLocalFilesRehype];
const markdownSessionLinkRemarkRehypeOptions = {
  handlers: {
    linkReference: captureSessionLinkReference,
  },
} satisfies NonNullable<ComponentProps<typeof Streamdown>["remarkRehypeOptions"]>;
const stockLinkReferenceHandler = defaultHandlers.linkReference;

type MarkdownPluginSet = Readonly<{
  remark: NonNullable<ComponentProps<typeof Streamdown>["remarkPlugins"]>;
  rehype: NonNullable<ComponentProps<typeof Streamdown>["rehypePlugins"]>;
  remarkRehypeOptions?: NonNullable<ComponentProps<typeof Streamdown>["remarkRehypeOptions"]>;
}>;

function markdownPluginSet(
  localFiles: boolean,
  sessionLinks: boolean,
  streaming: boolean,
): MarkdownPluginSet {
  if (sessionLinks && localFiles) {
    return {
      remark: chatOutputRemarkPlugins,
      rehype: chatOutputRehypePlugins,
      remarkRehypeOptions: markdownSessionLinkRemarkRehypeOptions,
    };
  }
  if (sessionLinks) {
    return {
      remark: streaming ? chatStreamingRemarkPlugins : chatMarkdownRemarkPlugins,
      rehype: markdownSessionLinkRehypePlugins,
      remarkRehypeOptions: markdownSessionLinkRemarkRehypeOptions,
    };
  }
  if (localFiles) {
    return { remark: outputRemarkPlugins, rehype: outputRehypePlugins };
  }
  return {
    remark: streaming ? streamingRemarkPlugins : markdownRemarkPlugins,
    rehype: markdownRehypePlugins,
  };
}

function markdownSanitize(options: SanitizeOptions) {
  return rehypeSanitize({
    ...options,
    protocols: {
      ...options.protocols,
      href: [...(options.protocols?.href ?? []), "file"],
    },
  });
}

type FromMarkdownExtensionEntry = NonNullable<UnifiedData["fromMarkdownExtensions"]>[number];
type FromMarkdownExtensionItem<Value> = Value extends readonly (infer Extension)[] ? Extension : Value;
type FromMarkdownExtension = FromMarkdownExtensionItem<FromMarkdownExtensionEntry>;
type FromMarkdownTokenHandler = NonNullable<FromMarkdownExtension["enter"]>[string];
type MarkdownToken = Parameters<FromMarkdownTokenHandler>[0];
type MarkdownCompileContext = ThisParameterType<FromMarkdownTokenHandler>;
type MarkdownRoot =
  typeof remarkParse extends Plugin<Parameters<typeof remarkParse>, string, infer Root> ? Root : never;
type HtmlRoot = Parameters<ReturnType<typeof rehypeSanitize>>[0];

interface MarkdownTreeNode {
  type: string;
  children?: readonly MarkdownTreeNode[] | undefined;
  identifier?: string | undefined;
  position?:
    | Readonly<{
        start: Readonly<{ offset?: number | undefined }>;
      }>
    | undefined;
  url?: string | undefined;
}

interface MarkdownSessionLinkState {
  destinationsByPosition: Map<number, string>;
}

const rawDestinationByNode = new WeakMap<object, string>();
const sessionLinkStatesByDocument = new WeakMap<object, MarkdownSessionLinkState>();
const sessionLinkDestinationsByNode = new WeakMap<object, string>();

const rawDestinationExtension: FromMarkdownExtension = {
  enter: {
    resourceDestinationString: captureRawDestination,
    definitionDestinationString: captureRawDestination,
    autolinkProtocol: captureRawAutolink,
  },
};

function captureRawSessionLinkDestinations(this: Processor): (tree: MarkdownRoot, file: object) => void {
  const extensions = this.data("fromMarkdownExtensions") ?? [];
  this.data("fromMarkdownExtensions", [...extensions, rawDestinationExtension]);
  return (tree: MarkdownRoot, file: object) => {
    const state: MarkdownSessionLinkState = { destinationsByPosition: new Map() };
    visitMarkdownTree(tree, (node) => {
      const sourceOffset = node.position?.start.offset;
      if (node.type !== "link" || sourceOffset === undefined) return;
      const rawDestination = rawDestinationByNode.get(node);
      if (rawDestination !== undefined && isSessionLinkCandidate(rawDestination, node.url)) {
        state.destinationsByPosition.set(sourceOffset, rawDestination);
      }
    });
    sessionLinkStatesByDocument.set(file, state);
  };
}

function rememberRawDestination(this: MarkdownCompileContext, token: MarkdownToken): void {
  const node = this.stack.at(-1);
  if (node !== undefined && (node.type === "link" || node.type === "definition")) {
    rawDestinationByNode.set(node, this.sliceSerialize(token));
  }
}

function captureRawDestination(this: MarkdownCompileContext, token: MarkdownToken): void {
  rememberRawDestination.call(this, token);
  this.buffer();
}

function captureRawAutolink(this: MarkdownCompileContext, token: MarkdownToken): void {
  rememberRawDestination.call(this, token);
  // Entry handlers are keyed by token type, so preserve their stock behavior here;
  // the paired exit handlers still perform their ordinary decoded URL assignment.
  const dataHandler = this.config.enter.data;
  if (dataHandler === undefined) throw new Error("Markdown parser has no stock data-entry handler.");
  dataHandler.call(this, token);
}

function captureSessionLinkReference(...args: Parameters<typeof stockLinkReferenceHandler>) {
  const [state, node] = args;
  const definition = state.definitionById.get(node.identifier.toUpperCase());
  const result = stockLinkReferenceHandler(state, node);
  const rawDestination = definition === undefined ? undefined : rawDestinationByNode.get(definition);
  const sourceOffset = node.position?.start.offset;
  const file = state.options.file;
  const sessionLinkState = file == null ? undefined : sessionLinkStatesByDocument.get(file);
  if (
    sessionLinkState !== undefined &&
    sourceOffset !== undefined &&
    rawDestination !== undefined &&
    isSessionLinkCandidate(rawDestination, definition?.url)
  ) {
    sessionLinkState.destinationsByPosition.set(sourceOffset, rawDestination);
  }
  return result;
}

function bindSessionLinkProvenance() {
  return (root: HtmlRoot, file: object) => {
    const state = sessionLinkStatesByDocument.get(file);
    if (state === undefined) return;
    const destinationsByPosition = state.destinationsByPosition;
    function bind(node: HtmlRoot | HtmlRoot["children"][number]): void {
      if (node.type === "element" && node.tagName === "a") {
        const sourceOffset = node.position?.start.offset;
        const destination = sourceOffset === undefined ? undefined : destinationsByPosition.get(sourceOffset);
        if (destination !== undefined) sessionLinkDestinationsByNode.set(node, destination);
      }
      if ("children" in node) for (const child of node.children) bind(child);
    }
    bind(root);
  };
}

function visitMarkdownTree(root: MarkdownTreeNode, visit: (node: MarkdownTreeNode) => void): void {
  visit(root);
  for (const child of root.children ?? []) visitMarkdownTree(child, visit);
}

function isSessionLinkCandidate(rawDestination: string | undefined, parsedDestination?: string): boolean {
  return (
    (rawDestination !== undefined && markdownLinkTarget(rawDestination)?.kind === "session") ||
    (parsedDestination !== undefined && markdownLinkTarget(parsedDestination)?.kind === "session")
  );
}

const markdownAnimation = {
  animation: "blurIn",
  duration: 50,
  easing: "ease",
  sep: "char",
  stagger: 13,
} satisfies AnimateOptions;
const richComponents = {
  a: MarkdownExternalLink,
  input: MarkdownTaskListCheckbox,
  li: MarkdownTaskListItem,
  p: "div",
  img: MarkdownImage,
} satisfies Pick<Components, "a" | "input" | "li" | "p" | "img">;
const outputComponents = { ...richComponents, p: MarkdownParagraph } satisfies Components;

export function StaticMarkdown({
  disabled = false,
  onSessionLink,
  onTaskListChange,
  taskListItemToggleLabel,
  value,
  localFiles,
}: StaticMarkdownProps) {
  return (
    <MarkdownCore
      animated={false}
      disabled={disabled}
      onSessionLink={onSessionLink}
      onChange={onTaskListChange}
      taskListItemToggleLabel={taskListItemToggleLabel}
      value={value}
      localFiles={localFiles}
    />
  );
}

export function StreamingMarkdown({ onSessionLink, value, streaming = true }: StreamingMarkdownProps) {
  return <MarkdownCore animated={streaming} onSessionLink={onSessionLink} value={value} />;
}

export function TaskBodyMarkdown({ value }: TaskBodyMarkdownProps) {
  return <span className="markdown-plain-text">{projectMarkdownText(value)}</span>;
}

function MarkdownCore({
  animated,
  disabled = false,
  onChange,
  onSessionLink,
  taskListItemToggleLabel,
  value,
  localFiles,
}: Readonly<{
  animated: boolean;
  disabled?: boolean;
  onSessionLink?: StaticMarkdownProps["onSessionLink"];
  onChange?: StaticMarkdownProps["onTaskListChange"];
  taskListItemToggleLabel?: StaticMarkdownProps["taskListItemToggleLabel"];
  value: string;
  localFiles?: MarkdownLocalFiles | undefined;
}>) {
  const interaction = useMemo(
    () => ({ disabled, onChange, taskListItemToggleLabel, value, sourceOffset: undefined }),
    [disabled, onChange, taskListItemToggleLabel, value],
  );
  const plugins = markdownPluginSet(localFiles !== undefined, onSessionLink !== undefined, animated);
  return (
    <MarkdownSessionLinkActionContext.Provider value={onSessionLink}>
      <MarkdownTaskListItemContext.Provider value={interaction}>
        <LocalFilesContext.Provider value={localFiles ?? null}>
          <Streamdown
            animated={animated ? markdownAnimation : false}
            className={`markdown-text${animated ? " markdown-text-streaming" : ""}`}
            components={localFiles === undefined ? richComponents : outputComponents}
            controls={false}
            isAnimating={animated}
            linkSafety={linkSafety}
            mode={animated ? "streaming" : "static"}
            plugins={markdownPlugins}
            remarkPlugins={plugins.remark}
            rehypePlugins={plugins.rehype}
            urlTransform={markdownUrlTransform}
            {...(plugins.remarkRehypeOptions === undefined
              ? {}
              : { remarkRehypeOptions: plugins.remarkRehypeOptions })}
            {...(onChange === undefined && localFiles === undefined
              ? {}
              : { parseMarkdownIntoBlocksFn: singleMarkdownBlock })}
          >
            {value}
          </Streamdown>
        </LocalFilesContext.Provider>
      </MarkdownTaskListItemContext.Provider>
    </MarkdownSessionLinkActionContext.Provider>
  );
}

const markdownUrlTransform: NonNullable<ComponentProps<typeof Streamdown>["urlTransform"]> = (
  url,
  key,
  node,
) => {
  if (node.tagName === "a" && key === "href") {
    const target = markdownLinkTarget(url);
    if (target?.kind === "session") return null;
    if (target !== undefined) return url;
  }
  return defaultUrlTransform(url, key, node);
};

function sessionLinkSubmission(
  node: ExtraProps["node"],
  enabled: boolean,
): SessionLinkSubmission | undefined {
  if (!enabled || node === undefined) return undefined;
  const destination = sessionLinkDestinationsByNode.get(node);
  return destination === undefined ? undefined : { kind: "url", source: "raw", value: destination };
}

type MarkdownAnchorTarget =
  NonNullable<ReturnType<typeof markdownLinkTarget>> | Readonly<{ kind: "session" }>;

function markdownTargetHasAction(
  target: MarkdownAnchorTarget,
  onSessionLink: StaticMarkdownProps["onSessionLink"],
  actions: MarkdownLinkActions,
): boolean {
  if (target.kind === "session") return onSessionLink !== undefined;
  return target.kind !== "file" || actions.openFile !== undefined;
}

function MarkdownExternalLink({ children, href, className, title, node }: ComponentProps<"a"> & ExtraProps) {
  const actions = useContext(MarkdownLinkContext);
  const local = useContext(LocalFilesContext);
  const onSessionLink = useContext(MarkdownSessionLinkActionContext);
  const destination = markdownLocalFileForNode(node);
  if (destination !== undefined && local !== null)
    return <>{local.render(destination.target, children, destination.source)}</>;
  const submission = sessionLinkSubmission(node, onSessionLink !== undefined);
  const target: MarkdownAnchorTarget | undefined =
    submission === undefined ? markdownLinkTarget(href) : { kind: "session" };
  if (target === undefined) return <span>{children}</span>;
  if (actions === null) throw new Error("MarkdownLinkProvider is required for links.");
  if (!markdownTargetHasAction(target, onSessionLink, actions)) return <span>{children}</span>;
  const url = target.kind === "external" ? target.url : target.kind === "file" ? href : undefined;
  const openLink = (event: MouseEvent<HTMLAnchorElement>) => {
    if (event.button > 1) return;
    event.preventDefault();
    if (target.kind === "external") actions.openExternal(target.url);
    else if (target.kind === "file") actions.openFile?.(target.path);
    else if (submission !== undefined) onSessionLink?.(submission);
  };
  return (
    <a
      className={className}
      href={url}
      title={title}
      rel="noopener noreferrer"
      {...(target.kind === "session" ? {} : { target: "_blank" })}
      onClick={openLink}
      onAuxClick={openLink}
    >
      {children}
    </a>
  );
}

function MarkdownParagraph({ children, node }: ComponentProps<"p"> & ExtraProps) {
  const local = useContext(LocalFilesContext);
  const destination = markdownLocalFileForNode(node);
  return (
    <div>
      {destination === undefined || local === null
        ? children
        : local.render(destination.target, children, destination.source)}
    </div>
  );
}

function MarkdownImage(props: ComponentProps<"img"> & ExtraProps) {
  const local = useContext(LocalFilesContext);
  const destination = markdownLocalFileForNode(props.node);
  if (destination !== undefined && local !== null)
    return <>{local.render(destination.target, props.alt, "destination")}</>;
  return <defaultComponents.img {...props} />;
}

function MarkdownTaskListItem({ children, node, ...props }: ComponentProps<"li"> & ExtraProps) {
  const taskListItem = useContext(MarkdownTaskListItemContext);
  const className = node?.properties.className;
  const isTaskItem = className?.some((value) => value === "task-list-item") === true;
  if (!isTaskItem) return <li {...props}>{children}</li>;
  if (taskListItem === null) return <li {...props}>{children}</li>;
  return (
    <MarkdownTaskListItemContext.Provider
      value={{ ...taskListItem, sourceOffset: node?.position?.start.offset }}
    >
      <li {...props}>{children}</li>
    </MarkdownTaskListItemContext.Provider>
  );
}

function MarkdownTaskListCheckbox({ checked, type }: ComponentProps<"input"> & ExtraProps) {
  const checkedValue = checked === true;
  const taskListItem = useContext(MarkdownTaskListItemContext);
  if (type !== "checkbox") return null;
  const sourceOffset = taskListItem?.sourceOffset;
  const editable = taskListItem?.onChange !== undefined && sourceOffset !== undefined;
  const checkedFromSource = editable ? taskListChecked(taskListItem.value, sourceOffset) : checkedValue;
  return (
    <Checkbox
      checked={checkedFromSource}
      className="markdown-task-list-checkbox"
      disabled={taskListItem?.disabled !== false || !editable}
      onCheckedChange={(nextChecked) => {
        if (nextChecked === "indeterminate" || !editable) return;
        taskListItem.onChange(toggleTaskListMarker(taskListItem.value, sourceOffset, nextChecked));
      }}
      {...(taskListItem?.taskListItemToggleLabel === undefined
        ? {}
        : { "aria-label": taskListItem.taskListItemToggleLabel(checkedFromSource) })}
    />
  );
}

function taskListChecked(value: string, sourceOffset: number): boolean {
  const markerOffset = taskListMarkerOffset(value, sourceOffset);
  return value[markerOffset] === "x" || value[markerOffset] === "X";
}

function MarkdownHighlightedCode({ code, language, isIncomplete }: CustomRendererProps) {
  return <SyntaxHighlightedCode code={code} languageHint={isIncomplete ? undefined : language} />;
}

function singleMarkdownBlock(markdown: string): string[] {
  return [markdown];
}

function toggleTaskListMarker(value: string, sourceOffset: number, checked: boolean): string {
  const markerOffset = taskListMarkerOffset(value, sourceOffset);
  return `${value.slice(0, markerOffset)}${checked ? "x" : " "}${value.slice(markerOffset + 1)}`;
}

function taskListMarkerOffset(value: string, sourceOffset: number): number {
  let cursor = listMarkerEndOffset(value, sourceOffset);
  if (!isHorizontalWhitespace(value[cursor])) {
    throw invalidTaskListMarker(value, sourceOffset);
  }
  while (isHorizontalWhitespace(value[cursor])) {
    cursor += 1;
  }
  return taskListStateOffset(value, sourceOffset, cursor);
}

function listMarkerEndOffset(value: string, sourceOffset: number): number {
  const first = value[sourceOffset];
  if (first === "-" || first === "+" || first === "*") {
    return sourceOffset + 1;
  }
  return orderedListMarkerEndOffset(value, sourceOffset);
}

function orderedListMarkerEndOffset(value: string, sourceOffset: number): number {
  let cursor = sourceOffset;
  const first = value[cursor];
  if (!isAsciiDigit(first)) {
    throw invalidTaskListMarker(value, sourceOffset);
  }
  let digitCount = 0;
  while (isAsciiDigit(value[cursor]) && digitCount < 9) {
    cursor += 1;
    digitCount += 1;
  }
  if (value[cursor] !== "." && value[cursor] !== ")") {
    throw invalidTaskListMarker(value, sourceOffset);
  }
  return cursor + 1;
}

function taskListStateOffset(value: string, sourceOffset: number, checkboxOffset: number): number {
  const stateOffset = checkboxOffset + 1;
  const state = value[stateOffset];
  if (
    value[checkboxOffset] !== "[" ||
    (state !== " " && state !== "x" && state !== "X") ||
    value[checkboxOffset + 2] !== "]"
  ) {
    throw invalidTaskListMarker(value, sourceOffset);
  }
  return stateOffset;
}

function isAsciiDigit(value: string | undefined): boolean {
  return value !== undefined && value >= "0" && value <= "9";
}

function isHorizontalWhitespace(value: string | undefined): boolean {
  return value === " " || value === "\t";
}

function invalidTaskListMarker(value: string, sourceOffset: number): Error {
  return new Error(
    `Markdown task-list invariant failed at source offset ${String(sourceOffset)} in ${String(value.length)} characters.`,
  );
}
