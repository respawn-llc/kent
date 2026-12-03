import { useMemo, type ReactNode } from "react";
import { useAtomSuspense } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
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
import type { StartupViewModel } from "@/features/startup";
import type { TFunction } from "i18next";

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
  const lookupSession = useStableCallback(async (sessionID: string) =>
    lookupSessionLink({ api, logger, navigation, sessionID, status, t }),
  );
  const submitSessionLink = useStableCallback(async (submission: SessionLinkSubmission) => {
    if (startup.kind === "loading") {
      const initialAttempt = await startup.initialAttempt;
      if (initialAttempt.kind !== "ready") return;
    } else if (startup.kind !== "ready") {
      return;
    }

    if (submission.kind === "malformed") {
      status.push({
        id: `session-link-invalid-${crypto.randomUUID()}`,
        tone: "danger",
        title: t("states.error"),
        body: t("app.sessionLink.invalid"),
      });
      return;
    }

    const mode =
      submission.source === "os" && nativeBridge.capabilities.platform === "macos" ? "normalized_os" : "raw";
    const parsed = parseSessionLink(submission.value, mode);
    if (parsed.kind === "invalid") {
      status.push({
        id: `session-link-invalid-${crypto.randomUUID()}`,
        tone: "danger",
        title: t("states.error"),
        body: t("app.sessionLink.invalid"),
      });
      return;
    }
    await lookupSession(parsed.sessionID);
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

type SessionLinkLookupInput = Readonly<{
  api: Pick<AppServices["api"], "resolveSessionLink">;
  logger: AppServices["logger"];
  navigation: Pick<AppNavigation, "openSessionChat">;
  sessionID: string;
  status: StatusController;
  t: TFunction;
}>;

async function lookupSessionLink(input: SessionLinkLookupInput): Promise<void> {
  const { api, logger, navigation, sessionID, status, t } = input;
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
        void lookupSessionLink(input);
      },
    });
  } finally {
    dismissStatusToast(loadingID);
  }
}
