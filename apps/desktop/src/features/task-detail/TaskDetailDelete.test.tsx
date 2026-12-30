import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, mock, vi } from "bun:test";
import type { toast } from "sonner";
import { BranchCleanupOutcomeKind } from "@/api";

import { appI18n } from "@/i18n";
import { createTestSidebarNavigator } from "@/test-support/sidebar";

const statusError = vi.fn(() => "status-error");
const statusWarning = vi.fn<typeof toast.warning>(() => "status-warning");
await mock.module("sonner", () => {
  const toast = Object.assign(
    vi.fn(() => "status"),
    {
      dismiss: vi.fn(),
      error: statusError,
      info: vi.fn(() => "status-info"),
      success: vi.fn(() => "status-success"),
      warning: statusWarning,
    },
  );
  return { toast, Toaster: () => null };
});

const {
  mountTaskDetailSurface,
  taskDetailResponse,
  taskActionFixture,
  taskDeleteRoute,
  taskDeleted,
  taskAlreadyDeleted,
} = await import("@/test-support/task-detail");
const { branchCleanupOutcomeFixture } = await import("@/test-support/api");

function taskWithDelete(canDelete: boolean) {
  return taskActionFixture(taskDetailResponse, { canDelete });
}

it("shows Delete only for a clean deletable Task and replaces it with Save while dirty", async () => {
  mountTaskDetailSurface(taskWithDelete(true));
  const user = userEvent.setup({ delay: null });
  const deleteLabel = appI18n.t("board.deleteTask");
  const saveLabel = appI18n.t("task.save");

  expect(await screen.findByRole("button", { name: deleteLabel })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: saveLabel })).not.toBeInTheDocument();

  const title = screen.getByRole("textbox", { name: appI18n.t("task.name") });
  await user.type(title, " changed");

  expect(screen.getByRole("button", { name: saveLabel })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: deleteLabel })).not.toBeInTheDocument();
  const inactiveDelete = screen.getByTestId("task-detail-delete");
  expect(inactiveDelete).toBeDisabled();
  expect(inactiveDelete).toHaveAttribute("aria-hidden", "true");
  expect(inactiveDelete).toHaveAttribute("tabindex", "-1");
});

it("leaves the clean title action slot empty when Delete is unavailable", async () => {
  mountTaskDetailSurface(taskWithDelete(false));

  await screen.findByRole("textbox", { name: appI18n.t("task.name") });
  expect(screen.queryByRole("button", { name: appI18n.t("board.deleteTask") })).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: appI18n.t("task.save") })).not.toBeInTheDocument();
});

it("dismisses its exact host after successful deletion", async () => {
  const onDeleteDismiss = vi.fn(async () => ({ kind: "accepted" as const }));
  const services = mountTaskDetailSurface(taskWithDelete(true), {
    onDeleteDismiss,
    routes: [
      taskDeleteRoute(async () => {
        expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
        return taskDeleted();
      }),
    ],
  });
  const removeTask = vi.spyOn(services.api, "deleteTask");
  const user = userEvent.setup({ delay: null });
  const deleteLabel = appI18n.t("board.deleteTask");

  await user.click(await screen.findByRole("button", { name: deleteLabel }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", {
      name: appI18n.t("board.deleteTaskConfirm"),
    }),
  );

  await waitFor(() => {
    expect(removeTask).toHaveBeenCalledTimes(1);
    expect(onDeleteDismiss).toHaveBeenCalledTimes(1);
  });
  expect(statusWarning).not.toHaveBeenCalled();
});

it("warns about retained branch cleanup after unmount while still completing deletion", async () => {
  const branchName = "kent/retained-task-detail";
  const diagnostic = "branch could not be removed";
  const cleanup = branchCleanupOutcomeFixture(
    BranchCleanupOutcomeKind.WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED,
    branchName,
    diagnostic,
  );
  const { deferred } = await import("@/test-support/chat-runtime");
  const response = deferred<ReturnType<typeof taskDeleted>>();
  const onDeleteDismiss = vi.fn(async () => ({ kind: "accepted" as const }));
  const services = mountTaskDetailSurface(taskWithDelete(true), {
    onDeleteDismiss,
    routes: [taskDeleteRoute(async () => response.promise)],
  });
  const remove = vi.spyOn(services.api, "deleteTask");
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: appI18n.t("board.deleteTask") }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", {
      name: appI18n.t("board.deleteTaskConfirm"),
    }),
  );
  await waitFor(() => {
    expect(remove).toHaveBeenCalledTimes(1);
  });
  services.unmountTaskDetail();
  response.resolve(taskDeleted(cleanup));
  await waitFor(() => {
    expect(onDeleteDismiss).toHaveBeenCalledTimes(1);
    expect(statusWarning).toHaveBeenCalledTimes(1);
  });
  expect(statusWarning.mock.calls[0]?.[1]?.description).toContain(branchName);
  expect(statusWarning.mock.calls[0]?.[1]?.description).toContain(diagnostic);
  expect(statusError).not.toHaveBeenCalled();
});

