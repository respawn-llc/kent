import * as Effect from "effect/Effect";
import type * as Atom from "effect/reactivity/Atom";
import type { NativeNotification, NativeNotificationTarget } from "@app/native-bridge";

import type {
  AttentionNotification,
  AttentionNotificationID,
  AttentionNotificationTaskDetailFocus,
} from "@/api";
import { errorMessage } from "@/api";
import type { AppServices, DesktopSettings } from "@/app-facade";
import type { TaskDetailInitialFocus } from "@/app-facade";
import type { StatusController } from "@/app-facade";
import { recoverOrThrowDebugFailure } from "@/app-facade";

export type SurfaceRecord = Readonly<{
  notification: AttentionNotification;
  state: "activating" | "activation_failed" | "dismissed" | "native" | "surfacing" | "toast";
}>;

export function advancesAttentionNotificationRevision(
  currentRevision: number | undefined,
  incomingRevision: number,
): boolean {
  return currentRevision === undefined || incomingRevision > currentRevision;
}

const attentionToastIDPrefix = "attention-";

type NativeNotifications = AppServices["nativeBridge"]["notifications"];
type NativeWindow = AppServices["nativeBridge"]["window"];
type Logger = AppServices["logger"];
type Translate = (key: string) => string;
type SurfaceOutcome = Readonly<{ status: "done" }> | Readonly<{ status: "retry" }>;
export type SurfaceState = Atom.Writable<ReadonlyMap<string, SurfaceRecord>>;

export const deliverAttentionNotification = Effect.fn("deliverAttentionNotification")(function* <A>({
  delivery,
  focused,
  hasNativeNotifications,
  notification,
  notifications,
  logger,
  inApp,
  beforeNative = Effect.void,
}: Readonly<{
  delivery: DesktopSettings["notifications"];
  focused: boolean;
  hasNativeNotifications: boolean;
  notification: NativeNotification;
  notifications: NativeNotifications;
  logger: Logger;
  inApp: Effect.Effect<A>;
  beforeNative?: Effect.Effect<void>;
}>): Effect.fn.Return<Readonly<{ status: "native" | "failed" }> | Readonly<{ status: "inApp"; value: A }>> {
  if (attentionDelivery(delivery, focused, hasNativeNotifications) === "inApp") {
    return { status: "inApp", value: yield* inApp };
  }
  yield* beforeNative;
  return yield* Effect.tryPromise(async () => notifications.notify(notification)).pipe(
    Effect.as({ status: "native" } as const),
    Effect.catch((error) =>
      Effect.promise(async () =>
        recoverOrThrowDebugFailure({
          context: { notificationID: notification.id },
          error: error.cause,
          logger,
          message: "Native attention notification delivery failed.",
          recover: () => undefined,
        }),
      ).pipe(Effect.as({ status: "failed" } as const)),
    ),
  );
});

export function setSurface(
  get: Atom.AtomContext,
  surfaced: SurfaceState,
  id: string,
  record: SurfaceRecord | null,
): void {
  const next = new Map(get.once(surfaced));
  if (record === null) next.delete(id);
  else next.set(id, record);
  get.set(surfaced, next);
}

export const readCurrentPendingSurface = Effect.fn("readCurrentPendingSurface")(function* ({
  focused,
  get,
  id,
  logger,
  surfaced,
  windowControls,
}: Readonly<{
  focused: () => boolean | null;
  get: Atom.AtomContext;
  id: string;
  logger: Logger;
  surfaced: SurfaceState;
  windowControls: NativeWindow;
}>) {
  if (get.once(surfaced).get(id)?.state !== "surfacing") {
    return null;
  }
  const currentFocus = yield* resolveWindowFocus(windowControls, focused, logger);
  const record = get.once(surfaced).get(id);
  if (record?.state !== "surfacing") {
    return null;
  }
  return { focused: currentFocus, record };
});

