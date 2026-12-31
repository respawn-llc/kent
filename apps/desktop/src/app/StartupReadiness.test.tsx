import { expect, it, vi } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import { createAppRouter } from "./routes";
import { ChatPromptPresenceProvider } from "@/app-facade";
import { deferred } from "@/test-support/chat-runtime";
import { appI18n } from "@/i18n";

function action(label: string) {
  return screen.getByRole<HTMLButtonElement>("button", { name: label });
}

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
  const blocker = await screen.findByTestId("error-state");
  const retryLabel = appI18n.t(blockerKind === "protocol" ? "app.retry" : "startup.checkSetup");
  const changeLabel = appI18n.t("startup.changeServer");
  const connectLabel = appI18n.t("settings.connect");
  const backLabel = appI18n.t("app.back");
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  expect(screen.queryByRole("textbox")).toBeNull();
  fireEvent.click(action(changeLabel));
  const address = screen.getByRole("textbox");
  expect(screen.getByTestId("error-state")).toBe(blocker);
  expect(address).toHaveFocus();
  fireEvent.change(address, { target: { value: "http://localhost:1234/rpc" } });
  fireEvent.click(action(connectLabel));
  await screen.findByText(appI18n.t("settings.invalidAddress"));
  expect(address).toBeInvalid();
  expect(address).toHaveValue("http://localhost:1234/rpc");
  fireEvent.click(action(backLabel));
  expect(readiness).toHaveBeenCalledTimes(1);
  fireEvent.click(action(retryLabel));
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(2);
    expect(action(retryLabel).disabled).toBe(true);
  });
  expect(action(changeLabel)).toBeDisabled();
  check.resolve(blocked);
  await waitFor(() => {
    expect(action(retryLabel).disabled).toBe(false);
  });
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  fireEvent.click(action(changeLabel));
  expect(screen.getByRole("textbox")).toHaveValue(services.initialSettings.saved.serverAddress);
  fireEvent.click(action(connectLabel));
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(3);
    expect(action(connectLabel).disabled).toBe(true);
  });
  expect(action(backLabel)).toBeDisabled();
  connect.resolve(blocked);
  await screen.findByText(retryLabel);
  expect(screen.queryByRole("textbox")).toBeNull();
  fireEvent.click(action(retryLabel));
  await waitFor(() => {
    expect(services.transport.descriptorSubscriptionStarts.length).toBeGreaterThan(0);
  });
  expect(readiness).toHaveBeenCalledTimes(4);
  expect(screen.queryByTestId("error-state")).toBeNull();
});
