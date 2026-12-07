import { ArrowLeft, X } from "lucide-react";
import { sidebarProtectedMain } from "./sidebarMainPane";
import {
  animate,
  motion,
  useMotionValue,
  type AnimationPlaybackControls,
  type MotionValue,
} from "motion/react";
import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent,
  type PointerEvent,
  type ReactNode,
} from "react";
import { useTranslation } from "react-i18next";

import type { NativeHistoryGestureProgress } from "@app/native-bridge";
import { cx, IconTooltipButton, useHistoryGestureSidebarRef, useReducedMotion } from "@/ui";
import { SidebarHeaderActionProvider, SidebarHeaderActionSlot } from "@/app-facade";
import { useSidebarDismissalGesture as useSidebarDismissalDelivery } from "./HistoryGestureHost";
import { SidebarDestinationView } from "./sidebarDestinations";
import { SidebarHeaderOffsetContext } from "@/app-facade";
import { sidebarTitle } from "@/app-facade";
import { sidebarSizePreference } from "@/app-facade";
import { useSidebarShell } from "@/app-facade";
import { useSidebarCurrentPage } from "./sidebarPageContext";
import {
  sidebarMaxWidthRatio,
  sidebarDismissThresholdPx,
  sidebarMinWidthPx,
  sidebarResizeBoundsForShellWidth,
  sidebarResizeStepPx,
  sidebarShiftResizeBoundsForCurrentLayout,
  resolveSidebarWidth,
  type SidebarDestination,
  type SidebarMode,
  type SidebarNavigationOutcome,
  type SidebarPhase,
  type SidebarResizeBounds,
} from "@/app-facade";

export function SidebarHost() {
  const currentPage = useSidebarCurrentPage();
  const { activeDestination } = useSidebarShell();
  if (activeDestination === null) {
    return null;
  }
  const PageBoundary = requireCurrentPage(currentPage).Boundary;
  return (
    <SidebarHeaderActionProvider>
      <PageBoundary>
        <SidebarPresentation />
      </PageBoundary>
    </SidebarHeaderActionProvider>
  );
}

