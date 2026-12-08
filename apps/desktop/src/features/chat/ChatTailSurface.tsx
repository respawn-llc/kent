import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { ArrowDown, Loader2 } from "lucide-react";

import { errorMessage } from "@/api";
import {
  useOptionalChatRuntimeOwner,
  useOptionalChatRuntimeSnapshot,
  useStatusController,
  useChatTranscriptActions,
} from "@/app-facade";
import { TranscriptWindowView, type TranscriptWindowViewProps } from "@/shared/transcript-window";
import { ErrorState, IconTooltipButton, InfiniteListBoundary, LoadingState, useOpacityExit } from "@/ui";

import "./chatTail.css";
import { chatOperationFailureMessage } from "./chatSettingsPresentation";
import { useChatMessageMotion } from "./ChatMessageMotion";

export function ChatTranscriptTail({
  slots,
  estimateSize,
  openingVisible = true,
  bottomInset,
  localMessages,
}: Pick<TranscriptWindowViewProps, "slots" | "estimateSize" | "bottomInset" | "localMessages"> &
  Readonly<{ openingVisible?: boolean }>) {
  const { t } = useTranslation();
  const owner = useOptionalChatRuntimeOwner();
  const snapshot = useOptionalChatRuntimeSnapshot();
  const actions = useChatTranscriptActions();
  const transcript = snapshot?.transcript ?? null;
  const latestReloadPending = transcript?.latestReloadPending ?? false;
  const { failure, error, showOpening } = useTranscriptFeedback(openingVisible, localMessages);
  const motion = useChatMessageMotion();
  const [scrollRequest, setScrollRequest] = useState<symbol | null>(null);
  const reloadLatest = () => {
    motion.dispose();
    if (transcript?.newer.cursor === null) {
      setScrollRequest(Symbol("loaded latest transcript page"));
      return;
    }
    actions.dispatch({ kind: "latest-reload-start" });
  };
  if (transcript?.opening.kind === "disposed") return null;
  return (
    <div
      className="chat-transcript flex h-full min-h-0 flex-col"
      onWheelCapture={() => {
        motion.dispose();
      }}
      onTouchMoveCapture={() => {
        motion.dispose();
      }}
      onPointerDownCapture={() => {
        motion.dispose();
      }}
      onKeyDownCapture={(event) => {
        if (["PageUp", "PageDown", "Home", "End", "ArrowUp", "ArrowDown", " "].includes(event.key))
          motion.dispose();
      }}
    >
      <div className="relative min-h-0 flex-1">
        {showOpening && <div className="absolute inset-0">{error}</div>}
        <TranscriptWindowView
          tailFailure={
            failure === null ? undefined : (
              <InfiniteListBoundary
                direction="replacement"
                state={{
                  state: "error",
                  message: errorMessage(failure),
                  retryLabel: t("app.retry"),
                  onRetry: () => {
                    actions.retry(undefined);
                  },
                }}
              />
            )
          }
          bottomInset={bottomInset}
          snapshot={transcript}
          presentationUpdate={snapshot?.transcriptPresentationUpdate}
          localMessages={localMessages}
          scrollRequest={scrollRequest}
          slots={slots}
          estimateSize={estimateSize}
          retryLabel={t("app.retry")}
          boundaryErrorMessage={errorMessage}
          onInput={(input) => {
            if (owner === null) throw new Error("Transcript pagination requires a Session.");
            actions.dispatch(input);
          }}
          onTailFollowingChange={(following) => {
            if (owner !== null) actions.dispatch({ kind: "tail-following", following });
          }}
          overlay={(following) =>
            owner === null ? null : (
              <JumpToLatest
                bottomInset={bottomInset ?? 0}
                visible={!following || latestReloadPending}
                pending={latestReloadPending}
                onClick={reloadLatest}
              />
            )
          }
        />
      </div>
    </div>
  );
}

function useTranscriptFeedback(
  openingVisible: boolean,
  localMessages: TranscriptWindowViewProps["localMessages"],
) {
  const { t } = useTranslation();
  const actions = useChatTranscriptActions();
  const snapshot = useOptionalChatRuntimeSnapshot();
  const status = useStatusController();
  const { transcript, observation } = feedbackSources(snapshot);
  const latestReloadFailure = transcript?.latestReloadFailure ?? null;
  const previousReloadFailure = useRef(latestReloadFailure);
  useEffect(() => {
    if (latestReloadFailure === previousReloadFailure.current) return;
    previousReloadFailure.current = latestReloadFailure;
    if (latestReloadFailure === null) return;
    status.push({
      id: crypto.randomUUID(),
      title: t("chat.tail.failed"),
      body: errorMessage(latestReloadFailure),
      tone: "danger",
    });
  }, [latestReloadFailure, status, t]);
  const retry = () => {
    if (transcript?.opening.kind === "error") actions.dispatch({ kind: "opening-retry" });
    if (observation?.kind === "error") actions.retry(undefined);
  };
  const failure =
    transcript?.opening.kind === "error"
      ? transcript.opening.error
      : observation?.kind === "error"
        ? observation.error
        : null;
  const error =
    failure === null ? null : (
      <ErrorState
        fullPage={transcript?.opening.kind !== "ready"}
        title={t("chat.tail.failed")}
        body={chatOperationFailureMessage(t, failure, "opening")}
        details={errorMessage(failure)}
        retryLabel={t("app.retry")}
        onRetry={retry}
      />
    );
  return {
    failure,
    error: error ?? (openingVisible ? <LoadingState appearanceDelayMs={0} /> : null),
    showOpening: openingNeedsFeedback(transcript, localMessages),
  };
}

function feedbackSources(snapshot: ReturnType<typeof useOptionalChatRuntimeSnapshot>) {
  return { transcript: snapshot?.transcript ?? null, observation: snapshot?.observation ?? null };
}

function openingNeedsFeedback(
  transcript: TranscriptWindowViewProps["snapshot"],
  localMessages: TranscriptWindowViewProps["localMessages"],
) {
  return transcript !== null && transcript.opening.kind !== "ready" && (localMessages?.length ?? 0) === 0;
}

function JumpToLatest({
  visible,
  pending,
  onClick,
  bottomInset,
}: Readonly<{
  visible: boolean;
  pending: boolean;
  onClick(): void;
  bottomInset: number;
}>) {
  const { t } = useTranslation();
  const phase = useOpacityExit(visible);
  if (phase === "hidden") return null;
  return (
    <div className="chat-tail-control" data-phase={phase} style={{ marginBottom: bottomInset }}>
      <IconTooltipButton
        className="chat-tail-button island-glass"
        label={t("chat.tail.jump")}
        tooltip={t("chat.tail.jump")}
        disabled={pending || !visible}
        onClick={onClick}
      >
        {pending ? <Loader2 className="animate-spin" size={24} /> : <ArrowDown size={24} />}
      </IconTooltipButton>
    </div>
  );
}
