import { expect, it, vi } from "bun:test";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Toaster } from "sonner";

import { appI18n } from "@/i18n";
import { RpcError } from "@/api";
import { deferred } from "@/test-support/chat-runtime";
import {
  backlogTaskFixture,
  taskStartRoute,
  taskStartApplied,
  taskStartCheckoutFailure,
  taskStartFailure,
  taskStartNeedsDependencies,
  mountTaskDetailSurface,
  taskDetailResponse,
} from "@/test-support/task-detail";

it("keeps Start pending and restores the action after failure", async () => {
  const services = mountTaskDetailSurface(backlogTaskFixture(taskDetailResponse), {
    routes: [taskStartRoute(taskStartApplied)],
  });
  const request = deferred<Awaited<ReturnType<typeof services.api.startTask>>>();
  const log = vi.spyOn(services.logger, "append");
  vi.spyOn(services.api, "startTask").mockReturnValueOnce(request.promise);
  const start = await screen.findByRole("button", { name: appI18n.t("task.start") });
  await userEvent.click(start);
  await waitFor(() => {
    expect(start.getAttribute("aria-busy")).toBe("true");
  });
  const failure = taskStartFailure;
  const error = new RpcError({
    code: failure.code,
    method: "task.start",
    message: "start rejected",
    data: failure,
  });
  await act(async () => {
    request.reject(error);
  });
  await waitFor(() => {
    expect(start.getAttribute("aria-busy")).toBe("false");
  });
  expect(start).toBeEnabled();
  const diagnostic = log.mock.calls.find(([, , context]) => context?.action === "start");
  expect(diagnostic?.[2]).toMatchObject({
    action: "start",
    method: error.method,
    code: error.code,
    details: JSON.stringify(failure),
  });
});

it("shows the Git checkout cause after Start fails and lets the operator try again", async () => {
  const diagnostic = "git-lfs filter-process: command not found";
  mountTaskDetailSurface(backlogTaskFixture(taskDetailResponse), {
    routes: [taskStartRoute(() => taskStartCheckoutFailure("task-1", diagnostic))],
  });
  render(<Toaster />);
  const start = await screen.findByRole("button", { name: appI18n.t("task.start") });
  await userEvent.click(start);
  expect(await screen.findByText((text) => text.endsWith(diagnostic))).toBeVisible();
  expect(start).toBeEnabled();
});

it("starts the persisted Task without submitting a dirty title or description draft", async () => {
  const services = mountTaskDetailSurface(backlogTaskFixture(taskDetailResponse), {
    routes: [taskStartRoute(taskStartApplied)],
  });
  const start = vi.spyOn(services.api, "startTask");
  const update = vi.spyOn(services.api, "updateTask");
  const user = userEvent.setup({ delay: null });

  const title = await screen.findByRole("textbox", { name: appI18n.t("task.name") });
  await user.clear(title);
  await user.type(title, "Unsaved title");
  await user.click(screen.getByRole("textbox", { name: appI18n.t("task.description") }));
  const description = await screen.findByRole("textbox", { name: appI18n.t("task.description") });
  await user.clear(description);
  await user.type(description, "Unsaved description");

  await user.click(screen.getByTestId("task-detail-start"));

  await waitFor(() => {
    expect(start).toHaveBeenCalledTimes(1);
  });
  expect(update).not.toHaveBeenCalled();
  expect(start.mock.calls[0]?.[0]).toMatchObject({
    taskID: "00000000-0000-4000-8000-000000000001",
    proceedDespiteDependencies: false,
  });
});

it("focuses Dependencies in-place for every View deps request without a sidebar host", async () => {
  const scrollTo = vi.fn();
  Object.defineProperty(HTMLElement.prototype, "scrollTo", {
    configurable: true,
    value: scrollTo,
  });
  mountTaskDetailSurface(backlogTaskFixture(taskDetailResponse), {
    routes: [taskStartRoute(() => taskStartNeedsDependencies(1))],
  });
  const user = userEvent.setup({ delay: null });
  const start = await screen.findByTestId("task-detail-start");

  await user.click(start);
  const firstViewDependencies = await screen.findByTestId("dependency-confirmation-view");
  const firstRequestBaseline = scrollTo.mock.calls.length;
  await user.click(firstViewDependencies);
  await waitFor(() => {
    expect(scrollTo.mock.calls.length).toBeGreaterThan(firstRequestBaseline);
  });

  await user.click(start);
  const secondViewDependencies = await screen.findByTestId("dependency-confirmation-view");
  const secondRequestBaseline = scrollTo.mock.calls.length;
  await user.click(secondViewDependencies);
  await waitFor(() => {
    expect(scrollTo.mock.calls.length).toBeGreaterThan(secondRequestBaseline);
  });
});
