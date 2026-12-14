import { expect, it, vi } from "bun:test";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import { createAppRouter } from "./routes";
import { ChatPromptPresenceProvider } from "@/app-facade";
import { deferred } from "@/test-support/chat-runtime";

it.each(["onboarding", "protocol"])("rechecks %s before starting live subscriptions", async (blockerKind) => {
  const services = createTestServices(startupRoutes);
  const blocked = {
    ready: false,
    protocolVersion: blockerKind === "protocol" ? crypto.randomUUID() : services.protocolVersion,
    globalConfigPath: null,
    subagentRoles: [],
    causes: [{ code: "onboarding_required", severity: "error" }],
  };
  const check = deferred<typeof blocked>();
  const connect = deferred<typeof blocked>();
  const readiness = vi
    .spyOn(services.api, "getReadiness")
    .mockResolvedValueOnce(blocked)
    .mockReturnValueOnce(check.promise)
    .mockReturnValueOnce(connect.promise);
  const router = createAppRouter();
  router.update({ history: createMemoryHistory({ initialEntries: ["/"] }) });
  render(
    <TestAppProviders services={services} skipAnimations>
      <ChatPromptPresenceProvider>
        <RouterProvider router={router} />
      </ChatPromptPresenceProvider>
    </TestAppProviders>,
  );
  const blocker = within(await screen.findByTestId("error-state"));
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  expect(blocker.getByRole("textbox")).toBeDefined();
  const button = blocker.getAllByRole("button").find((item) => item.getAttribute("type") === "button");
  if (!button) throw new Error("Missing setup check");
  fireEvent.click(button);
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(2);
  });
  await waitFor(() => {
    expect(button.hasAttribute("disabled")).toBe(true);
  });
  check.resolve(blocked);
  await waitFor(() => {
    expect(button.hasAttribute("disabled")).toBe(false);
  });
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  const submit = blocker.getAllByRole("button").find((item) => item.getAttribute("type") === "submit");
  if (!submit) throw new Error("Missing connection action");
  fireEvent.click(submit);
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(3);
  });
  expect(submit.isConnected && submit.hasAttribute("disabled")).toBe(true);
  connect.resolve(blocked);
  await waitFor(() => {
    expect(submit.hasAttribute("disabled")).toBe(false);
  });
  fireEvent.click(button);
  await waitFor(() => {
    expect(services.transport.descriptorSubscriptionStarts.length).toBeGreaterThan(0);
  });
  expect(readiness).toHaveBeenCalledTimes(4);
  expect(screen.queryByTestId("error-state")).toBeNull();
});
