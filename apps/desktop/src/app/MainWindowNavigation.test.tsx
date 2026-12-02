import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterContextProvider,
} from "@tanstack/react-router";
import { afterEach, expect, it, vi } from "bun:test";
import { render, waitFor } from "@testing-library/react";
import * as Stream from "effect/Stream";

import type { NativeMainNavigation } from "@app/native-bridge";
import { sessionChatRoutePath } from "@/app-facade";
import { TestAppProviders, createTestServices } from "@/test-support/app-services";
import { MainWindowNavigation } from "./MainWindowNavigation";

const sessionID = "7fd3bc93-f11c-4814-87d0-b60f10e6dd5c";

afterEach(() => {
  vi.restoreAllMocks();
});

it("opens a linked Session in its server-returned Project without runtime activation", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink").mockResolvedValue({
    kind: "resolved",
    projectID: "linked-project",
    sessionID,
  });
  deliver(services.nativeBridge.window, { kind: "sessionLink", url: `kent://session/${sessionID}` });
  const { navigate } = renderMainNavigation(services);

  await waitFor(() => {
    expect(navigate).toHaveBeenCalledTimes(1);
  });
  const navigation = navigate.mock.calls[0]?.[0];
  expect(navigation).toMatchObject({
    to: sessionChatRoutePath,
    params: { projectId: "linked-project", sessionId: sessionID },
  });
  expect(typeof navigation?.state).toBe("function");
  expect(resolveSessionLink).toHaveBeenCalledWith(sessionID);
  expect(services.transport.descriptorCalls).toEqual([]);
});

it("rejects malformed Session links before asking the server or navigating", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink");
  deliver(services.nativeBridge.window, {
    kind: "sessionLink",
    url: `kent://session/${sessionID}?`,
  });
  const { navigate, focusMain } = renderMainNavigation(services);

  await waitFor(() => {
    expect(focusMain).toHaveBeenCalledTimes(1);
  });
  expect(resolveSessionLink).not.toHaveBeenCalled();
  expect(navigate).not.toHaveBeenCalled();
});

it("does not navigate when the server reports a linked Session as unavailable", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi
    .spyOn(services.api, "resolveSessionLink")
    .mockResolvedValue({ kind: "unavailable" });
  deliver(services.nativeBridge.window, { kind: "sessionLink", url: `kent://session/${sessionID}` });
  const { navigate } = renderMainNavigation(services);

  await waitFor(() => {
    expect(resolveSessionLink).toHaveBeenCalledWith(sessionID);
  });
  expect(navigate).not.toHaveBeenCalled();
});

function deliver(
  windowBridge: ReturnType<typeof createTestServices>["nativeBridge"]["window"],
  destination: NativeMainNavigation,
): void {
  vi.spyOn(windowBridge, "mainNavigationRequests").mockReturnValue(Stream.make(destination));
}

function renderMainNavigation(services: ReturnType<typeof createTestServices>) {
  const router = createRouter({
    history: createMemoryHistory({ initialEntries: ["/"] }),
    routeTree: createRootRoute(),
  });
  const navigate = vi.spyOn(router, "navigate").mockResolvedValue();
  const focusMain = vi.spyOn(services.nativeBridge.window, "focusMain");
  render(
    <TestAppProviders services={services}>
      <RouterContextProvider router={router}>
        <MainWindowNavigation startupStatus="ready" />
      </RouterContextProvider>
    </TestAppProviders>,
  );
  return { focusMain, navigate };
}