function SidebarPresentation() {
  const { t } = useTranslation();
  const currentPage = useSidebarCurrentPage();
  const {
    activeDestination,
    back,
    backAvailable,
    canGoBack,
    close,
    closeAvailable,
    phase,
    resize,
    sidebarWidthPx,
    transitionDirection,
  } = useSidebarShell();
  const destination = requireActiveDestination(activeDestination);
  const openPage = requireCurrentPage(currentPage);
  const sizePreference = useMemo(() => sidebarSizePreference(destination), [destination]);
  const titleId = useId();
  const sidebarRef = useRef<HTMLElement | null>(null);
  const gestureSidebarRef = useHistoryGestureSidebarRef<HTMLElement>(
    closeAvailable && phase === "open",
    sidebarRef,
  );
  const { sidebarOffset, gestureClosing, handleGesture } = useSidebarDismissalMotion({
    close,
    closeAvailable,
    phase,
    width: sidebarWidthPx,
  });
  const headerRef = useRef<HTMLElement | null>(null);
  const [headerOffsetPx, setHeaderOffsetPx] = useState(0);
  const resizeDragRef = useRef<SidebarResizeDrag | null>(null);
  const [resizing, setResizing] = useState(false);
  const mode = destination.mode ?? "shift";
  const [resizeBounds, setResizeBounds] = useState(() =>
    sidebarResizeBoundsForShellWidth(fallbackSidebarShellWidth(), sizePreference),
  );

  const sidebarStyle = useMemo<SidebarStyle>(
    () => ({
      "--app-sidebar-header-height": `${headerOffsetPx.toString()}px`,
      "--app-sidebar-inset": "var(--space-2)",
      "--app-sidebar-width": `${sidebarWidthPx.toString()}px`,
    }),
    [headerOffsetPx, sidebarWidthPx],
  );

  const resizeTo = useCallback(
    (widthPx: number) => {
      if (widthPx < sidebarDismissThresholdPx) {
        close();
        return;
      }
      const nextBounds = sidebarResizeBounds(sidebarRef.current, mode, sizePreference);
      if (nextBounds.maxWidthPx < sidebarDismissThresholdPx) {
        close();
        return;
      }
      setResizeBounds(nextBounds);
      resize(resolveSidebarWidth(widthPx, nextBounds));
    },
    [close, mode, resize, sizePreference],
  );

  const startResize = useCallback(
    (event: PointerEvent<HTMLDivElement>) => {
      if (event.button !== 0) {
        return;
      }
      event.preventDefault();
      const nextBounds = sidebarResizeBounds(sidebarRef.current, mode, sizePreference);
      if (nextBounds.maxWidthPx < sidebarDismissThresholdPx) {
        close();
        return;
      }
      setResizeBounds(nextBounds);
      resizeDragRef.current = {
        bounds: nextBounds,
        pointerID: event.pointerId,
        startWidth: sidebarWidthPx,
        startX: event.clientX,
      };
      setPointerCaptureIfAvailable(event.currentTarget, event.pointerId);
      setResizing(true);
    },
    [close, mode, sidebarWidthPx, sizePreference],
  );

  const resizeFromPointer = useCallback(
    (event: PointerEvent<HTMLDivElement>) => {
      const drag = resizeDragRef.current;
      if (drag?.pointerID !== event.pointerId) {
        return;
      }
      event.preventDefault();
      const requestedWidthPx = drag.startWidth + drag.startX - event.clientX;
      if (requestedWidthPx < sidebarDismissThresholdPx) {
        resizeDragRef.current = null;
        releasePointerCaptureIfAvailable(event.currentTarget, event.pointerId);
        setResizing(false);
        close();
        return;
      }
      resize(resolveSidebarWidth(requestedWidthPx, drag.bounds));
    },
    [close, resize],
  );

  const stopResize = useCallback((event: PointerEvent<HTMLDivElement>) => {
    const drag = resizeDragRef.current;
    if (drag?.pointerID !== event.pointerId) {
      return;
    }
    resizeDragRef.current = null;
    releasePointerCaptureIfAvailable(event.currentTarget, event.pointerId);
    setResizing(false);
  }, []);

  const resizeWithKeyboard = useCallback(
    (event: KeyboardEvent<HTMLDivElement>) => {
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        resizeTo(sidebarWidthPx + sidebarResizeStepPx);
        return;
      }
      if (event.key === "ArrowRight") {
        event.preventDefault();
        resizeTo(sidebarWidthPx - sidebarResizeStepPx);
        return;
      }
      if (event.key === "Home") {
        event.preventDefault();
        resizeTo(sidebarMinWidthPx);
        return;
      }
      if (event.key === "End") {
        event.preventDefault();
        resizeTo(resizeBounds.maxWidthPx);
      }
    },
    [resizeBounds.maxWidthPx, resizeTo, sidebarWidthPx],
  );

  useEffect(() => {
    if (!resizing) {
      return;
    }
    const previousCursor = document.body.style.cursor;
    const previousUserSelect = document.body.style.userSelect;
    document.body.style.cursor = "ew-resize";
    document.body.style.userSelect = "none";
    return () => {
      document.body.style.cursor = previousCursor;
      document.body.style.userSelect = previousUserSelect;
    };
  }, [resizing]);

  useLayoutEffect(() => {
    const header = headerRef.current;
    if (header === null) {
      return;
    }
    const measure = () => {
      setHeaderOffsetPx(header.getBoundingClientRect().height);
    };
    measure();
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    observer?.observe(header);
    return () => {
      observer?.disconnect();
    };
  }, [destination]);

  useEffect(() => {
    const clampToCurrentBounds = () => {
      const nextBounds = sidebarResizeBounds(sidebarRef.current, mode, sizePreference);
      if (nextBounds.maxWidthPx < sidebarDismissThresholdPx) {
        close();
        return;
      }
      setResizeBounds(nextBounds);
      resize(resolveSidebarWidth(sidebarWidthPx, nextBounds));
    };
    clampToCurrentBounds();
    const shellElement = sidebarRef.current?.closest('[data-testid="app-shell-content"]') ?? null;
    const resizeObserver =
      typeof ResizeObserver === "undefined" || shellElement === null
        ? null
        : new ResizeObserver(clampToCurrentBounds);
    if (resizeObserver !== null && shellElement !== null) {
      resizeObserver.observe(shellElement);
    }
    window.addEventListener("resize", clampToCurrentBounds);
    return () => {
      resizeObserver?.disconnect();
      window.removeEventListener("resize", clampToCurrentBounds);
    };
  }, [close, mode, resize, sidebarWidthPx, sizePreference]);

  const title = sidebarTitle(destination, t);

  return (
    <SidebarFrame mode={mode} phase={phase} resizing={resizing} style={sidebarStyle}>
      {phase === "open" ? (
        <SidebarDismissalGestureObserver onGesture={handleGesture} presentation={openPage.Boundary} />
      ) : null}
      <motion.aside
        aria-labelledby={titleId}
        className={sidebarPanelClassName(mode, phase, gestureClosing)}
        data-testid="app-sidebar-host"
        data-mode={mode}
        data-state={phase}
        ref={gestureSidebarRef}
        role="complementary"
        style={{ x: phase === "closing" && !gestureClosing ? 0 : sidebarOffset }}
      >
        <div
          aria-label={t("app.resizeSidebar")}
          aria-orientation="vertical"
          aria-valuemax={resizeBounds.maxWidthPx}
          aria-valuemin={resizeBounds.minWidthPx}
          aria-valuenow={sidebarWidthPx}
          className={cx(
            "absolute top-0 bottom-0 left-0 z-20 w-3 cursor-ew-resize touch-none",
            "after:absolute after:top-[var(--space-4)] after:bottom-[var(--space-4)] after:left-1/2 after:w-px after:-translate-x-1/2 after:rounded-full after:bg-transparent after:transition-colors",
            "hover:after:bg-[var(--color-primary)] focus-visible:outline-none focus-visible:after:bg-[var(--color-primary)]",
            resizing && "after:bg-[var(--color-primary)]",
          )}
          data-testid="app-sidebar-resize-handle"
          onKeyDown={resizeWithKeyboard}
          onPointerCancel={stopResize}
          onPointerDown={startResize}
          onPointerMove={resizeFromPointer}
          onPointerUp={stopResize}
          role="separator"
          tabIndex={0}
        />
        {/* The title column is content-sized so a long node/edge id ellipsizes inside the flexible
            action track instead of forcing the title to truncate. The action track is floored at
            min-content (the fixed-size buttons), so a pathologically long title truncates the title
            rather than pushing the inbox/pop-out/delete controls off the header. */}
        <header
          className="absolute top-0 right-0 left-0 z-10 grid grid-cols-[auto_minmax(0,auto)_minmax(min-content,1fr)] items-center gap-[var(--space-3)] border-b border-[var(--color-outline)] bg-[var(--color-island-0)] px-[var(--space-4)] py-[var(--space-3)] [backdrop-filter:blur(8px)]"
          ref={headerRef}
        >
          <div className="flex items-center gap-[var(--space-2)]" data-testid="app-sidebar-leading-controls">
            <IconTooltipButton disabled={!closeAvailable} label={t("app.close")} onClick={close}>
              <X aria-hidden="true" size={18} strokeWidth={1.5} />
            </IconTooltipButton>
            {canGoBack ? (
              <IconTooltipButton disabled={!backAvailable} label={t("app.back")} onClick={back}>
                <ArrowLeft aria-hidden="true" size={18} strokeWidth={1.5} />
              </IconTooltipButton>
            ) : null}
          </div>
          <h2 className="m-0 min-w-0 truncate text-[1.05rem] font-bold" id={titleId}>
            {title}
          </h2>
          <div className="flex min-w-0 items-center justify-end gap-[var(--space-2)] justify-self-end">
            <SidebarHeaderActionSlot />
          </div>
        </header>
        <div className={sidebarContentClassName(destination.kind)}>
          <div
            className="app-sidebar-page h-full"
            data-direction={transitionDirection ?? undefined}
            data-testid="app-sidebar-page"
          >
            <SidebarHeaderOffsetContext.Provider value={headerOffsetPx}>
              <SidebarDestinationView
                destination={destination}
                navigator={openPage.navigator}
                retainedState={openPage.retainedState}
              />
            </SidebarHeaderOffsetContext.Provider>
          </div>
        </div>
      </motion.aside>
    </SidebarFrame>
  );
}

