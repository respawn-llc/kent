import { render, screen } from "@testing-library/react";
import { MotionConfig } from "motion/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, expect, it } from "bun:test";

import { ToolPresentationKind, ToolRenderKind } from "@/api";
import { committed } from "@/test-support/transcript-window";
import { appI18n, initializeI18n } from "@/i18n";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { TranscriptToolSlot } from "./TranscriptToolSlot";
import type { TranscriptToolSlotItem } from "./toolSlotTypes";

beforeAll(initializeI18n);

it("formats the image label without changing its source or offering Copy", async () => {
  const user = userEvent.setup({ delay: null });
  const path = "/Users/engineer/project/image.png";
  const item = {
    kind: "call",
    activity: "active",
    tool: committed(1, {
      case: "toolCall",
      value: {
        stepId: "step",
        toolCallId: "image-call",
        toolName: "view_image",
        presentation: {
          presentation: ToolPresentationKind.DEFAULT,
          renderBehavior: ToolPresentationKind.DEFAULT,
          renderHint: { kind: ToolRenderKind.PLAIN, path },
        },
      },
    }).row.value,
  } satisfies TranscriptToolSlotItem;
  const view = render(
    <MotionConfig skipAnimations>
      <TestAppProviders
        services={createTestServices([], undefined, { homePath: "/Users/engineer", platform: "macos" })}
      >
        <TranscriptToolSlot
          item={item}
          target={{ projectID: "project", sessionID: "session" }}
          effectiveWorkdir={null}
        />
      </TestAppProviders>
    </MotionConfig>,
  );
  expect(
    screen.getByText(appI18n.t("chat.toolRows.viewedImage", { path: "~/project/image.png" })),
  ).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.toolRows.expand") }));
  expect(screen.queryByRole("button", { name: appI18n.t("chat.toolRows.copy") })).not.toBeInTheDocument();
  expect(item.tool.presentation?.renderHint?.path).toBe(path);
  view.unmount();
});
