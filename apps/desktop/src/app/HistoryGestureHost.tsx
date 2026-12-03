import { useRouter } from "@tanstack/react-router";
import { ArrowLeft, ArrowRight } from "lucide-react";
import { useLayoutEffect, useMemo } from "react";
import { useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";
import type { CSSProperties } from "react";
import { useTranslation } from "react-i18next";

import type { NativeHistoryGesturePolicy, NativeHistoryGestureProgress } from "@app/native-bridge";
import { errorMessage } from "@/api";
import { useAppServices, useStatusController } from "@/app-facade";
import { islandSurfaceClassName } from "@/ui";

import "./HistoryGestureHost.css";

type HistoryGestureIslandStyle = CSSProperties & Readonly<Record<"--history-gesture-progress", number>>;

const inactivePolicy: NativeHistoryGesturePolicy = {
  overlayPresented: true,
  canGoBack: false,
  canGoForward: false,
  protectedSurfaces: [],
  sidebar: null,
};

export function HistoryGestureHost({
  onSidebarGesture,
  policy,
}: Readonly<{
  onSidebarGesture(event: NativeHistoryGestureProgress): void;
  policy: NativeHistoryGesturePolicy;
}>) {
  const { logger, nativeBridge } = useAppServices();
  const status = useStatusController();
  const { t } = useTranslation();
  const router = useRouter();

  const model = useMemo(() => {
    const currentPolicy = Atom.writable(
      (get): NativeHistoryGesturePolicy =>
        Option.getOrElse(get.self<NativeHistoryGesturePolicy>(), () => inactivePolicy),
      (get, value: NativeHistoryGesturePolicy) => {
        get.setSelf(value);
      },
    );
    const gesture = Atom.writable(
      (get): NativeHistoryGestureProgress | null =>
        Option.getOrElse(get.self<NativeHistoryGestureProgress | null>(), () => null),
      (get, value: NativeHistoryGestureProgress | null) => {
        get.setSelf(value);
      },
    );
    const updatePolicy = Atom.fn<NativeHistoryGesturePolicy>()((nextPolicy, get) =>
      Effect.gen(function* () {
        get.set(currentPolicy, nextPolicy);
        yield* Effect.tryPromise(async () => nativeBridge.window.updateHistoryGesturePolicy(nextPolicy)).pipe(
          Effect.catch((error) =>
            Effect.promise(async () =>
              logger.append("warn", "Updating native history gesture policy failed.", {
                error: errorMessage(error),
              }),
            ),
          ),
        );
      }),
    );
    const events = Atom.make(
      (get) => {
        // Keep this imperative-only state alive without restarting the native stream on writes.
        get.mount(currentPolicy);
        return nativeBridge.window
          .historyGestureProgress(async () => logger.reportObservationOverflow("history-gesture-progress"))
          .pipe(
            Stream.runForEach((event) =>
              Effect.sync(() => {
                const activePolicy = get.once(currentPolicy);
                if (event.intent.kind === "sidebarDismissal") {
                  onSidebarGesture(
                    !activePolicy.overlayPresented && activePolicy.sidebar?.closeAvailable
                      ? event
                      : { ...event, progress: 0, phase: "cancelled" },
                  );
                  get.set(gesture, null);
                  return;
                }
                const available =
                  !activePolicy.overlayPresented &&
                  (event.intent.direction === "back" ? activePolicy.canGoBack : activePolicy.canGoForward);
                if (!available) {
                  get.set(gesture, null);
                  return;
                }
                if (event.phase === "tracking") {
                  get.set(gesture, event);
                  return;
                }
                get.set(gesture, null);
                if (event.phase === "completed") {
                  if (event.intent.direction === "back") {
                    router.history.back();
                  } else {
                    router.history.forward();
                  }
                }
              }),
            ),
            Effect.catch((error) =>
              Effect.gen(function* () {
                yield* Effect.sync(() => {
                  status.push({
                    id: "history-gesture-observation-failed",
                    tone: "warning",
                    title: t("app.historyGestureUnavailable"),
                    body: t("app.historyGestureUnavailableHelp"),
                  });
                });
                yield* Effect.promise(async () =>
                  logger.append("warn", "Native history gesture observation failed.", {
                    error: errorMessage(error),
                  }),
                );
              }),
            ),
            Effect.as(null),
          );
      },
      { initialValue: null },
    );
    return { events, gesture, updatePolicy };
  }, [logger, nativeBridge.window, onSidebarGesture, router.history, status, t]);

  const updatePolicy = useAtomSet(model.updatePolicy, { mode: "value" });
  const gesture = useAtomValue(model.gesture);
  useAtomSuspense(model.events);

  useLayoutEffect(() => {
    updatePolicy(policy);
  }, [policy, updatePolicy]);

  if (gesture?.intent.kind !== "history" || policy.overlayPresented) {
    return null;
  }
  const back = gesture.intent.direction === "back";
  const Arrow = back ? ArrowLeft : ArrowRight;
  const islandStyle: HistoryGestureIslandStyle = {
    "--history-gesture-progress": gesture.progress,
  };
  return (
    <div
      aria-hidden="true"
      className={`history-gesture-island app-region-no-drag pointer-events-none fixed top-1/2 z-50 grid -translate-y-1/2 place-items-center rounded-full border border-[var(--color-outline)] text-[var(--color-on-island)] shadow-[var(--shadow-island-2)] ${back ? "left-[var(--space-4)]" : "right-[var(--space-4)]"} ${islandSurfaceClassName(2)}`}
      style={islandStyle}
    >
      <Arrow aria-hidden="true" className="history-gesture-icon" strokeWidth={1.75} />
    </div>
  );
}
