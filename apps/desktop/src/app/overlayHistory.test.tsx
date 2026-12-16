import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import {
  createBrowserHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { afterEach, expect, it } from "bun:test";
import { useState } from "react";

import { AppChrome } from "@/app";
import { ChatPromptPresenceProvider } from "@/app-facade";
import { Dialog } from "@/ui";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";

let activeHistory: ReturnType<typeof createBrowserHistory> | undefined;
let unmount: (() => void) | undefined;
let unsubscribeHistory: (() => void) | undefined;

afterEach(() => {
  unmount?.();
  unmount = undefined;
  unsubscribeHistory?.();
  unsubscribeHistory = undefined;
  activeHistory?.destroy();
  activeHistory = undefined;
});

it("Back and Forward leave a dismissible dialog and its page unchanged", async () => {
  const router = mountOverlayHistory(false);

  expect(await screen.findByTestId("previous-page")).toBeInTheDocument();
  await act(async () => {
    router.history.push("/current");
  });
  expect(await screen.findByTestId("current-page")).toBeInTheDocument();
  expect(screen.getByRole("dialog")).toBeInTheDocument();

  act(() => {
    router.history.back();
  });

  await waitFor(() => {
    if (window.location.pathname !== "/current") {
      throw new Error("Back changed the page while a dialog was open.");
    }
  });
  expect(screen.getByRole("dialog")).toBeInTheDocument();
  expect(screen.getByTestId("current-page")).toBeInTheDocument();
  expect(window.location.pathname).toBe("/current");

  act(() => {
    router.history.forward();
  });
  await waitFor(() => {
    if (window.location.pathname !== "/current") {
      throw new Error("Forward changed the page while a dialog was open.");
    }
  });
  expect(screen.getByRole("dialog")).toBeInTheDocument();
  expect(screen.getByTestId("current-page")).toBeInTheDocument();
});

it("Back leaves the page unchanged when a dialog cannot close", async () => {
  const router = mountOverlayHistory(true);

  expect(await screen.findByTestId("previous-page")).toBeInTheDocument();
  await act(async () => {
    router.history.push("/current");
  });
  expect(await screen.findByTestId("current-page")).toBeInTheDocument();
  expect(screen.getByRole("dialog")).toBeInTheDocument();

  const backHandled = new Promise<void>((resolve) => {
    unsubscribeHistory = router.history.subscribe(({ action }) => {
      if (action.type === "BACK") {
        unsubscribeHistory?.();
        unsubscribeHistory = undefined;
        resolve();
      }
    });
  });
  act(() => {
    router.history.back();
  });
  await backHandled;

  await waitFor(() => {
    if (window.location.pathname !== "/current") {
      throw new Error("The page did not return to its current history entry.");
    }
  });
  expect(screen.getByTestId("current-page")).toBeInTheDocument();
  expect(screen.getByRole("dialog")).toBeInTheDocument();
});

it("normal page history works after the dialog closes", async () => {
  const router = mountOverlayHistory(false);

  expect(await screen.findByTestId("previous-page")).toBeInTheDocument();
  await act(async () => {
    router.history.push("/current");
  });
  expect(await screen.findByTestId("current-page")).toBeInTheDocument();
  fireEvent.click(within(screen.getByRole("dialog")).getByRole("button"));
  await waitFor(() => {
    if (screen.queryByRole("dialog") !== null) {
      throw new Error("The dialog did not close.");
    }
  });

  let backObserved = false;
  unsubscribeHistory = router.history.subscribe(({ action }) => {
    backObserved ||= action.type === "BACK";
  });
  act(() => {
    router.history.back();
  });
  await waitFor(() => {
    if (!backObserved || window.location.pathname !== "/previous") {
      throw new Error("Normal Back history did not reach the previous page.");
    }
  });

  expect(screen.getByTestId("previous-page")).toBeInTheDocument();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

function mountOverlayHistory(closeDisabled: boolean) {
  window.history.replaceState(null, "", "/previous");
  activeHistory = createBrowserHistory();

  const rootRoute = createRootRoute({
    component: () => <OverlayHistoryRoot closeDisabled={closeDisabled} />,
  });
  const previousRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: "/previous",
    component: () => <div data-testid="previous-page" />,
  });
  const currentRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: "/current",
    component: () => <div data-testid="current-page" />,
  });
  const router = createRouter({
    history: activeHistory,
    routeTree: rootRoute.addChildren([previousRoute, currentRoute]),
  });

  unmount = render(
    <TestAppProviders services={createTestServices([])}>
      <ChatPromptPresenceProvider>
        <RouterProvider router={router} />
      </ChatPromptPresenceProvider>
    </TestAppProviders>,
  ).unmount;
  return router;
}

function OverlayHistoryRoot({ closeDisabled }: Readonly<{ closeDisabled: boolean }>) {
  const [dialogOpen, setDialogOpen] = useState(true);

  return (
    <AppChrome>
      <Dialog
        closeLabel="Close"
        closeDisabled={closeDisabled}
        onClose={() => {
          setDialogOpen(false);
        }}
        open={dialogOpen}
        title="History dialog"
      >
        <div />
      </Dialog>
      <Outlet />
    </AppChrome>
  );
}