function SidebarFrame({
  children,
  mode,
  phase,
  resizing,
  style,
}: Readonly<{
  children: ReactNode;
  mode: SidebarMode;
  phase: SidebarPhase;
  resizing: boolean;
  style: SidebarStyle;
}>) {
  return (
    <div
      className={cx(
        mode === "shift" ? "app-sidebar-shift-slot relative h-full shrink-0" : "contents",
        mode === "shift" && phase === "closing" && "app-sidebar-shift-slot-closing",
        mode === "shift" && resizing && "app-sidebar-shift-slot-resizing",
      )}
      style={style}
    >
      {children}
    </div>
  );
}

function useSidebarDismissalMotion({
  close,
  closeAvailable,
  phase,
  width,
}: Readonly<{
  close(): SidebarNavigationOutcome;
  closeAvailable: boolean;
  phase: SidebarPhase;
  width: number;
}>): Readonly<{
  sidebarOffset: MotionValue<number>;
  gestureClosing: boolean;
  handleGesture(gesture: NativeHistoryGestureProgress): void;
}> {
  const reducedMotion = useReducedMotion();
  const sidebarOffset = useMotionValue(0);
  const pendingSettle = useRef<PendingSidebarSettle | null>(null);
  const [gestureClosing, setGestureClosing] = useState(false);
  const handleGesture = useCallback(
    (gesture: NativeHistoryGestureProgress) => {
      if (gesture.intent.kind !== "sidebarDismissal") {
        return;
      }
      stopPendingSidebarSettle(pendingSettle);
      if (gesture.phase === "tracking") {
        sidebarOffset.set(gesture.progress * width);
        return;
      }
      if (gesture.phase === "cancelled" || !closeAvailable) {
        settleSidebarDismissal({
          offset: sidebarOffset,
          target: 0,
          reducedMotion,
          pendingSettle,
        });
        return;
      }
      settleSidebarDismissal({
        offset: sidebarOffset,
        target: width,
        reducedMotion,
        pendingSettle,
        onSettled: () => {
          setGestureClosing(true);
          close();
        },
      });
    },
    [close, closeAvailable, reducedMotion, sidebarOffset, width],
  );

  useLayoutEffect(() => {
    if (!reducedMotion) {
      return;
    }
    const settle = stopPendingSidebarSettle(pendingSettle);
    if (settle === null) {
      return;
    }
    sidebarOffset.set(settle.target);
    settle.onSettled?.();
  }, [reducedMotion, sidebarOffset]);

  useLayoutEffect(() => {
    if (phase !== "closing" || gestureClosing) {
      return;
    }
    stopPendingSidebarSettle(pendingSettle);
  }, [gestureClosing, phase]);

  useEffect(
    () => () => {
      stopPendingSidebarSettle(pendingSettle);
    },
    [],
  );

  return { sidebarOffset, gestureClosing, handleGesture };
}

