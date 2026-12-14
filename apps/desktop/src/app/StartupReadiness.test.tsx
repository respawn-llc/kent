import { expect, it, vi } from "bun:test";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import { createAppRouter } from "./routes";
import { ChatPromptPresenceProvider } from "@/app-facade";

it("waits for terminal setup before starting live subscriptions", async () => {
  const services = createTestServices(startupRoutes);
  const readiness = vi.spyOn(services.api, "getReadiness").mockResolvedValueOnce({
    ready: false,
    protocolVersion: services.protocolVersion,
    globalConfigPath: null,
    subagentRoles: [],
    causes: [{ code: "onboarding_required", severity: "error" }],
  });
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
  fireEvent.click(within(blocker.getByTestId("error-state-actions")).getByRole("button"));
  await waitFor(() => {
    expect(services.transport.descriptorSubscriptionStarts.length).toBeGreaterThan(0);
  });
  expect(readiness).toHaveBeenCalledTimes(2);
  expect(screen.queryByTestId("error-state")).toBeNull();
});
