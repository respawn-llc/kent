import { describe, expect, it } from "bun:test";
import { screen, waitFor } from "@testing-library/react";

import { createTestSidebarNavigator } from "@/test-support/sidebar";
import {
  mountTaskDetailSurface,
  taskDetailResponse,
  taskGetRoute,
  taskMissingRoute,
} from "@/test-support/task-detail";
import { appI18n } from "@/i18n";

describe("TaskDetailSurface sidebar ownership", () => {
  it("dismisses a typed missing Task before mounting content or capture ownership", async () => {
    const page = createTestSidebarNavigator();
    mountTaskDetailSurface(taskDetailResponse, {
      navigator: page,
      routes: [taskMissingRoute("00000000-0000-4000-8000-000000000001")],
    });
    await waitFor(() => {
      expect(page.back).toHaveBeenCalledTimes(1);
    });
    expect(page.registerCapture).not.toHaveBeenCalled();
  });

  it("keeps ordinary failures in the existing recovery surface", async () => {
    const page = createTestSidebarNavigator();
    mountTaskDetailSurface(taskDetailResponse, {
      navigator: page,
      routes: [
        taskGetRoute(() => {
          throw new Error("offline");
        }),
      ],
    });
    expect(await screen.findByTestId("error-state")).toBeInTheDocument();
    expect(page.back).not.toHaveBeenCalled();
  });

  it("opens without sidebar capture ownership", async () => {
    mountTaskDetailSurface(taskDetailResponse);
    expect(await screen.findByRole("textbox", { name: appI18n.t("task.name") })).toBeInTheDocument();
  });
});