function SidebarDismissalGestureObserver({
  onGesture,
  presentation,
}: Readonly<{
  onGesture(gesture: NativeHistoryGestureProgress): void;
  presentation: ReturnType<typeof requireCurrentPage>["Boundary"];
}>) {
  const { event, bind, consume, unbind } = useSidebarDismissalDelivery(presentation);
  const handledTerminal = useRef<NativeHistoryGestureProgress | null>(null);
  const isBound = useRef(false);

  useLayoutEffect(() => {
    if (!isBound.current || event?.intent.kind !== "sidebarDismissal") {
      return;
    }
    if (event.phase !== "tracking") {
      if (handledTerminal.current === event) {
        return;
      }
      handledTerminal.current = event;
      consume();
    }
    onGesture(event);
  }, [consume, event, onGesture]);

  useLayoutEffect(() => {
    bind();
    isBound.current = true;
    return () => {
      isBound.current = false;
      unbind();
    };
  }, [bind, unbind]);

  return null;
}

type PendingSidebarSettle = Readonly<{
  animation: AnimationPlaybackControls;
  target: number;
  onSettled: (() => void) | undefined;
}>;

interface PendingSidebarSettleRef {
  current: PendingSidebarSettle | null;
}

function stopPendingSidebarSettle(pendingSettle: PendingSidebarSettleRef): PendingSidebarSettle | null {
  const settle = pendingSettle.current;
  pendingSettle.current = null;
  settle?.animation.stop();
  return settle;
}

function settleSidebarDismissal(
  options: Readonly<{
    offset: MotionValue<number>;
    target: number;
    reducedMotion: boolean | null;
    pendingSettle: PendingSidebarSettleRef;
    onSettled?: (() => void) | undefined;
  }>,
): void {
  if (options.reducedMotion) {
    options.offset.set(options.target);
    options.onSettled?.();
    return;
  }
  const animation = animate(options.offset, options.target, { type: "spring" });
  const settle: PendingSidebarSettle = {
    animation,
    target: options.target,
    onSettled: options.onSettled,
  };
  options.pendingSettle.current = settle;
  void animation.then(() => {
    if (options.pendingSettle.current !== settle) {
      return;
    }
    options.pendingSettle.current = null;
    settle.onSettled?.();
  });
}

