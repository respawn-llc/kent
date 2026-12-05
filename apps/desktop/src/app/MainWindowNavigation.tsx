import { useMemo, type ReactNode } from "react";
import { useAtomSet, useAtomSuspense } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import {
  parseSessionLink,
  SessionLinkActionProvider,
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

type SessionLinkActionRequest =
  | Readonly<{ kind: "submission"; submission: SessionLinkSubmission }>
  | Readonly<{ kind: "retry"; sessionID: string }>;
type SessionLinkDispatch = (request: SessionLinkActionRequest) => void;
type SessionLinkActionInput = Readonly<{
  dispatch: SessionLinkDispatch;
  request: SessionLinkActionRequest;
}>;

export function MainWindowNavigation({
  children,
  startup,
}: Readonly<{ children: ReactNode; startup: StartupViewModel }>) {
  const { api, logger, nativeBridge } = useAppServices();
  const navigation = useAppNavigation();
  const status = useStatusController();
  const { t } = useTranslation();
  const reportFailure = useStableCallback((error: unknown) => {
    status.push({
      id: `main-window-navigation-error-${crypto.randomUUID()}`,
      tone: "danger",
      title: t("states.error"),
      body: errorMessage(error),
    });
  });
  const sessionLinkAction = useMemo(
    () =>
      Atom.fn<SessionLinkActionInput>()(
        (input, get) =>
          Effect.gen(function* () {
            let startupState = get(startup.state);
            if (startupState.kind === "loading") {
              startupState = yield* awaitStartupTerminal(get, startup.state);
            }
            if (startupState.kind !== "ready") return;

            const sessionID = sessionIDForRequest(
              input.request,
              nativeBridge.capabilities.platform,
              status,
              t,
            );
            if (sessionID === undefined) return;
            yield* Effect.tryPromise(async () =>
              lookupSessionLink({
                api,
                dispatch: input.dispatch,
                logger,
                navigation,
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
    [api, logger, nativeBridge.capabilities.platform, navigation, reportFailure, startup.state, status, t],
  );
  const setSessionLinkAction = useAtomSet(sessionLinkAction, { mode: "value" });
  const dispatchSessionLink = useMemo(
    () => createSessionLinkDispatch(setSessionLinkAction),
    [setSessionLinkAction],
  );
  const submitSessionLink = useStableCallback(async (submission: SessionLinkSubmission) => {
    dispatchSessionLink({ kind: "submission", submission });
  });
  const handle = useStableCallback(async (destination: NativeMainNavigation) => {
    if (destination.kind === "sessionLink") {
      dispatchSessionLink({
        kind: "submission",
        submission: {
          kind: "url",
          source: destination.source === "os" ? "os" : "raw",
          value: destination.url,
        },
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

function createSessionLinkDispatch(setAction: (input: SessionLinkActionInput) => void): SessionLinkDispatch {
  function dispatch(request: SessionLinkActionRequest): void {
    setAction({ dispatch, request });
  }
  return dispatch;
}

function sessionIDForRequest(
  request: SessionLinkActionRequest,
  platform: AppServices["nativeBridge"]["capabilities"]["platform"],
  status: StatusController,
  t: TFunction,
): string | undefined {
  if (request.kind === "retry") return request.sessionID;
  const submission = request.submission;
  if (submission.kind === "malformed") {
    showInvalidSessionLink(status, t);
    return undefined;
  }
  const mode = submission.source === "os" && platform === "macos" ? "normalized_os" : "raw";
  const parsed = parseSessionLink(submission.value, mode);
  if (parsed.kind === "invalid") {
    showInvalidSessionLink(status, t);
    return undefined;
  }
  return parsed.sessionID;
}

function showInvalidSessionLink(status: StatusController, t: TFunction): void {
  status.push({
    id: `session-link-invalid-${crypto.randomUUID()}`,
    tone: "danger",
    title: t("states.error"),
    body: t("app.sessionLink.invalid"),
  });
}

function awaitStartupTerminal(
  get: Atom.FnContext,
  state: StartupViewModel["state"],
): Effect.Effect<StartupState> {
  return Stream.filter(get.stream(state), (current) => current.kind !== "loading").pipe(
    Stream.runHead,
    Effect.flatMap(
      Option.match({
        onNone: () => Effect.die(new Error("Startup state observation completed before a terminal result.")),
        onSome: Effect.succeed,
      }),
    ),
  );
}

type SessionLinkLookupInput = Readonly<{
  api: Pick<AppServices["api"], "resolveSessionLink">;
  dispatch: SessionLinkDispatch;
  logger: AppServices["logger"];
  navigation: Pick<AppNavigation, "openSessionChat">;
  sessionID: string;
  status: StatusController;
  t: TFunction;
}>;

async function lookupSessionLink(input: SessionLinkLookupInput): Promise<void> {
  const { api, dispatch, logger, navigation, sessionID, status, t } = input;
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
    await navigation.openSessionChat({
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
        dispatch({ kind: "retry", sessionID });
      },
    });
  } finally {
    dismissStatusToast(loadingID);
  }
}
