import { useMemo, type ReactNode } from "react";
import { useAtomSet, useAtomSuspense } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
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
import type { StartupState, StartupViewModel } from "@/features/startup";
import type { TFunction } from "i18next";

type SessionLinkActionRequest = Readonly<{ retry: (sessionID: string) => void }> &
  (
    | Readonly<{ kind: "submission"; submission: SessionLinkSubmission }>
    | Readonly<{ kind: "retry"; sessionID: string }>
  );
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
  const sessionLinkAction = useMemo(
    () =>
      Atom.fn<SessionLinkActionRequest>()(
        (request, get) =>
          Effect.gen(function* () {
            const startupState = yield* awaitStartupTerminal(get.registry, startup.state);
            if (startupState.kind !== "ready") return;

            const sessionID = sessionIDForRequest(request, nativeBridge.capabilities.platform, status, t);
            if (sessionID === undefined) return;
            yield* Effect.tryPromise(async () =>
              lookupSessionLink({
                api,
                retry: request.retry,
                logger,
                openSessionChat,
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
          ),
        { concurrent: true },
      ),
    [
      api,
      logger,
      nativeBridge.capabilities.platform,
      openSessionChat,
      reportFailure,
      startup.state,
      status,
      t,
    ],
  );
  const setSessionLinkAction = useAtomSet(sessionLinkAction, { mode: "value" });
  const retrySessionLink = createSessionLinkRetry(setSessionLinkAction);
  const submitSessionLink = useStableCallback(async (submission: SessionLinkSubmission) => {
    setSessionLinkAction({ kind: "submission", submission, retry: retrySessionLink });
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
      (get) =>
        nativeBridge.window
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
          ),
      { initialValue: null },
    );
    return { action, requests };
  }, [nativeBridge.window, logger, handle, reportFailure]);
  useAtomSuspense(model.requests);
  return <SessionLinkActionProvider action={submitSessionLink}>{children}</SessionLinkActionProvider>;
}

function awaitStartupTerminal(
  registry: Atom.FnContext["registry"],
  startupState: StartupViewModel["state"],
): Effect.Effect<StartupState> {
  const current = registry.get(startupState);
  if (current.kind !== "loading") return Effect.succeed(current);
  return Effect.callback((resume) => {
    const unsubscribe = registry.subscribe(startupState, (state) => {
      if (state.kind === "loading") return;
      resume(Effect.succeed(state));
    });
    return Effect.sync(unsubscribe);
  });
}

function createSessionLinkRetry(setAction: (request: SessionLinkActionRequest) => void) {
  return function retry(sessionID: string) {
    setAction({ kind: "retry", sessionID, retry });
  };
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
  retry: (sessionID: string) => void;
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
  } catch (error) {
    await logger.append("warn", "Session link lookup failed.", {
      error: errorMessage(error),
    });
    status.push({
      id: attemptID,
      tone: "danger",
      title: t("states.error"),
      body: errorMessage(error),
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