export const deliverPendingSurface = Effect.fn("deliverPendingSurface")(function* ({
  get,
  focused,
  delivery,
  hasNativeNotifications,
  logger,
  notification,
  notifications,
  showToast,
  dismissToast,
  surfaced,
  t,
}: Readonly<{
  focused: boolean;
  delivery: DesktopSettings["notifications"];
  get: Atom.AtomContext;
  hasNativeNotifications: boolean;
  logger: Logger;
  notification: AttentionNotification;
  notifications: NativeNotifications;
  showToast: (notification: AttentionNotification) => void;
  dismissToast: () => void;
  surfaced: SurfaceState;
  t: Translate;
}>): Effect.fn.Return<SurfaceOutcome> {
  yield* Effect.promise(async () =>
    logger.append("info", "Resolving attention notification surface.", {
      focused: String(focused),
      hasNativeNotifications: String(hasNativeNotifications),
      notificationID: attentionNotificationIDKey(notification.id),
      notificationKind: notification.id.kind,
      notificationRevision: String(notification.revision),
    }),
  );
  const latest = get.once(surfaced).get(attentionNotificationIDKey(notification.id));
  if (latest?.state !== "surfacing") return { status: "done" };
  if (latest.notification.revision !== notification.revision) return { status: "retry" };
  const outcome = yield* deliverAttentionNotification({
    delivery,
    focused,
    hasNativeNotifications,
    notification: nativeNotification(notification, t),
    notifications,
    logger,
    beforeNative: Effect.sync(dismissToast),
    inApp: Effect.gen(function* () {
      yield* removeActiveNotification(notifications, logger, attentionNotificationIDKey(notification.id));
      if (get.once(surfaced).get(attentionNotificationIDKey(notification.id)) !== latest) {
        return { status: "retry" } as const;
      }
      showToast(notification);
      return { status: "done" } as const;
    }),
  });
  if (outcome.status === "inApp") return outcome.value;
  if (outcome.status === "failed") {
    if (get.once(surfaced).get(attentionNotificationIDKey(notification.id)) === latest)
      setSurface(get, surfaced, attentionNotificationIDKey(notification.id), {
        notification,
        state: "dismissed",
      });
    return { status: "done" };
  }
  const id = attentionNotificationIDKey(notification.id);
  const current = get.once(surfaced).get(id);
  if (current?.state !== "surfacing") {
    yield* removeActiveNotification(notifications, logger, id);
    return { status: "done" };
  }
  if (current.notification.revision !== notification.revision) return { status: "retry" };
  setSurface(get, surfaced, id, { notification, state: "native" });
  return { status: "done" };
});

export function attentionDelivery(
  mode: DesktopSettings["notifications"],
  focused: boolean,
  nativeCapable: boolean,
): "native" | "inApp" {
  return nativeCapable && (mode === "native" || (mode === "automatic" && !focused)) ? "native" : "inApp";
}

export function dismissSurface(
  get: Atom.AtomContext,
  surfaced: SurfaceState,
  status: StatusController,
  id: string,
): void {
  const existing = get.once(surfaced).get(id);
  if (existing?.state === "toast") {
    status.dismiss(attentionToastID(id));
  }
  setSurface(get, surfaced, id, null);
}

export const removeActiveNotification: (
  notifications: NativeNotifications,
  logger: Logger,
  id: string,
) => Effect.Effect<void> = Effect.fn("removeActiveNotification")(function* (
  notifications: NativeNotifications,
  logger: Logger,
  id: string,
): Effect.fn.Return<void> {
  yield* Effect.tryPromise(async () => notifications.removeActive(id)).pipe(
    Effect.catch((error) =>
      Effect.promise(async () =>
        logger.append("warn", "Removing native attention notification failed.", {
          error: errorMessage(error.cause),
          notificationID: id,
        }),
      ),
    ),
  );
});

export function taskDetailInitialFocus(focus: AttentionNotificationTaskDetailFocus): TaskDetailInitialFocus {
  if (focus.kind === "question") {
    return { kind: "question", askIDs: focus.askIDs };
  }
  if (focus.kind === "approval") {
    return { kind: "approval", approvalID: focus.approvalID };
  }
  return { kind: "interrupted_current_node" };
}

