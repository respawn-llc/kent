import { useMemo, useState, type ReactNode } from "react";
import { useAtomSuspense } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AtomRegistry from "effect/reactivity/AtomRegistry";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/api";
import {
  parseSessionLink,
  useAppNavigation,
  useAppServices,
  useStatusController,
  type AppNavigation,
  type AppServices,
  type StatusController,
} from "@/app-facade";
import { useStableCallback } from "@/ui";
import type { NativeMainNavigation } from "@app/native-bridge";
import type { StartupViewModel } from "@/features/startup";
import type { TFunction } from "i18next";

export function MainWindowNavigation({
  children,
  startup,
}: Readonly<{
  children: ReactNode;
  startup: Pick<StartupViewModel, "state" | "target">;
}>) {
  const { logger, nativeBridge } = useAppServices();
  const startupState = startup.state;
  const startupTarget = startup.target;
  const navigation = useAppNavigation();
  const status = useStatusController();
  const { t } = useTranslation();
  const [sessionLinkNavigationOrder] = useState(() => ({ next: 0, lastOpened: 0 }));
  const reportFailure = useStableCallback((error: unknown) => {
    showNavigationError(status, t, errorMessage(error), "main-window-navigation-error");
  });
  const openSessionChat = useStableCallback(navigation.openSessionChat);
  const handle = useStableCallback(
    async (destination: Exclude<NativeMainNavigation, { kind: "sessionLink" }>) => {
      await nativeBridge.window.focusMain();
      if (destination.kind === "home") {
        await navigation.openHome();
      } else if (destination.kind === "sessionChat") {
        await navigation.openSessionChat(destination);
      } else {
        await navigation.openTask(destination.taskID);
      }
    },
  );
  const model = useMemo(() => {
    const action = Atom.fn<NativeMainNavigation>()(
      (destination, get) =>
        Effect.gen(function* () {
          if (destination.kind === "sessionLink") {
            const sessionID = sessionIDForLink(destination.url, status, t);
            if (sessionID === undefined) return null;
            const requestOrder = ++sessionLinkNavigationOrder.next;

            const startupResult = yield* AtomRegistry.toStream(get.registry, startupState).pipe(
              Stream.filter((state) => state.kind !== "loading"),
              Stream.runHead,
              Effect.map(Option.getOrThrowWith(() => new Error("Startup state observation ended early."))),
            );
            if (startupResult.kind !== "ready") return null;

            yield* Effect.tryPromise(async () =>
              lookupSessionLink({
                api: startupTarget().api,
                logger,
                openSessionChat,
                sessionID,
                status,
                t,
                canOpenSession() {
                  if (requestOrder < sessionLinkNavigationOrder.lastOpened) return false;
                  sessionLinkNavigationOrder.lastOpened = requestOrder;
                  return true;
                },
              }),
            );
            return null;
          }

          yield* Effect.tryPromise(async () => handle(destination));
          return null;
        }).pipe(
          Effect.catch((error) =>
            Effect.sync(() => {
              if (destination.kind === "sessionLink") {
                showNavigationError(status, t, errorMessage(error));
              } else {
                reportFailure(error.cause);
              }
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
  }, [
    logger,
    nativeBridge.window,
    openSessionChat,
    sessionLinkNavigationOrder,
    startupState,
    startupTarget,
    status,
    t,
    handle,
    reportFailure,
  ]);
  useAtomSuspense(model.requests);
  return <>{children}</>;
}

function sessionIDForLink(url: string, status: StatusController, t: TFunction): string | undefined {
  const parsed = parseSessionLink(url);
  if (parsed.kind === "valid") return parsed.sessionID;
  showNavigationError(status, t, t("app.sessionLink.invalid"));
}

type SessionLinkLookupInput = Readonly<{
  api: Pick<AppServices["api"], "resolveSessionLink">;
  logger: AppServices["logger"];
  openSessionChat: AppNavigation["openSessionChat"];
  sessionID: string;
  status: StatusController;
  t: TFunction;
  canOpenSession(): boolean;
}>;

async function lookupSessionLink(input: SessionLinkLookupInput): Promise<void> {
  const { api, canOpenSession, logger, openSessionChat, sessionID, status, t } = input;
  const attemptID = `session-link-${crypto.randomUUID()}`;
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
    if (!canOpenSession()) return;
    await openSessionChat({
      projectID: resolution.projectID,
      sessionID: resolution.sessionID,
    });
  } catch (error) {
    await logger.append("warn", "Session link lookup failed.", {
      error: errorMessage(error),
    });
    showNavigationError(status, t, t("app.sessionLink.openFailed"));
  }
}

function showNavigationError(
  status: StatusController,
  t: TFunction,
  body: string,
  id = `main-window-navigation-error-${crypto.randomUUID()}`,
): void {
  status.push({
    id,
    tone: "danger",
    title: t("states.error"),
    body,
  });
}
