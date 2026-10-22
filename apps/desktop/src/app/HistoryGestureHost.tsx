import { useRouter } from "@tanstack/react-router";
import { ArrowLeft, ArrowRight } from "lucide-react";
import { useLayoutEffect, useMemo } from "react";
import { useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";

import type { NativeHistoryGesturePolicy, NativeHistoryGestureProgress } from "@app/native-bridge";
import { errorMessage } from "@/api";
import { useAppServices } from "@/app-facade";
import { islandSurfaceClassName } from "@/ui";

const inactivePolicy: NativeHistoryGesturePolicy = {
  overlayPresented: true,
  canGoBack: false,
  canGoForward: false,
  protectedSurfaces: [],
};

export function HistoryGestureHost({ policy }: Readonly<{ policy: NativeHistoryGesturePolicy }>) {
  const { logger, nativeBridge } = useAppServices();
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
      (get) =>
        nativeBridge.window
          .historyGestureProgress(async () => logger.reportObservationOverflow("history-gesture-progress"))
          .pipe(
            Stream.runForEach((event) =>
              Effect.sync(() => {
                const activePolicy = get.get(currentPolicy);
                const available =
                  !activePolicy.overlayPresented &&
                  (event.direction === "back" ? activePolicy.canGoBack : activePolicy.canGoForward);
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
                  if (event.direction === "back") {
                    router.history.back();
                  } else {
                    router.history.forward();
                  }
                }
              }),
            ),
            Effect.catch((error) =>
              Effect.promise(async () =>
                logger.append("warn", "Native history gesture observation failed.", {
                  error: errorMessage(error),
                }),
              ),
            ),
            Effect.as(null),
          ),
      { initialValue: null },
    );
    return { events, gesture, updatePolicy };
  }, [logger, nativeBridge.window, router.history]);

  const updatePolicy = useAtomSet(model.updatePolicy, { mode: "value" });
  const gesture = useAtomValue(model.gesture);
  useAtomSuspense(model.events);

  useLayoutEffect(() => {
    updatePolicy(policy);
  }, [policy, updatePolicy]);

  if (gesture === null || policy.overlayPresented) {
    return null;
  }
  const back = gesture.direction === "back";
  const Arrow = back ? ArrowLeft : ArrowRight;
  const size = Math.round(24 + gesture.progress * 24);
  return (
    <div
      aria-hidden="true"
      className={`app-region-no-drag pointer-events-none fixed top-1/2 z-50 grid -translate-y-1/2 place-items-center rounded-full border border-[var(--color-outline)] text-[var(--color-on-island)] shadow-[var(--shadow-island-2)] backdrop-blur-[20px] ${back ? "left-[var(--space-4)]" : "right-[var(--space-4)]"} ${islandSurfaceClassName(2)}`}
      style={{
        width: size,
        height: size,
        opacity: 0.2 + gesture.progress * 0.8,
      }}
    >
      <Arrow aria-hidden="true" size={Math.round(14 + gesture.progress * 10)} strokeWidth={1.75} />
    </div>
  );
}
