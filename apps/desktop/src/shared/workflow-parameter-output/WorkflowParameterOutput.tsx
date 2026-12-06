import { useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AsyncResult from "effect/reactivity/AsyncResult";
import * as Effect from "effect/Effect";
import { useInView } from "motion/react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import { useAppServices, type AppServices } from "@/app-facade";
import { Spinner, safeExternalUrl, showStatusToast } from "@/ui";
import { MarkdownExternalLink, StaticMarkdown } from "@/ui/markdown";
import { openOutputFile, type OutputFileOpenTarget } from "./outputFileActions";
import { parameterFile } from "./parameterFile";

type OutputFile = Awaited<ReturnType<AppServices["nativeBridge"]["files"]["loadOutputFile"]>>;

class OutputFileFailure extends Error {
  readonly _tag = "OutputFileFailure";
  constructor(cause: unknown) {
    super(errorMessage(cause), { cause });
  }
}

export function WorkflowParameterOutput({ value }: Readonly<{ value: string }>) {
  const { nativeBridge } = useAppServices();
  const target = useMemo(() => parameterFile(value), [value]);
  const plain = <span className="whitespace-pre-wrap [overflow-wrap:anywhere]">{value}</span>;
  if (value.startsWith("./")) return plain;
  if (target !== undefined) {
    return nativeBridge.capabilities.files.stat ? (
      <VisibleOutputFile key={value} path={value} target={target}>
        <StaticMarkdown value={value} />
      </VisibleOutputFile>
    ) : (
      plain
    );
  }
  const url = wholeExternalUrl(value);
  if (url !== undefined)
    return (
      <MarkdownExternalLink href={url} className="break-all underline">
        {value}
      </MarkdownExternalLink>
    );
  return <StaticMarkdown value={value} />;
}

function wholeExternalUrl(value: string): string | undefined {
  if (Array.from(value).some((character) => character.trim() === "" || "<>\\".includes(character))) {
    return undefined;
  }
  const url = safeExternalUrl(value);
  if (url === undefined) return undefined;
  const { protocol, pathname } = new URL(url);
  return (protocol === "mailto:" ? pathname.length > 0 : value.slice(protocol.length).startsWith("//"))
    ? url
    : undefined;
}

type LocalFileProps = Readonly<{
  children: ReactNode;
  path: string;
  target: OutputFileOpenTarget;
}>;

function VisibleOutputFile(props: LocalFileProps) {
  const ref = useRef<HTMLDivElement>(null);
  const visible = useInView(ref, { once: true });
  return (
    <div ref={ref} className="grid min-w-0 max-w-full">
      {visible ? <LoadedOutputFile {...props} /> : props.children}
    </div>
  );
}

function LoadedOutputFile({ children, path, target }: LocalFileProps) {
  const { nativeBridge } = useAppServices();
  const { t } = useTranslation();
  const file = useMemo(
    () =>
      Atom.make(
        Effect.acquireRelease(
          Effect.tryPromise({
            try: async () => nativeBridge.files.loadOutputFile(target),
            catch: (cause) => new OutputFileFailure(cause),
          }),
          (result) =>
            Effect.sync(() => {
              if (result.kind === "image") result.release();
            }),
        ).pipe(
          Effect.catch((cause) =>
            Effect.sync(() => {
              showStatusToast({
                id: "workflow-output-file-load-failed",
                title: t("app.filePreviewFailed"),
                body: errorMessage(cause),
                tone: "danger",
              });
              return { kind: "failed" } as const;
            }),
          ),
        ),
      ),
    [nativeBridge, target, t],
  );
  const state = useAtomValue(file);
  if (!AsyncResult.isSuccess(state))
    return (
      <div>
        {children} <Spinner size="sm" />
      </div>
    );
  const result = state.value;
  if (result.kind === "missing" || result.kind === "unavailable" || result.kind === "failed")
    return <>{children}</>;
  if (result.kind === "image") return <OutputImage file={result} path={path} />;
  return <OutputFileAction path={path} target={result.target} />;
}

function OutputImage({
  file,
  path,
}: Readonly<{ file: Extract<OutputFile, { kind: "image" }>; path: string }>) {
  const [decoder, setDecoder] = useState<"loading" | "loaded" | "failed">("loading");
  if (decoder === "failed") return <OutputFileAction path={path} target={file.target} />;
  return (
    <span className="inline-grid min-w-0 max-w-full gap-[var(--space-1)]">
      {decoder === "loading" ? <Spinner size="sm" /> : null}
      <img
        src={file.url}
        alt={path}
        className="max-h-[60vh] max-w-full object-contain"
        onLoad={() => {
          setDecoder("loaded");
        }}
        onError={() => {
          setDecoder("failed");
        }}
      />
      <OutputFileAction path={path} target={file.target} />
    </span>
  );
}

function OutputFileAction({ path, target }: Readonly<{ path: string; target: OutputFileOpenTarget }>) {
  const { nativeBridge } = useAppServices();
  const { t } = useTranslation();
  const action = useMemo(
    () => Atom.fn(() => Effect.promise(async () => openOutputFile(path, target, nativeBridge, t))),
    [path, target, nativeBridge, t],
  );
  const open = useAtomSet(action);
  const state = useAtomValue(action);
  function activate(event: MouseEvent<HTMLButtonElement>) {
    event.preventDefault();
    event.stopPropagation();
    if (event.button <= 1) open();
  }
  return (
    <button
      type="button"
      disabled={state.waiting}
      className="max-w-full break-all text-left font-mono text-[var(--color-primary)] underline-offset-2 hover:underline"
      onClick={activate}
      onAuxClick={activate}
    >
      {path} {state.waiting ? <Spinner size="sm" /> : null}
    </button>
  );
}
