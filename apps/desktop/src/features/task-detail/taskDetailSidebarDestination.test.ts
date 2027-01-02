import { expect, it, vi } from "bun:test";
import type { SidebarDestination } from "@/app-facade";
import { taskDetailSidebarDestination } from "./taskDetailSidebarDestination";

it("preserves host fields only while replacing the same Task Detail", () => {
  const onMutated = vi.fn();
  const current: Extract<SidebarDestination, { kind: "taskDetail" }> = {
    kind: "taskDetail",
    inboxNav: true,
    mode: "overlay",
    onMutated,
    taskID: "00000000-0000-4000-8000-000000000001",
  };

  expect(
    taskDetailSidebarDestination(current, "00000000-0000-4000-8000-000000000001", {
      kind: "dependencies",
    }),
  ).toEqual({
    kind: "taskDetail",
    inboxNav: true,
    initialFocus: { kind: "dependencies" },
    mode: "overlay",
    onMutated,
    taskID: "00000000-0000-4000-8000-000000000001",
  });
  expect(taskDetailSidebarDestination(current, "00000000-0000-4000-8000-000000000002")).toEqual({
    kind: "taskDetail",
    mode: "overlay",
    taskID: "00000000-0000-4000-8000-000000000002",
  });
});