function sidebarPanelClassName(mode: SidebarMode, phase: SidebarPhase, gestureClosing: boolean): string {
  return cx(
    "app-region-no-drag app-sidebar-panel island-glass z-10 overflow-hidden",
    "w-[var(--app-sidebar-width)] min-w-[var(--app-sidebar-width)] rounded-[var(--radius-xl)]",
    mode === "shift" &&
      "app-sidebar-panel-shift absolute top-[var(--app-sidebar-inset)] right-[var(--app-sidebar-inset)] bottom-[var(--app-sidebar-inset)]",
    mode === "overlay" &&
      "app-sidebar-panel-overlay fixed top-[calc(var(--native-titlebar-height)+var(--app-sidebar-inset))] right-[var(--app-sidebar-inset)] bottom-[var(--app-sidebar-inset)]",
    phase === "closing" && "app-sidebar-panel-closing",
    gestureClosing && "app-sidebar-panel-gesture-closing",
  );
}

function sidebarContentClassName(kind: SidebarDestination["kind"]): string {
  const base = "absolute right-0 bottom-0 left-0 min-h-0";
  if (kind === "workflowEditor") {
    return `${base} top-[var(--app-sidebar-header-height)] overflow-hidden p-[var(--space-2)]`;
  }
  if (kind === "processes") {
    return `${base} top-[var(--app-sidebar-header-height)] overflow-hidden`;
  }
  if (kind === "taskDetail" || kind === "projectEdit") {
    return `${base} top-0 overflow-hidden`;
  }
  return `${base} top-0 overflow-y-auto px-[var(--space-4)] pb-[var(--space-4)] pt-[calc(var(--app-sidebar-header-height)+var(--space-4))]`;
}

function requireCurrentPage(page: ReturnType<typeof useSidebarCurrentPage>) {
  if (page === null) {
    throw new Error("An open sidebar requires a current page.");
  }
  return page;
}

function requireActiveDestination(destination: SidebarDestination | null): SidebarDestination {
  if (destination === null) {
    throw new Error("A sidebar presentation requires an active destination.");
  }
  return destination;
}

type SidebarStyle = CSSProperties &
  Readonly<Record<"--app-sidebar-header-height" | "--app-sidebar-inset" | "--app-sidebar-width", string>>;

type PointerCaptureTarget = Partial<
  Readonly<{
    releasePointerCapture(pointerID: number): void;
    setPointerCapture(pointerID: number): void;
  }>
>;

type SidebarResizeDrag = Readonly<{
  bounds: SidebarResizeBounds;
  pointerID: number;
  startWidth: number;
  startX: number;
}>;

function sidebarResizeBounds(
  sidebarElement: HTMLElement | null,
  mode: SidebarMode,
  sizePreference: ReturnType<typeof sidebarSizePreference>,
): SidebarResizeBounds {
  const shellElement = sidebarElement?.closest('[data-testid="app-shell-content"]') ?? null;
  const shellWidth = positiveElementWidth(shellElement);
  if (shellWidth === null) {
    return sidebarResizeBoundsForShellWidth(fallbackSidebarShellWidth(), sizePreference);
  }
  const shiftBounds =
    mode === "shift"
      ? sidebarShiftResizeBounds(shellElement, sidebarElement, shellWidth, sizePreference)
      : null;
  return shiftBounds ?? sidebarResizeBoundsForShellWidth(shellWidth, sizePreference);
}

function sidebarShiftResizeBounds(
  shellElement: Element | null,
  sidebarElement: HTMLElement | null,
  shellWidth: number,
  sizePreference: ReturnType<typeof sidebarSizePreference>,
): SidebarResizeBounds | null {
  const protectedMain = sidebarProtectedMain(
    shellElement?.querySelector('[data-testid="app-main-content"]') ?? null,
  );
  const protectedMainWidth = positiveElementWidth(protectedMain);
  const currentSidebarWidth = positiveElementWidth(sidebarElement);
  if (protectedMainWidth === null || currentSidebarWidth === null) {
    return null;
  }
  return sidebarShiftResizeBoundsForCurrentLayout(
    shellWidth,
    protectedMainWidth,
    currentSidebarWidth,
    sizePreference,
  );
}

function positiveElementWidth(element: Element | null): number | null {
  const width = element?.getBoundingClientRect().width;
  return width !== undefined && width > 0 ? width : null;
}

function fallbackSidebarShellWidth(): number {
  if (typeof window === "undefined") {
    return Math.ceil(sidebarMinWidthPx / sidebarMaxWidthRatio);
  }
  return window.innerWidth;
}

function setPointerCaptureIfAvailable(element: PointerCaptureTarget, pointerID: number): void {
  element.setPointerCapture?.(pointerID);
}

function releasePointerCaptureIfAvailable(element: PointerCaptureTarget, pointerID: number): void {
  element.releasePointerCapture?.(pointerID);
}
