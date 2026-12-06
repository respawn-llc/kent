import { expect, it, vi } from "bun:test";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Toaster } from "sonner";

import { appI18n } from "@/i18n";
import { createBrowserNativeBridge } from "@/test-support/native-bridge";
import { mountTaskDetailSurface, taskApprovalPage, taskDetailResponse } from "@/test-support/task-detail";

it("copies the selected Parameter's original value including Markdown syntax and whitespace", async () => {
  const value = "  **Changes**\n\n- Review [the report](https://example.com)\n";
  const copy = vi.fn(async () => undefined);
  const bridge = createBrowserNativeBridge();
  const surface = mountTaskDetailSurface(taskDetailResponse, {
    attention: taskApprovalPage({ name: "summary", value }),
    nativeBridge: {
      ...bridge,
      capabilities: {
        ...bridge.capabilities,
        clipboard: { ...bridge.capabilities.clipboard, writeText: true },
      },
      clipboard: { ...bridge.clipboard, writeText: copy },
    },
  });
  render(<Toaster />);
  try {
    const approval = await screen.findByLabelText(appI18n.t("task.approval"));
    const button = within(approval).getByRole("button", { name: appI18n.t("task.copyOutputValue") });
    await userEvent.click(button);
    await waitFor(() => {
      expect(copy).toHaveBeenCalledWith(value);
    });
    expect(appI18n.exists("app.copied")).toBe(true);
    expect(await screen.findByText(appI18n.t("app.copied"))).toBeInTheDocument();
  } finally {
    surface.unmountTaskDetail();
  }
});
