import { Link, useRouter, type BlockerFn } from "@tanstack/react-router";
import { ChevronLeft, ChevronRight, Home } from "lucide-react";
import {
  useCallback,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type MouseEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { useTranslation } from "react-i18next";

import { TaskSearchGlobalTrigger, TaskSearchHost, TaskSearchProvider } from "@/features/board";
import { AttentionController } from "./AttentionController";
import { AppUpdateChip } from "./AppUpdateChip";
import { AppSubscriptionUsage } from "./AppSubscriptionUsage";
import { useDesktopUpdate, type DesktopUpdateState } from "./useDesktopUpdate";
import { WindowChromeFrame } from "./WindowChromeFrame";
import { MainWindowNavigation } from "./MainWindowNavigation";
import { SessionChatCatalogReturnProvider, useAppNavigation, useNavigationStackState } from "@/app-facade";
import { SidebarHost } from "./sidebar";
import { SidebarProvider } from "./sidebarProvider";
import { sidebarDestinationPolicy } from "./sidebarDestinationPolicy";
import {
  HistoryGestureSurfaceProvider,
  OverlayHistoryProvider,
  useHistoryGestureSurfaceBounds,
  useHistoryGestureSidebar,
  useOverlayHistoryPresentations,
} from "@/ui";
import type { NativeHistoryGestureProgress } from "@app/native-bridge";
import { useAppServices } from "@/app-facade";
import { useCurrentWindowChromeAction } from "@/app-facade";
import { HistoryGestureHost } from "./HistoryGestureHost";
import { MainNewSessionShortcuts } from "./MainNewSessionShortcuts";

export type AppChromeProps = Readonly<{
  children: ReactNode;
}>;

export function AppChrome({ children }: AppChromeProps) {
  const mainPaneRef = useRef<HTMLDivElement>(null);
  return (
    <OverlayHistoryProvider>
      <HistoryGestureSurfaceProvider>
        <TaskSearchProvider>
          <SidebarProvider policy={sidebarDestinationPolicy} mainPaneRef={mainPaneRef}>
            <SessionChatCatalogReturnProvider>
              <AppChromeContent mainPaneRef={mainPaneRef}>{children}</AppChromeContent>
            </SessionChatCatalogReturnProvider>
          </SidebarProvider>
        </TaskSearchProvider>
      </HistoryGestureSurfaceProvider>
    </OverlayHistoryProvider>
  );
}

function AppChromeContent({
  children,
  mainPaneRef,
}: AppChromeProps & { mainPaneRef: RefObject<HTMLDivElement | null> }) {
  const { t } = useTranslation();
  const { nativeBridge, logger } = useAppServices();
  const router = useRouter();
  const overlayPresentations = useOverlayHistoryPresentations();
  const overlayPresentationsRef = useRef(overlayPresentations);
  const surfaceBounds = useHistoryGestureSurfaceBounds();
  const registeredSidebar = useHistoryGestureSidebar();
  const [sidebarGesture, setSidebarGesture] = useState<NativeHistoryGestureProgress | null>(null);
  const clearSidebarGesture = useCallback(() => {
    setSidebarGesture(null);
  }, []);
  const onSidebarGesture = useCallback((event: NativeHistoryGestureProgress) => {
    setSidebarGesture(event);
  }, []);
  const blockHistoryForOverlay = useCallback<BlockerFn>(({ action, currentLocation, nextLocation }) => {
    if (action === "PUSH" || action === "REPLACE") {
      return false;
    }

    const direction =
      action === "BACK"
        ? "back"
        : action === "FORWARD"
          ? "forward"
          : nextLocation.state.__TSR_index < currentLocation.state.__TSR_index
            ? "back"
            : nextLocation.state.__TSR_index > currentLocation.state.__TSR_index
              ? "forward"
              : null;
    if (direction === null) {
      return false;
    }

    return overlayPresentationsRef.current.length > 0;
  }, []);
  const navigation = useAppNavigation();
  const stack = useNavigationStackState();
  const historyGesturePolicy = useMemo(
    () => ({
      overlayPresented: overlayPresentations.length > 0,
      canGoBack: stack.canGoBack,
      canGoForward: stack.canGoForward,
      protectedSurfaces: surfaceBounds,
      sidebar: registeredSidebar,
    }),
    [overlayPresentations.length, registeredSidebar, stack.canGoBack, stack.canGoForward, surfaceBounds],
  );
  const macOS = nativeBridge.capabilities.platform === "macos";
  const action = useCurrentWindowChromeAction();
  const update = useDesktopUpdate(nativeBridge, logger);
  useLayoutEffect(() => {
    overlayPresentationsRef.current = overlayPresentations;
  }, [overlayPresentations]);
  useLayoutEffect(
    () =>
      router.history.block({
        blockerFn: blockHistoryForOverlay,
        enableBeforeUnload: false,
      }),
    [blockHistoryForOverlay, router.history],
  );
  return (
    <WindowChromeFrame
      floatingControls={<AppChromeFloatingUpdateChip state={update} visible={macOS} />}
      controls={
        <>
          <AppChromeGlobalSearch macOS={macOS} position="leading" />
          {stack.hasHistory && !macOS ? (
            <HistoryButtons
              backLabel={t("app.back")}
              forwardLabel={t("app.forward")}
              navigation={navigation}
              placement="before-home"
              stack={stack}
            />
          ) : null}
          {!macOS ? <AppUpdateChip state={update} /> : null}
          <Link
            aria-label={t("app.home")}
            className="grid h-6 w-6 place-items-center rounded-full border border-transparent text-[var(--color-on-island)]"
            onClick={(event) => {
              if (isPlainPrimaryClick(event)) {
                event.preventDefault();
                void navigation.openHome();
              }
            }}
            search={{}}
            to="/"
          >
            <Home aria-hidden="true" size={16} strokeWidth={1.125} />
          </Link>
          {stack.hasHistory && macOS ? (
            <HistoryButtons
              backLabel={t("app.back")}
              forwardLabel={t("app.forward")}
              navigation={navigation}
              placement="after-home"
              stack={stack}
            />
          ) : null}
          <AppChromeGlobalSearch macOS={macOS} position="trailing" />
          {action}
          <AppSubscriptionUsage />
        </>
      }
    >
      <HistoryGestureHost onSidebarGesture={onSidebarGesture} policy={historyGesturePolicy} />
      <TaskSearchHost />
      <MainNewSessionShortcuts />
      {nativeBridge.app.isMainWindow() ? (
        <>
          <MainWindowNavigation />
          <AttentionController />
        </>
      ) : null}
      <div
        className="min-h-0 min-w-0 flex-1 overflow-visible"
        data-testid="app-main-content"
        ref={mainPaneRef}
      >
        {children}
      </div>
      <SidebarHost gesture={sidebarGesture} onGestureHandled={clearSidebarGesture} />
    </WindowChromeFrame>
  );
}

function AppChromeGlobalSearch({
  macOS,
  position,
}: Readonly<{
  macOS: boolean;
  position: "leading" | "trailing";
}>) {
  const visible = position === "leading" ? !macOS : macOS;
  return visible ? <TaskSearchGlobalTrigger /> : null;
}

function AppChromeFloatingUpdateChip({
  state,
  visible,
}: Readonly<{ state: DesktopUpdateState; visible: boolean }>) {
  return visible ? (
    <div
      className="app-region-no-drag fixed top-[8px] right-[var(--space-4)] z-30 flex h-[22px] items-center"
      data-testid="app-chrome-update-slot"
    >
      <AppUpdateChip state={state} />
    </div>
  ) : null;
}

function isPlainPrimaryClick(event: MouseEvent): boolean {
  return event.button === 0 && !event.altKey && !event.ctrlKey && !event.metaKey && !event.shiftKey;
}

function HistoryButtons({
  navigation,
  stack,
  backLabel,
  forwardLabel,
  placement,
}: Readonly<{
  backLabel: string;
  forwardLabel: string;
  navigation: ReturnType<typeof useAppNavigation>;
  placement: "before-home" | "after-home";
  stack: ReturnType<typeof useNavigationStackState>;
}>) {
  return (
    <div className="grid grid-cols-2" data-placement={placement} data-testid="app-chrome-history-buttons">
      <button
        aria-label={backLabel}
        className="grid h-6 w-6 place-items-center rounded-full border border-transparent bg-transparent text-[var(--color-on-island)] disabled:opacity-35"
        disabled={!stack.canGoBack}
        onClick={() => void navigation.back()}
        type="button"
      >
        <ChevronLeft aria-hidden="true" size={16} strokeWidth={1.25} />
      </button>
      <button
        aria-label={forwardLabel}
        className="grid h-6 w-6 place-items-center rounded-full border border-transparent bg-transparent text-[var(--color-on-island)] disabled:opacity-35"
        disabled={!stack.canGoForward}
        onClick={() => void navigation.forward()}
        type="button"
      >
        <ChevronRight aria-hidden="true" size={16} strokeWidth={1.25} />
      </button>
    </div>
  );
}
