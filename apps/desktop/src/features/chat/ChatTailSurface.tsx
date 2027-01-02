import { useContext, useLayoutEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { ArrowDown, Loader2 } from "lucide-react";

import {
  ChatQuestionBatchRoute,
  useOptionalChatRuntimeOwner,
  useOptionalChatRuntimeSnapshot,
  useStatusController,
  useChatTranscriptActions,
} from "@/app-facade";
import { TranscriptWindowView, type TranscriptWindowViewProps } from "@/shared/transcript-window";
import {
  ErrorState,
  IconTooltipButton,
  InfiniteListBoundary,
  LoadingState,
  useOpacityExit,
  useStableCallback,
} from "@/ui";

import "./chatTail.css";
import { chatOperationFailureMessage } from "./chatSettingsPresentation";
import { useChatMessageMotion } from "./ChatMessageMotion";
import { useComposerSurface } from "./ChatComposerSurface";
import type { ChatNotificationIntent } from "./ChatDestination";

type JumpRequest = NonNullable<TranscriptWindowViewProps["scrollRequest"]>;

export function ChatTranscriptTail({
  slots,
  estimateSize,
  openingVisible = true,
  bottomInset,
  localMessages,
  notification,
}: Pick<TranscriptWindowViewProps, "slots" | "estimateSize" | "bottomInset" | "localMessages"> &
  Readonly<{ openingVisible?: boolean; notification: ChatNotificationIntent | null }>) {
  const { t } = useTranslation();
  const owner = useOptionalChatRuntimeOwner();
  const snapshot = useOptionalChatRuntimeSnapshot();
  const actions = useChatTranscriptActions();
  const transcript = snapshot?.transcript ?? null;
  const jumpPending = snapshot?.jumpPending ?? false;
  const { failure, error, showOpening } = useTranscriptFeedback(openingVisible, localMessages);
  const status = useStatusController();
  const motion = useChatMessageMotion();
  const [scrollRequest, setScrollRequest] = useState<JumpRequest | null>(null);
  const jump = useStableCallback((kind: JumpRequest["kind"]) => {
    if (owner === null) return;
    motion.dispose();
    actions.jump({
      onReady: () => {
        setScrollRequest({ kind });
      },
      onError: (error) => {
        status.push({
          id: crypto.randomUUID(),
          title: t("chat.tail.failed"),
          body: chatOperationFailureMessage(t, error, "opening"),
          tone: "danger",
        });
      },
    });
  });
  useNotificationAction(notification, jump, snapshot);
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
                  message: chatOperationFailureMessage(t, failure, "opening"),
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
          boundaryErrorMessage={(cause) => chatOperationFailureMessage(t, cause, "opening")}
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
                visible={!following || jumpPending}
                pending={jumpPending}
                onClick={() => {
                  jump("jump");
                }}
              />
            )
          }
        />
      </div>
    </div>
  );
}

function useNotificationAction(
  notification: ChatNotificationIntent | null,
  jump: (kind: JumpRequest["kind"]) => void,
  snapshot: ReturnType<typeof useOptionalChatRuntimeSnapshot>,
) {
  const { promptPicker } = useComposerSurface();
  const route = useContext(ChatQuestionBatchRoute);
  const apply = useStableCallback((intent: ChatNotificationIntent) => {
    route?.reveal?.();
    if (intent.action.kind === "latest") jump("open");
    else promptPicker?.focusPrompt(intent.action.toolCallID);
    intent.consume();
  });
  const ready =
    notification?.action.kind === "latest"
      ? snapshot?.transcript.opening.kind === "ready"
      : snapshot?.observation.kind === "observing" && promptPicker !== null;
  useLayoutEffect(() => {
    if (notification !== null && ready) apply(notification);
  }, [notification, ready, apply]);
}

function useTranscriptFeedback(
  openingVisible: boolean,
  localMessages: TranscriptWindowViewProps["localMessages"],
) {
  const { t } = useTranslation();
  const actions = useChatTranscriptActions();
  const snapshot = useOptionalChatRuntimeSnapshot();
  const { transcript, observation } = feedbackSources(snapshot);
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
        body={chatOperationFailureMessage(t, failure, "opening", "full")}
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
