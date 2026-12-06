import { useMemo, type ReactNode } from "react";
import { useAtomSet, useAtomSuspense } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AtomRegistry from "effect/reactivity/AtomRegistry";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import {
  parseSessionLink,
  SessionLinkActionProvider,
  showNavigationError,
  useAppNavigation,
  useAppServices,
  useStatusController,
  type AppNavigation,
  type AppServices,
  type StatusController,
} from "@/app-facade";
import { dismissStatusToast, showStatusLoadingToast, useStableCallback } from "@/ui";
import type { SessionLinkSubmission } from "@/ui/markdown";
import type { NativeMainNavigation } from "@app/native-bridge";
import type { StartupViewModel } from "@/features/startup";
import type { TFunction } from "i18next";

type SessionLinkActionRequest =
  | Readonly<{ kind: "submission"; submission: SessionLinkSubmission }>
  | Readonly<{ kind: "retry"; sessionID: string }>;
export function MainWindowNavigation({
  children,
  startup,
}: Readonly<{ children: ReactNode; startup: StartupViewModel }>) {
  const { api, logger, nativeBridge } = useAppServices();
  const navigation = useAppNavigation();
  const status = useStatusController();
  const { t } = useTranslation();
  const reportFailure = useStableCallback((error: unknown) => {
    showNavigationError(status, t, errorMessage(error));
  });
  const openSessionChat = useStableCallback(navigation.openSessionChat);
  const sessionLinkAction = useMemo(() => {
    const action = Atom.fn<SessionLinkActionRequest>()(
      (request, get) => {
        const registry = get.registry;
        return Effect.gen(function* () {
          const startupState = yield* AtomRegistry.toStream(registry, startup.state).pipe(
            Stream.filter((state) => state.kind !== "loading"),
            Stream.runHead,
            Effect.map(Option.getOrThrowWith(() => new Error("Startup state observation ended early."))),
          );
          if (startupState.kind !== "ready") return;

          const sessionID = sessionIDForRequest(request, nativeBridge.capabilities.platform, status, t);
          if (sessionID === undefined) return;
          yield* Effect.tryPromise(async () =>
            lookupSessionLink({
              api,
              logger,
              openSessionChat,
              retry: (retrySessionID) => {
                registry.set(action, { kind: "retry", sessionID: retrySessionID });
              },
              sessionID,
              status,
              t,
            }),
          );
        }).pipe(
          Effect.catch((error) =>
            Effect.sync(() => {
              reportFailure(error);
            }),
          ),
        );
      },
      { concurrent: true },
    );
    return action;
  }, [
    api,
    logger,
    nativeBridge.capabilities.platform,
    openSessionChat,
    reportFailure,
    startup.state,
    status,
    t,
  ]);
  const setSessionLinkAction = useAtomSet(sessionLinkAction, { mode: "value" });
  const submitSessionLink = useStableCallback(async (submission: SessionLinkSubmission) => {
    setSessionLinkAction({ kind: "submission", submission });
  });
  const handle = useStableCallback(async (destination: NativeMainNavigation) => {
    if (destination.kind === "sessionLink") {
      await submitSessionLink({
        kind: "url",
        source: destination.source === "os" ? "os" : "raw",
        value: destination.url,
      });
      return;
    }
    await nativeBridge.window.focusMain();
    if (destination.kind === "home") {
      await navigation.openHome();
    } else if (destination.kind === "sessionChat") {
      await navigation.openSessionChat(destination);
    } else {
      await navigation.openTask(destination.taskID);
    }
  });
  const model = useMemo(() => {
    const action = Atom.fn<NativeMainNavigation>()(
      (destination) =>
        Effect.tryPromise(async () => handle(destination)).pipe(
          Effect.catch((error) =>
            Effect.sync(() => {
              reportFailure(error.cause);
            }),
          ),
          Effect.as(null),
        ),
      { concurrent: true, initialValue: null },
    );
    const requests = Atom.make(
      (get) => {
        get.mount(action);
        return nativeBridge.window
          .mainNavigationRequests(async () => logger.reportObservationOverflow("main-navigation"))
          .pipe(
            Stream.runForEach((destination) =>
              Effect.sync(() => {
                get.set(action, destination);
              }),
            ),
            Effect.catch((error) =>
              Effect.sync(() => {
                reportFailure(error);
              }),
            ),
            Effect.as(null),
          );
      },
      { initialValue: null },
    );
    return { action, requests };
  }, [nativeBridge.window, logger, handle, reportFailure]);
  useAtomSuspense(model.requests);
  return <SessionLinkActionProvider action={submitSessionLink}>{children}</SessionLinkActionProvider>;
}

function sessionIDForRequest(
  request: SessionLinkActionRequest,
  platform: AppServices["nativeBridge"]["capabilities"]["platform"],
  status: StatusController,
  t: TFunction,
): string | undefined {
  if (request.kind === "retry") return request.sessionID;
  const parsed =
    request.submission.kind === "url"
      ? parseSessionLink(
          request.submission.value,
          request.submission.source === "os" && platform === "macos" ? "normalized_os" : "raw",
        )
      : undefined;
  if (parsed?.kind === "valid") return parsed.sessionID;
  showNavigationError(status, t, t("app.sessionLink.invalid"));
}

type SessionLinkLookupInput = Readonly<{
  api: Pick<AppServices["api"], "resolveSessionLink">;
  logger: AppServices["logger"];
  openSessionChat: AppNavigation["openSessionChat"];
  retry(sessionID: string): void;
  sessionID: string;
  status: StatusController;
  t: TFunction;
}>;

async function lookupSessionLink(input: SessionLinkLookupInput): Promise<void> {
  const { api, logger, openSessionChat, retry, sessionID, status, t } = input;
  const attemptID = `session-link-${crypto.randomUUID()}`;
  const loadingID = `${attemptID}-loading`;
  showStatusLoadingToast(loadingID);
  try {
    const resolution = await api.resolveSessionLink(sessionID);
    if (resolution.kind === "unavailable") {
      status.push({
        id: attemptID,
        tone: "danger",
        title: t("app.sessionLink.unavailable"),
      });
      return;
    }
    await openSessionChat({
      projectID: resolution.projectID,
      sessionID: resolution.sessionID,
    });
    return;
  } catch (error) {
    await logger.append("warn", "Session link lookup failed.", {
      error: errorMessage(error),
    });
    showNavigationError(status, t, errorMessage(error), {
      id: attemptID,
      actionLabel: t("app.retry"),
      onAction: () => {
        status.dismiss(attemptID);
        retry(sessionID);
      },
    });
  } finally {
    dismissStatusToast(loadingID);
  }
}
