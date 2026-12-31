import { act, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "bun:test";

import { pendingWorkItemIDFromProto } from "@/api";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { finishElapsedAnimations } from "@/test-support/scheduling";
import { row } from "@/test-support/transcript-window";
import { SharedTextMotion } from "@/ui";
import { ChatMessageMotion } from "../ChatMessageMotion";
import type { OutgoingInput } from "../OutgoingInputPresentation";
import { ChatUserMessage } from "./ChatUserMessage";

it.each([100, 400])("preserves the original text flight when commitment arrives at %ims", async (delay) => {
  vi.useFakeTimers();
  const start = Date.now();
  const clock = vi.spyOn(performance, "now").mockImplementation(() => Date.now() - start);
  const bounds = vi
    .spyOn(HTMLElement.prototype, "getBoundingClientRect")
    .mockReturnValue(new DOMRect(20, 20, 240, 30));
  const motion = new SharedTextMotion();
  const services = createTestServices([]);
  const input: OutgoingInput = {
    inputID: pendingWorkItemIDFromProto(crypto.randomUUID()),
    text: "A submitted message",
    intent: "send",
    placement: "bubble",
    confirmation: "awaiting",
    disposition: null,
  };
  const received = row(1, { text: input.text, queueItemIds: [input.inputID.toJSONValue()] });
  const composer = document.createElement("textarea");
  composer.value = input.text;
  document.body.append(composer);
  motion.capture(input.inputID.toJSONValue(), composer);
  composer.remove();
  const content = (committed: boolean) => (
    <TestAppProviders services={services}>
      <ChatMessageMotion motion={motion}>
        {committed ? (
          <ChatUserMessage
            item={{
              kind: "user",
              state: "committed",
              key: "1:1",
              row: received,
              value: received.row.value,
            }}
            edit={{ onEdit: vi.fn() }}
          />
        ) : (
          <ChatUserMessage preview={input} />
        )}
      </ChatMessageMotion>
    </TestAppProviders>
  );
  const view = render(content(false));
  const advanceFlight = async (ms: number) => {
    await act(async () => {
      vi.advanceTimersByTime(ms);
      finishElapsedAnimations();
    });
  };
  try {
    const text = within(view.container).getByText(input.text);
    const flyingText = screen.getAllByText(input.text).find((element) => element !== text);
    expect(flyingText).toBeInTheDocument();
    expect(text).not.toBeVisible();
    await advanceFlight(delay);
    view.rerender(content(true));

    expect(within(view.container).getByText(input.text)).toBe(text);
    if (delay < 350) {
      expect(flyingText).toBeInTheDocument();
      expect(text).not.toBeVisible();
      await advanceFlight(349 - delay);
      expect(text).not.toBeVisible();
      await advanceFlight(1);
    }
    expect(text).toBeVisible();
    expect(flyingText).not.toBeInTheDocument();
  } finally {
    view.unmount();
    motion.dispose();
    bounds.mockRestore();
    clock.mockRestore();
    vi.useRealTimers();
  }
});