it("dismisses the exact current sidebar page after successful deletion", async () => {
  const navigator = createTestSidebarNavigator();
  mountTaskDetailSurface(taskWithDelete(true), {
    navigator,
    routes: [taskDeleteRoute()],
  });
  const user = userEvent.setup({ delay: null });

  await user.click(await screen.findByRole("button", { name: appI18n.t("board.deleteTask") }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", {
      name: appI18n.t("board.deleteTaskConfirm"),
    }),
  );

  await waitFor(() => {
    expect(navigator.close).toHaveBeenCalledTimes(1);
  });
});

it("treats typed Task-not-found as deletion and lets the user retry an ordinary request failure", async () => {
  let attempts = 0;
  const onDeleteDismiss = vi.fn(async () => ({ kind: "accepted" as const }));
  const services = mountTaskDetailSurface(taskWithDelete(true), {
    onDeleteDismiss,
    routes: [
      taskDeleteRoute(async () => {
        attempts += 1;
        if (attempts === 1) {
          throw new Error("temporary failure");
        }
        return taskAlreadyDeleted("00000000-0000-4000-8000-000000000001");
      }),
    ],
  });
  const removeTask = vi.spyOn(services.api, "deleteTask");
  const user = userEvent.setup({ delay: null });
  const deleteLabel = appI18n.t("board.deleteTask");
  const confirmLabel = appI18n.t("board.deleteTaskConfirm");

  await user.click(await screen.findByRole("button", { name: deleteLabel }));
  const confirm = within(screen.getByRole("dialog")).getByRole("button", { name: confirmLabel });
  await user.click(confirm);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  await waitFor(() => {
    expect(removeTask).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("button", { name: deleteLabel })).not.toBeDisabled();
    expect(onDeleteDismiss).not.toHaveBeenCalled();
  });

  await user.click(screen.getByRole("button", { name: deleteLabel }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: confirmLabel }));
  await waitFor(() => {
    expect(removeTask).toHaveBeenCalledTimes(2);
    expect(onDeleteDismiss).toHaveBeenCalledTimes(1);
  });
});

it("surfaces an exact-host dismissal failure without closing a replacement", async () => {
  const onDeleteDismiss = vi.fn(async () => ({
    kind: "failed" as const,
    error: new Error("dismiss failed"),
  }));
  mountTaskDetailSurface(taskWithDelete(true), {
    onDeleteDismiss,
    routes: [taskDeleteRoute()],
  });
  const user = userEvent.setup({ delay: null });
  const deleteLabel = appI18n.t("board.deleteTask");

  await user.click(await screen.findByRole("button", { name: deleteLabel }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", {
      name: appI18n.t("board.deleteTaskConfirm"),
    }),
  );
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  await waitFor(() => {
    expect(onDeleteDismiss).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("button", { name: deleteLabel })).not.toBeDisabled();
    expect(statusError).toHaveBeenLastCalledWith(
      expect.anything(),
      expect.objectContaining({ id: "task-detail-delete-dismiss-error" }),
    );
  });
});

it("still best-effort dismisses its exact host when ordinary Task Detail content is replaced in flight", async () => {
  let resolveDelete: (() => void) | undefined;
  const onDeleteDismiss = vi.fn(async () => ({ kind: "accepted" as const }));
  const services = mountTaskDetailSurface(taskWithDelete(true), {
    onDeleteDismiss,
    routes: [
      taskDeleteRoute(
        async () =>
          new Promise<ReturnType<typeof taskDeleted>>((resolve) => {
            resolveDelete = () => {
              resolve(taskDeleted());
            };
          }),
      ),
    ],
  });
  const removeTask = vi.spyOn(services.api, "deleteTask");
  const user = userEvent.setup({ delay: null });
  const deleteLabel = appI18n.t("board.deleteTask");

  await user.click(await screen.findByRole("button", { name: deleteLabel }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", {
      name: appI18n.t("board.deleteTaskConfirm"),
    }),
  );
  await waitFor(() => {
    expect(removeTask).toHaveBeenCalledTimes(1);
  });

  services.unmountTaskDetail();
  resolveDelete?.();

  await waitFor(() => {
    expect(onDeleteDismiss).toHaveBeenCalledTimes(1);
  });
});
