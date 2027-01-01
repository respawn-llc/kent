import { expect, it, vi } from "bun:test";
import { QueryClient } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { SubscriptionConnection } from "@/api";
import { queryKeys } from "@/app-facade";
import { appI18n } from "@/i18n";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { AppSubscriptionUsage } from "./AppSubscriptionUsage";

it("can retry a failed opening catalog refresh without closing the usage popup", async () => {
  const services = createTestServices([]);
  const queryClient = new QueryClient();
  const connection: SubscriptionConnection = { id: "subscription-test-connection", supported: true };
  queryClient.setQueryData(queryKeys.subscriptionCatalog(), [connection]);
  const catalog = vi
    .spyOn(services.api, "getSubscriptionConnections")
    .mockRejectedValueOnce(new Error("Catalog unavailable"))
    .mockResolvedValue([connection]);
  const quota = vi
    .spyOn(services.api, "getSubscriptionUsage")
    .mockResolvedValue({ plan: null, source: "chatgpt", windows: [] });
  const user = userEvent.setup({ delay: null });
  render(
    <TestAppProviders services={services} queryClient={queryClient} skipAnimations>
      <AppSubscriptionUsage />
    </TestAppProviders>,
  );

  await user.click(screen.getByRole("button", { name: appI18n.t("subscriptionUsage.title") }));
  const popup = await screen.findByRole("dialog");
  expect(await within(popup).findByTestId("error-state")).toBeInTheDocument();
  expect(quota).not.toHaveBeenCalled();
  const retry = within(popup).getByRole("button", { name: "" });
  await waitFor(() => {
    expect(retry).toBeEnabled();
  });
  await user.click(retry);
  await waitFor(() => {
    expect(catalog).toHaveBeenCalledTimes(2);
    expect(quota).toHaveBeenCalledWith(connection.id);
    expect(within(popup).queryByTestId("error-state")).toBeNull();
  });
  expect(screen.getByRole("dialog")).toBe(popup);
});
