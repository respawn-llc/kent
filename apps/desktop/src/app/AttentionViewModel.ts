import type { QueryClient } from "@tanstack/react-query";
import { projectMarkdownText } from "@/ui";
import type { TFunction } from "i18next";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import type { NativeNotificationActivation, NativeNotificationTarget } from "@app/native-bridge";
import {
  errorMessage,
  type AttentionNotification,
  type AttentionNotificationTarget,
  type AttentionNotificationEvent,
} from "@/api";
import {
  queryKeys,
  type AppServices,
  type SessionChatTarget,
  type SessionNotificationAction,
  type SidebarRootController,
  type StatusController,
  type DesktopSettings,
} from "@/app-facade";
import {
  advancesAttentionNotificationRevision,
  attentionNotificationIDKey,
  attentionToastID,
  deliverPendingSurface,
  deliverAttentionNotification,
  dismissSurface,
  notificationBody,
  notificationTitle,
  readCurrentPendingSurface,
  removeActiveNotification,
  resolveWindowFocus,
  setSurface,
  taskDetailInitialFocus,
  type SurfaceRecord,
} from "./attentionNotificationSurfaces";

type PresentationInputs = Readonly<{
  focused: boolean | null;
  delivery: DesktopSettings["notifications"];
}>;

export type AttentionSessionAction =
  SessionNotificationAction | Readonly<{ kind: "question_batch"; uuid: string }>;

type AttentionNavigation = Readonly<{
  services: AppServices;
  roots: SidebarRootController;
  openSessionChat(target: SessionChatTarget, action?: AttentionSessionAction): Promise<void>;
}>;

function openAttentionTarget(
  { services, roots, openSessionChat }: AttentionNavigation,
  target: NativeNotificationTarget | AttentionNotificationTarget,
  questionBatchNotificationID?: string,
) {
  const { logger, nativeBridge: bridge } = services;
  return Effect.gen(function* () {
    yield* Effect.tryPromise(async () => bridge.window.focusMain()).pipe(
      Effect.catch((error) =>
        Effect.promise(async () =>
          logger.append("warn", "Focusing the main window for attention failed.", {
            error: errorMessage(error.cause),
          }),
        ),
      ),
    );
    if (target.kind === "session_prompt") {
      const chat = { projectID: target.projectID, sessionID: target.sessionID };
      yield* Effect.tryPromise(async () =>
        questionBatchNotificationID === undefined
          ? openSessionChat(chat, "action" in target ? target.action : undefined)
          : openSessionChat(chat, { kind: "question_batch", uuid: questionBatchNotificationID }),
      );
    } else {
      const handle = roots.open({
        kind: "taskDetail",
        initialFocus: taskDetailInitialFocus(target.focus),
        inboxNav: true,
        mode: "overlay",
        taskID: target.taskID,
      });
      yield* Effect.promise(async () => handle.lifecycle);
    }
  }).pipe(
    Effect.as(true),
    Effect.catch((error) =>
      Effect.promise(async () =>
        logger.append("warn", "Opening attention notification target failed.", {
          error: errorMessage(error.cause),
          targetKind: target.kind,
          targetID: target.kind === "session_prompt" ? target.sessionID : target.taskID,
        }),
      ).pipe(Effect.as(false)),
    ),
  );
}

type ActivationContext = Readonly<{
  services: AppServices;
  status: StatusController;
  t: TFunction;
}>;

export function observeAttentionActivation(
  { services: { nativeBridge, logger }, status, t }: ActivationContext,
  activate: (value: NativeNotificationActivation) => void,
) {
  return nativeBridge.notifications
    .activations(async () => logger.reportObservationOverflow("notification-activation"))
    .pipe(
      Stream.runForEach((value) =>
        Effect.sync(() => {
          activate(value);
        }),
      ),
      Effect.catch((error) =>
        Effect.promise(async () => {
          status.push({
            id: "notification-activation-failed",
            tone: "danger",
            title: t("app.attention.activationFailed"),
          });
          await logger.append("warn", "Listening for native attention notification activation failed.", {
            error: errorMessage(error),
          });
        }),
      ),
      Effect.as(null),
    );
}

export function createNativeAttentionActivation(navigation: AttentionNavigation & ActivationContext) {
  const activate = Atom.fn<NativeNotificationActivation>()(
    (value) =>
      openAttentionTarget(navigation, value.target, value.questionBatchNotificationID).pipe(Effect.as(null)),
    { concurrent: true, initialValue: null },
  );
  const observation = Atom.make(
    (get) =>
      observeAttentionActivation(navigation, (value) => {
        get.set(activate, value);
      }),
    { initialValue: null },
  );
  return { activate, observation };
}

