import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "bun:test";
import userEvent from "@testing-library/user-event";
import { Streamdown } from "streamdown";

import { StaticMarkdown } from "./MarkdownText";
import { MarkdownLinkProvider } from "./markdownLinks";

it("parses each static Markdown value once without a hydration reparse", () => {
  const parsed = vi.fn();
  const plugins = [() => parsed];
  const content = (value: string) => (
    <Streamdown mode="static" remarkPlugins={plugins}>
      {value}
    </Streamdown>
  );
  const view = render(content("First **message**"));
  expect(parsed).toHaveBeenCalledTimes(1);

  view.rerender(content("First **message**"));
  expect(parsed).toHaveBeenCalledTimes(1);

  view.rerender(content("Second **message**"));
  expect(parsed).toHaveBeenCalledTimes(2);
});

describe("StaticMarkdown task lists", () => {
  it("replaces an editable checklist without using stale source offsets", async () => {
    const onChange = vi.fn();
    const user = userEvent.setup({ delay: null });
    const initialValue = "- [ ] Keep the Markdown source";
    const updatedValue = "New context\n\n- [ ] Keep the Markdown source";
    const view = render(
      <StaticMarkdown
        onTaskListChange={onChange}
        taskListItemToggleLabel={() => "Toggle item"}
        value={initialValue}
      />,
    );

    view.rerender(
      <StaticMarkdown
        onTaskListChange={onChange}
        taskListItemToggleLabel={() => "Toggle item"}
        value={updatedValue}
      />,
    );
    await user.click(screen.getByRole("checkbox"));

    expect(onChange).toHaveBeenCalledWith("New context\n\n- [x] Keep the Markdown source");
  });

  it("toggles the selected task marker without rewriting surrounding Markdown", async () => {
    const onChange = vi.fn();
    const user = userEvent.setup({ delay: null });
    const value = "Before\n\n3. [X] **Keep this formatting**\n\nAfter";

    render(
      <StaticMarkdown
        onTaskListChange={onChange}
        taskListItemToggleLabel={() => "Toggle item"}
        value={value}
      />,
    );

    await user.click(screen.getByRole("checkbox"));

    expect(onChange).toHaveBeenCalledWith("Before\n\n3. [ ] **Keep this formatting**\n\nAfter");
  });
});

describe("Chat Session-link destinations", () => {
  const sessionID = "7cb6142f-40ee-4a68-a65c-dc8f0ca1e78f";
  const canonical = `kent://session/${sessionID}`;

  it.each([
    { markdown: `[link](${canonical})`, destination: canonical },
    { markdown: `[link](KENT://session/${sessionID})`, destination: `KENT://session/${sessionID}` },
    { markdown: `[link](KeNt://session/${sessionID})`, destination: `KeNt://session/${sessionID}` },
    { markdown: `[link](kent&#58;//session/${sessionID})`, destination: canonical },
  ])(
    "submits the rendered Session-link destination without a native href",
    async ({ markdown, destination }) => {
      const onSessionLink = vi.fn();
      const user = userEvent.setup({ delay: null });
      render(
        <MarkdownLinkProvider openExternal={vi.fn()}>
          <StaticMarkdown onSessionLink={onSessionLink} value={markdown} />
        </MarkdownLinkProvider>,
      );
      const action = screen.getByRole("button", { name: "link" });

      expect(action).not.toHaveAttribute("href");
      await user.click(action);

      expect(onSessionLink).toHaveBeenCalledWith(destination);
    },
  );
});

it("keeps sanitized HTTPS links clickable when URL parsing normalizes path backslashes", async () => {
  const openExternal = vi.fn();
  const user = userEvent.setup({ delay: null });

  render(
    <MarkdownLinkProvider openExternal={openExternal}>
      <StaticMarkdown value={'<a href="https://example.com/a\\b">ordinary</a>'} />
    </MarkdownLinkProvider>,
  );

  const link = screen.getByRole("link", { name: "ordinary" });
  expect(link).toHaveAttribute("href", "https://example.com/a/b");
  await user.click(link);
  expect(openExternal).toHaveBeenCalledWith("https://example.com/a/b");
});
