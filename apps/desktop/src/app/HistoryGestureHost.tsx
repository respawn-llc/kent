import { useRouter } from "@tanstack/react-router";
import { ArrowLeft, ArrowRight } from "lucide-react";
import {
  createContext,
  useCallback,
  useContext,
  useLayoutEffect,
  useMemo,
  type CSSProperties,
  type ReactNode,
} from "react";
import { useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Stream from "effect/Stream";
import { useTranslation } from "react-i18next";

import type { NativeHistoryGesturePolicy, NativeHistoryGestureProgress } from "@app/native-bridge";
import { errorMessage } from "@/api";
import { useAppServices, useStatusController } from "@/app-facade";
import { islandSurfaceClassName } from "@/ui";
import type { SidebarStackEntry } from "./sidebarStack";

import "./HistoryGestureHost.css";

type HistoryGestureIslandStyle = CSSProperties & Readonly<Record<"--history-gesture-progress", number>>;
type SidebarPresentationBoundary = SidebarStackEntry["Boundary"];
type SidebarDismissalDelivery = Readonly<{
  event: NativeHistoryGestureProgress;
  presentation: SidebarPresentationBoundary;
}>;
type SidebarGestureOwner =
  | Readonly<{ kind: "active"; presentation: SidebarPresentationBoundary }>
  | Readonly<{ kind: "discarding"; presentation: SidebarPresentationBoundary }>;
type SidebarDismissalContextValue = Readonly<{
  delivery: Atom.Atom<SidebarDismissalDelivery | null>;
  bind(presentation: SidebarPresentationBoundary): void;
  consume(presentation: SidebarPresentationBoundary): void;
  unbind(presentation: SidebarPresentationBoundary): void;
}>;

const SidebarDismissalContext = createContext<SidebarDismissalContextValue | null>(null);
const emptySidebarDismissal = Atom.make<SidebarDismissalDelivery | null>(null);

const inactivePolicy: NativeHistoryGesturePolicy = {
  overlayPresented: true,
  canGoBack: false,
  canGoForward: false,
  protectedSurfaces: [],
  sidebar: null,
};

export function HistoryGestureHost({
  children,
  policy,
}: Readonly<{
  children: ReactNode;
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
    const currentSidebarPresentation = Atom.writable(
      (get): SidebarPresentationBoundary | null =>
        Option.getOrElse(get.self<SidebarPresentationBoundary | null>(), () => null),
      (get, value: SidebarPresentationBoundary | null) => {
        get.setSelf(value);
      },
    );
    const sidebarDismissalOwner = Atom.writable(
      (get): SidebarGestureOwner | null =>
        Option.getOrElse(get.self<SidebarGestureOwner | null>(), () => null),
      (get, value: SidebarGestureOwner | null) => {
        get.setSelf(value);
      },
    );
    const sidebarDismissal = Atom.writable(
      (get): SidebarDismissalDelivery | null =>
        Option.getOrElse(get.self<SidebarDismissalDelivery | null>(), () => null),
      (get, value: SidebarDismissalDelivery | null) => {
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
    const bindSidebarPresentation = Atom.fn<SidebarPresentationBoundary>()((presentation, get) =>
      Effect.sync(() => {
        get.set(sidebarDismissal, null);
        get.set(currentSidebarPresentation, presentation);
      }),
    );
    const unbindSidebarPresentation = Atom.fn<SidebarPresentationBoundary>()((presentation, get) =>
      Effect.sync(() => {
        if (get(currentSidebarPresentation) === presentation) {
          get.set(currentSidebarPresentation, null);
          get.set(sidebarDismissal, null);
        }
      }),
    );
    const consumeSidebarDismissal = Atom.fn<SidebarPresentationBoundary>()((presentation, get) =>
      Effect.sync(() => {
        if (get(currentSidebarPresentation) === presentation) {
          get.set(sidebarDismissal, null);
        }
      }),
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
        get.mount(currentSidebarPresentation);
        get.mount(sidebarDismissalOwner);
        get.mount(sidebarDismissal);
        return nativeBridge.window
          .historyGestureProgress(async () => logger.reportObservationOverflow("history-gesture-progress"))
          .pipe(
            Stream.runForEach((event) =>
              Effect.sync(() => {
                const activePolicy = get.once(currentPolicy);
                if (event.intent.kind === "sidebarDismissal") {
                  routeSidebarDismissal(event, activePolicy, get, {
                    currentPresentation: currentSidebarPresentation,
                    delivery: sidebarDismissal,
                    owner: sidebarDismissalOwner,
                  });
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
    return {
      bindSidebarPresentation,
      consumeSidebarDismissal,
      events,
      gesture,
      sidebarDismissal,
      updatePolicy,
      unbindSidebarPresentation,
    };
  }, [logger, nativeBridge.window, router.history, status, t]);

  const updatePolicy = useAtomSet(model.updatePolicy, { mode: "value" });
  const bindSidebarPresentation = useAtomSet(model.bindSidebarPresentation, { mode: "value" });
  const consumeSidebarDismissal = useAtomSet(model.consumeSidebarDismissal, { mode: "value" });
  const unbindSidebarPresentation = useAtomSet(model.unbindSidebarPresentation, { mode: "value" });
  const sidebarDismissalContext = useMemo(
    () => ({
      bind: bindSidebarPresentation,
      delivery: model.sidebarDismissal,
      consume: consumeSidebarDismissal,
      unbind: unbindSidebarPresentation,
    }),
    [bindSidebarPresentation, consumeSidebarDismissal, model.sidebarDismissal, unbindSidebarPresentation],
  );
  const gesture = useAtomValue(model.gesture);
  useAtomSuspense(model.events);

  useLayoutEffect(() => {
    updatePolicy(policy);
  }, [policy, updatePolicy]);

  return (
    <SidebarDismissalContext.Provider value={sidebarDismissalContext}>
      {children}
      <HistoryGestureArrow gesture={gesture} overlayPresented={policy.overlayPresented} />
    </SidebarDismissalContext.Provider>
  );
}

function HistoryGestureArrow({
  gesture,
  overlayPresented,
}: Readonly<{
  gesture: NativeHistoryGestureProgress | null;
  overlayPresented: boolean;
}>) {
  if (gesture?.intent.kind !== "history" || overlayPresented) {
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

type SidebarGestureAtoms = Readonly<{
  currentPresentation: Atom.Atom<SidebarPresentationBoundary | null>;
  delivery: Atom.Writable<SidebarDismissalDelivery | null>;
  owner: Atom.Writable<SidebarGestureOwner | null>;
}>;
type SidebarDismissalTransition = Readonly<{
  atoms: SidebarGestureAtoms;
  currentPresentation: SidebarPresentationBoundary | null;
  event: NativeHistoryGestureProgress;
  get: Atom.AtomContext;
  owner: SidebarGestureOwner | null;
  policy: NativeHistoryGesturePolicy;
}>;

function routeSidebarDismissal(
  event: NativeHistoryGestureProgress,
  policy: NativeHistoryGesturePolicy,
  get: Atom.AtomContext,
  atoms: SidebarGestureAtoms,
): void {
  const currentPresentation = get.once(atoms.currentPresentation);
  const owner = get.once(atoms.owner);
  const transition = { atoms, currentPresentation, event, get, owner, policy };
  if (event.phase === "tracking") {
    routeSidebarTracking(transition);
    return;
  }
  routeSidebarTerminal(transition);
}

function routeSidebarTracking(transition: SidebarDismissalTransition): void {
  const { atoms, currentPresentation, event, get, owner: existingOwner, policy } = transition;
  const owner =
    existingOwner ??
    (currentPresentation === null ? null : { kind: "active", presentation: currentPresentation });
  if (owner === null) {
    return;
  }
  if (owner.kind === "discarding") {
    return;
  }
  const ownsPresentation = owner.presentation === currentPresentation;
  const closeAvailable = policy.sidebar?.closeAvailable === true;
  if (ownsPresentation && closeAvailable && !policy.overlayPresented) {
    get.set(atoms.delivery, { presentation: owner.presentation, event });
    get.set(atoms.owner, owner);
    return;
  }
  const previousDelivery = get.once(atoms.delivery);
  if (shouldCancelSidebarTracking(ownsPresentation, policy, previousDelivery, owner.presentation)) {
    get.set(atoms.delivery, {
      presentation: owner.presentation,
      event: cancelSidebarGesture(event),
    });
  } else {
    clearSidebarDismissalDelivery(get, atoms, owner.presentation);
  }
  get.set(atoms.owner, { kind: "discarding", presentation: owner.presentation });
}

function routeSidebarTerminal(transition: SidebarDismissalTransition): void {
  const { atoms, currentPresentation, event, get, owner, policy } = transition;
  get.set(atoms.owner, null);
  if (owner === null) {
    return;
  }
  if (owner.kind === "discarding") {
    preserveOrClearSidebarCancellation(get, atoms, currentPresentation, owner.presentation);
    return;
  }
  if (owner.presentation !== currentPresentation) {
    clearSidebarDismissalDelivery(get, atoms, owner.presentation);
    return;
  }
  get.set(atoms.delivery, {
    presentation: owner.presentation,
    event:
      policy.overlayPresented || policy.sidebar?.closeAvailable !== true
        ? cancelSidebarGesture(event)
        : event,
  });
}

function shouldCancelSidebarTracking(
  ownsPresentation: boolean,
  policy: NativeHistoryGesturePolicy,
  previousDelivery: SidebarDismissalDelivery | null,
  presentation: SidebarPresentationBoundary,
): boolean {
  return (
    ownsPresentation &&
    (policy.overlayPresented ||
      (previousDelivery?.presentation === presentation && previousDelivery.event.phase === "tracking"))
  );
}

function preserveOrClearSidebarCancellation(
  get: Atom.AtomContext,
  atoms: SidebarGestureAtoms,
  currentPresentation: SidebarPresentationBoundary | null,
  presentation: SidebarPresentationBoundary,
): void {
  const delivery = get.once(atoms.delivery);
  if (
    presentation === currentPresentation &&
    delivery?.presentation === presentation &&
    delivery.event.phase === "cancelled"
  ) {
    return;
  }
  clearSidebarDismissalDelivery(get, atoms, presentation);
}

function clearSidebarDismissalDelivery(
  get: Atom.AtomContext,
  atoms: SidebarGestureAtoms,
  presentation: SidebarPresentationBoundary,
): void {
  if (get.once(atoms.delivery)?.presentation === presentation) {
    get.set(atoms.delivery, null);
  }
}

export function useSidebarDismissalGesture(presentation: SidebarPresentationBoundary): Readonly<{
  event: NativeHistoryGestureProgress | null;
  bind(): void;
  consume(): void;
  unbind(): void;
}> {
  const context = useContext(SidebarDismissalContext);
  const delivery = useAtomValue(context?.delivery ?? emptySidebarDismissal);
  const bind = useCallback(() => {
    context?.bind(presentation);
  }, [context, presentation]);
  const consume = useCallback(() => {
    context?.consume(presentation);
  }, [context, presentation]);
  const unbind = useCallback(() => {
    context?.unbind(presentation);
  }, [context, presentation]);
  return {
    event: delivery?.presentation === presentation ? delivery.event : null,
    bind,
    consume,
    unbind,
  };
}

function cancelSidebarGesture(event: NativeHistoryGestureProgress): NativeHistoryGestureProgress {
  return { ...event, progress: 0, phase: "cancelled" };
}
