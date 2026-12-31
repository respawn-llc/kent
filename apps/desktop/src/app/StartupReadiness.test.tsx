import { expect, it, vi } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import { createAppRouter } from "./routes";
import { ChatPromptPresenceProvider } from "@/app-facade";
import { deferred } from "@/test-support/chat-runtime";
import { appI18n } from "@/i18n";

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
  await screen.findByTestId("error-state");
  const retryAction = { name: appI18n.t(blockerKind === "protocol" ? "app.retry" : "startup.checkSetup") };
  const retry = () => screen.getByRole("button", retryAction);
  const changeServer = () => screen.getByRole("button", { name: appI18n.t("startup.changeServer") });
  const submit = () => screen.getByRole("button", { name: appI18n.t("settings.connect") });
  const back = () => screen.getByRole("button", { name: appI18n.t("app.back") });
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  expect(screen.queryByRole("textbox")).toBeNull();
  fireEvent.click(changeServer());
  const address = screen.getByRole("textbox");
  fireEvent.change(address, { target: { value: "http://localhost:1234/rpc" } });
  fireEvent.click(submit());
  await waitFor(() => {
    expect(address).toBeInvalid();
  });
  expect(address).toHaveValue("http://localhost:1234/rpc");
  fireEvent.click(back());
  expect(readiness).toHaveBeenCalledTimes(1);
  fireEvent.click(retry());
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(2);
  });
  await waitFor(() => {
    expect(retry()).toBeDisabled();
  });
  expect(changeServer()).toBeDisabled();
  check.resolve(blocked);
  await waitFor(() => {
    expect(retry()).toBeEnabled();
  });
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(0);
  fireEvent.click(changeServer());
  expect(screen.getByRole("textbox")).toHaveValue(services.initialSettings.saved.serverAddress);
  fireEvent.click(submit());
  await waitFor(() => {
    expect(submit()).toBeDisabled();
  });
  expect(back()).toBeDisabled();
  await waitFor(() => {
    expect(readiness).toHaveBeenCalledTimes(3);
  });
  connect.resolve(blocked);
  const checkAgain = await screen.findByRole("button", retryAction);
  expect(screen.queryByRole("textbox")).toBeNull();
  fireEvent.click(checkAgain);
  await waitFor(() => {
    expect(services.transport.descriptorSubscriptionStarts.length).toBeGreaterThan(0);
  });
  expect(readiness).toHaveBeenCalledTimes(4);
  expect(screen.queryByTestId("error-state")).toBeNull();
});