export function notificationTitle(notification: AttentionNotification, t: Translate): string {
  const shortID = notification.target.kind === "workflow_task" ? (notification.target.taskShortID ?? "") : "";
  const questionCount = notification.question?.displayCount ?? 1;
  const suffix =
    notification.id.kind === "question"
      ? questionCount > 1
        ? `${String(questionCount)} questions`
        : t("app.attention.questionTitle")
      : notification.id.kind === "approval" || notification.id.kind === "workflow_approval"
        ? t("app.attention.approvalTitle")
        : t("app.attention.interruptedCurrentNodeTitle");
  return shortID.length > 0 ? `${shortID}: ${suffix}` : suffix;
}

export function notificationBody(notification: AttentionNotification, t: Translate): string {
  if (notification.id.kind === "question") {
    return nonEmpty(notification.question?.preview) ?? t("app.attention.questionFallback");
  }
  if (notification.id.kind === "approval") {
    return nonEmpty(notification.approval?.message) ?? t("app.attention.approvalFallback");
  }
  if (notification.id.kind === "workflow_approval") {
    return nonEmpty(notification.workflowApproval?.message) ?? t("app.attention.approvalFallback");
  }
  return (
    nonEmpty(notification.interruptedCurrentNode?.message) ?? interruptedCurrentNodeFallback(notification, t)
  );
}

export function attentionToastID(id: string): string {
  return `${attentionToastIDPrefix}${id}`;
}

export function attentionNotificationIDKey(id: AttentionNotificationID): string {
  return `k${String(id.kind.length)}_${id.kind}u${String(id.uuid.length)}_${id.uuid}`;
}

export const resolveWindowFocus = Effect.fn("resolveWindowFocus")(function* (
  windowControls: NativeWindow,
  focused: () => boolean | null,
  logger: Logger,
) {
  const current = focused();
  if (current !== null) return current;
  const result = yield* Effect.tryPromise(async () => windowControls.isFocused()).pipe(
    Effect.catch((error) =>
      Effect.promise(async () =>
        logger.append("warn", "Reading native window focus state failed.", {
          error: errorMessage(error.cause),
        }),
      ).pipe(Effect.as(false)),
    ),
  );
  return focused() ?? result;
});

function nativeNotification(notification: AttentionNotification, t: Translate): NativeNotification {
  const target = nativeTarget(notification.target);
  if (target === null) {
    throw new Error("Attention notification target is not native-openable.");
  }
  return {
    id: attentionNotificationIDKey(notification.id),
    title: notificationTitle(notification, t),
    body: notificationBody(notification, t),
    target,
  };
}

function nativeTarget(target: AttentionNotification["target"]): NativeNotificationTarget | null {
  if (target.kind === "session_prompt") return target;
  const focus = taskDetailInitialFocus(target.focus);
  if (focus.kind === "dependencies") {
    return null;
  }
  if (focus.kind === "question") {
    const firstAskID = focus.askIDs[0];
    if (firstAskID === undefined) {
      return null;
    }
    return {
      kind: "task_detail",
      taskID: target.taskID,
      focus: { kind: "question", askIDs: [firstAskID, ...focus.askIDs.slice(1)] },
    };
  }
  return {
    kind: "task_detail",
    taskID: target.taskID,
    focus,
  };
}

function nonEmpty(value: string | undefined): string | undefined {
  const trimmed = value?.trim() ?? "";
  return trimmed.length > 0 ? trimmed : undefined;
}

function interruptedCurrentNodeFallback(notification: AttentionNotification, t: Translate): string {
  const fallback = t("app.attention.interruptedCurrentNodeFallback");
  const reason = nonEmpty(notification.interruptedCurrentNode?.reason);
  if (reason === undefined) {
    return fallback;
  }
  const reasonCopy: Readonly<Record<string, string>> = {
    context_selection_required: t("task.contextSelectionRequired"),
    workflow_protocol_violation_cap: t("app.attention.interruptedCurrentNodeProtocolCap"),
    workflow_runtime_start_failed: t("app.attention.interruptedCurrentNodeRuntimeFailed"),
    workflow_script_completion_failed: t("app.attention.interruptedCurrentNodeScriptFailed"),
    workflow_script_execution_failed: t("app.attention.interruptedCurrentNodeScriptFailed"),
    workflow_script_failed: t("app.attention.interruptedCurrentNodeScriptFailed"),
  };
  return reasonCopy[reason] ?? fallback;
}
