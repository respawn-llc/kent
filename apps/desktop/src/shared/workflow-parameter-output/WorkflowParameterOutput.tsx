import { useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AsyncResult from "effect/reactivity/AsyncResult";
import * as Effect from "effect/Effect";
import { useInView } from "motion/react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import { useAppServices, type AppServices } from "@/app-facade";
import { Spinner, safeExternalUrl, showStatusToast, useDelayedAppearance } from "@/ui";
import { MarkdownExternalLink, StaticMarkdown } from "@/ui/markdown";
import { openOutputFile } from "./outputFileActions";

type OutputFile = Awaited<ReturnType<AppServices["nativeBridge"]["files"]["loadOutputFile"]>>;

class OutputFileFailure extends Error {
  readonly _tag = "OutputFileFailure";
  constructor(cause: unknown) {
    super(errorMessage(cause), { cause });
  }
}

export function WorkflowParameterOutput({ value }: Readonly<{ value: string }>) {
  const { nativeBridge } = useAppServices();
  if (value.startsWith("./"))
    return <span className="whitespace-pre-wrap [overflow-wrap:anywhere]">{value}</span>;
  const url = wholeExternalUrl(value);
  if (url !== undefined)
    return (
      <MarkdownExternalLink href={url} className="break-all underline">
        {value}
      </MarkdownExternalLink>
    );
  const markdown = <StaticMarkdown value={value} />;
  return nativeBridge.capabilities.files.stat ? (
    <VisibleOutputFile key={value} path={value}>
      {markdown}
    </VisibleOutputFile>
  ) : (
    markdown
  );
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

function LoadedOutputFile({ children, path }: LocalFileProps) {
  const { nativeBridge } = useAppServices();
  const { t } = useTranslation();
  const file = useMemo(() => {
    function reportPreviewFailure(diagnostic: string) {
      showStatusToast({
        id: "workflow-output-file-load-failed",
        title: t("app.filePreviewFailed"),
        body: diagnostic,
        tone: "danger",
      });
    }
    return Atom.make(
      Effect.acquireRelease(
        Effect.tryPromise({
          try: async () => nativeBridge.files.loadOutputFile(path),
          catch: (cause) => new OutputFileFailure(cause),
        }),
        (result) =>
          Effect.sync(() => {
            if (result.kind === "image") result.release();
          }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            if (result.kind === "preview_failed") reportPreviewFailure(result.diagnostic);
          }),
        ),
        Effect.catch((cause) =>
          Effect.sync(() => {
            reportPreviewFailure(errorMessage(cause));
            return { kind: "unavailable" } as const;
          }),
        ),
      ),
    );
  }, [nativeBridge, path, t]);
  const state = useAtomValue(file);
  const showSpinner = useDelayedAppearance(250);
  if (!AsyncResult.isSuccess(state)) {
    if (!showSpinner) return <>{children}</>;
    return (
      <div>
        {children} <Spinner size="sm" />
      </div>
    );
  }
  const result = state.value;
  if (result.kind === "missing" || result.kind === "unavailable") return <>{children}</>;
  if (result.kind === "image") return <OutputImage file={result} path={path} />;
  return <OutputFileAction path={path} />;
}

function OutputImage({
  file,
  path,
}: Readonly<{ file: Extract<OutputFile, { kind: "image" }>; path: string }>) {
  const [decoder, setDecoder] = useState<"loading" | "loaded" | "failed">("loading");
  if (decoder === "failed") return <OutputFileAction path={path} />;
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
      <OutputFileAction path={path} />
    </span>
  );
}

function OutputFileAction({ path }: Readonly<{ path: string }>) {
  const { nativeBridge } = useAppServices();
  const { t } = useTranslation();
  const action = useMemo(
    () => Atom.fn(() => Effect.promise(async () => openOutputFile(path, nativeBridge, t))),
    [path, nativeBridge, t],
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