export function createAttentionInboxInvalidation(client: QueryClient) {
  return Atom.fn(
    () =>
      Effect.promise(async () =>
        client.invalidateQueries({ queryKey: queryKeys.allAttention, refetchType: "active" }),
      ).pipe(Effect.as(null)),
    { concurrent: true, initialValue: null },
  );
}

export function createAttentionViewModel({
  services,
  client,
  t,
  status,
  roots,
  openSessionChat,
  inputs,
}: Readonly<{
  services: AppServices;
  client: QueryClient;
  t: TFunction;
  status: StatusController;
  roots: SidebarRootController;
  openSessionChat: AttentionNavigation["openSessionChat"];
  inputs: () => PresentationInputs;
}>) {
  return Atom.make((get) => {
    const { logger, nativeBridge: bridge } = services;
    const { notifications } = bridge;
    if (!("notify" in notifications))
      throw new Error("The fixture controller requires browser notifications.");
    const surfaces = Atom.make<ReadonlyMap<string, SurfaceRecord>>(new Map());
    get.mount(surfaces);
    const refresh = createAttentionInboxInvalidation(client);
    const reportFailure = Atom.fn<Error>()(
      (error) =>
        Effect.promise(async () =>
          logger.append("warn", "Attention notification stream failed.", { error: errorMessage(error) }),
        ).pipe(Effect.as(null)),
      { concurrent: true, initialValue: null },
    );
    const remove = Atom.fn<string>()(
      (id) => removeActiveNotification(notifications, logger, id).pipe(Effect.as(null)),
      {
        concurrent: true,
        initialValue: null,
      },
    );
    const activate = Atom.fn<
      Readonly<{
        target: AttentionNotificationTarget | NativeNotificationTarget;
        notification: AttentionNotification | null;
        questionBatchNotificationID?: string | undefined;
      }>
    >()(
      ({ target, notification, questionBatchNotificationID }) =>
        Effect.gen(function* () {
          const id = notification === null ? null : attentionNotificationIDKey(notification.id);
          if (notification !== null && id !== null) {
            const current = get.once(surfaces).get(id);
            if (current?.notification !== notification || current.state !== "toast") return null;
            setSurface(get, surfaces, id, { notification, state: "activating" });
            status.dismiss(attentionToastID(id));
          }
          const opened = yield* openAttentionTarget(
            { services, openSessionChat, roots },
            target,
            questionBatchNotificationID,
          );
          if (id !== null) {
            const current = get.once(surfaces).get(id);
            if (current?.state === "activating" && current.notification === notification) {
              setSurface(get, surfaces, id, {
                notification: current.notification,
                state: opened ? "dismissed" : "activation_failed",
              });
            }
          }
          return null;
        }),
      { concurrent: true, initialValue: null },
    );
    const showToast = (get: Atom.AtomContext, notification: AttentionNotification) => {
      const id = attentionNotificationIDKey(notification.id);
      setSurface(get, surfaces, id, { notification, state: "toast" });
      status.push({
        id: attentionToastID(id),
        tone: "info",
        title: notificationTitle(notification, t),
        body: notificationBody(notification, t),
        durationMs: Infinity,
        onClick: () => {
          get.set(activate, {
            target: notification.target,
            notification,
            questionBatchNotificationID:
              notification.id.kind === "session_question_batch" ? notification.id.uuid : undefined,
          });
        },
        onDismiss: () => {
          const current = get.once(surfaces).get(id);
          if (current?.state === "toast" && current.notification === notification) {
            setSurface(get, surfaces, id, { notification, state: "dismissed" });
          }
        },
      });
    };
    const deliver = Atom.fn<string>()(
      (id) =>
        Effect.gen(function* () {
          for (;;) {
            const pending = yield* readCurrentPendingSurface({
              focused: () => inputs().focused,
              get,
              id,
              logger,
              surfaced: surfaces,
              windowControls: bridge.window,
            });
            if (pending === null) return null;
            const outcome = yield* deliverPendingSurface({
              get,
              focused: pending.focused,
              delivery: inputs().delivery,
              hasNativeNotifications: bridge.capabilities.notifications.basic,
              logger,
              notification: pending.record.notification,
              notifications,
              showToast: (notification) => {
                showToast(get, notification);
              },
              dismissToast: () => {
                status.dismiss(attentionToastID(id));
              },
              surfaced: surfaces,
              t,
            });
            if (outcome.status !== "retry") return null;
          }
        }),
      { concurrent: true, initialValue: null },
    );
    const pending = (get: Atom.AtomContext, notification: AttentionNotification) => {
      const id = attentionNotificationIDKey(notification.id);
      const current = get.once(surfaces).get(id);
      if (!advancesAttentionNotificationRevision(current?.notification.revision, notification.revision))
        return;
      if (
        current === undefined ||
        current.state === "native" ||
        current.state === "toast" ||
        current.state === "activation_failed"
      ) {
        setSurface(get, surfaces, id, { notification, state: "surfacing" });
        get.set(deliver, id);
      } else {
        setSurface(get, surfaces, id, { notification, state: current.state });
      }
    };
    const sessionFeedback = Atom.fn<
      Extract<AttentionNotificationEvent, { type: "session_naming_failure" | "session_turn_end" }>
    >()(
      (event) =>
        Effect.gen(function* () {
          const completed = event.type === "session_turn_end";
          const preview = completed ? projectMarkdownText(event.assistantContent) : null;
          const notification = completed
            ? {
                id: `session-turn-end-${event.sequence.toString()}`,
                title: t("app.attention.sessionEnded", {
                  name: event.sessionName ?? event.shortID?.toString() ?? event.target.sessionID,
                }),
                ...(preview === null || preview.length === 0 ? {} : { body: preview }),
                target: event.target,
              }
            : {
                id: `session-naming-${event.sequence.toString()}`,
                title: t("app.attention.sessionNamingFailed"),
                body: t("app.attention.sessionNamingFailureHelp"),
                target: event.target,
              };
          const showFeedback = () => {
            status.push({
              ...notification,
              tone: completed ? "info" : "danger",
              onClick: () => {
                get.set(activate, { target: event.target, notification: null });
              },
            });
          };
          const focused = yield* resolveWindowFocus(bridge.window, () => inputs().focused, logger);
          yield* deliverAttentionNotification({
            delivery: inputs().delivery,
            focused,
            hasNativeNotifications: bridge.capabilities.notifications.basic,
            notification,
            notifications,
            logger,
            inApp: Effect.sync(showFeedback),
          });
          return null;
        }),
      { concurrent: true, initialValue: null },
    );
    get.mount(sessionFeedback);
    const inbox = Atom.make(
      (observation) =>
        services.api
          .subscribeAttentionNotifications(async () => logger.reportObservationOverflow("attention"))
          .pipe(
            Stream.runForEach((value) =>
              Effect.sync(() => {
                if (value.kind === "event") {
                  if (
                    value.event.type === "session_naming_failure" ||
                    value.event.type === "session_turn_end"
                  ) {
                    get.set(sessionFeedback, value.event);
                    return;
                  }
                  get.set(refresh, undefined);
                  if (value.event.type === "pending") pending(get, value.event.pending);
                  else {
                    const id = attentionNotificationIDKey(value.event.id);
                    dismissSurface(get, surfaces, status, id);
                    get.set(remove, id);
                  }
                } else if (value.kind === "error") {
                  get.set(reportFailure, value.error);
                  status.push({
                    id: "attention-listener-error",
                    tone: "danger",
                    title: t("app.attention.listenerFailed"),
                    body: errorMessage(value.error),
                    actionLabel: t("app.retry"),
                    onAction: () => {
                      status.dismiss("attention-listener-error");
                      observation.refreshSelf();
                    },
                  });
                }
              }),
            ),
            Effect.as(null),
          ),
      { initialValue: null },
    );
    const activation = Atom.make(
      observeAttentionActivation({ services, status, t }, (value) => {
        get.set(activate, {
          target: value.target,
          notification: null,
          questionBatchNotificationID: value.questionBatchNotificationID,
        });
      }),
      { initialValue: null },
    );
    return {
      surfaces: Atom.make((get) => get(surfaces)),
      inbox,
      activation,
      permission: createAttentionPermission(services),
      activate,
      deliver,
      remove,
      refresh,
      reportFailure,
    } as const;
  });
}

export function createAttentionPermission({ logger, nativeBridge: bridge }: AppServices) {
  return Atom.make(
    Effect.gen(function* () {
      if (!bridge.capabilities.notifications.basic) return null;
      const permission = yield* Effect.tryPromise(async () => bridge.notifications.permissionState()).pipe(
        Effect.catch((error) =>
          Effect.promise(async () =>
            logger.append("warn", "Reading native notification permission failed.", {
              error: errorMessage(error.cause),
            }),
          ).pipe(Effect.as(null)),
        ),
      );
      if (permission === null) return null;
      yield* Effect.promise(async () =>
        logger.append("info", "Native notification permission state resolved.", { permission }),
      );
      if (permission === "prompt") {
        yield* Effect.tryPromise(async () => bridge.notifications.requestPermission()).pipe(
          Effect.flatMap((permission) =>
            Effect.promise(async () =>
              logger.append("info", "Native notification permission request completed.", { permission }),
            ),
          ),
          Effect.catch((error) =>
            Effect.promise(async () =>
              logger.append("warn", "Requesting native notification permission failed.", {
                error: errorMessage(error.cause),
              }),
            ),
          ),
        );
      }
      return null;
    }),
    { initialValue: null },
  );
}
