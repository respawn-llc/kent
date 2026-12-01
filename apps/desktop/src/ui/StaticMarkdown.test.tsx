import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "bun:test";
import userEvent from "@testing-library/user-event";
import { Streamdown } from "streamdown";

import { StaticMarkdown } from "./MarkdownText";
import { MarkdownLinkProvider } from "./markdownLinks";
import type { MarkdownLocalFiles } from "./markdownLocalFiles";

it("uses the first definition of a local Markdown reference", () => {
  const renderFile = vi.fn<MarkdownLocalFiles["render"]>((_target, fallback) => <span>{fallback}</span>);
  render(
    <MarkdownLinkProvider openExternal={vi.fn()}>
      <StaticMarkdown
        localFiles={{ render: renderFile }}
        value={"[report][r]\n\n[r]: ./first.txt\n[r]: ./second.txt"}
      />
    </MarkdownLinkProvider>,
  );
  expect(renderFile.mock.calls.map(([target]) => target)).toEqual([{ kind: "file", path: "./first.txt" }]);
});

it.each([
  { value: "/tmp/a%20#?.png", path: "/tmp/a%20#?.png" },
  { value: "C:/work/result%20#?.png", path: "C:/work/result%20#?.png" },
  { value: "C:\\work\\result%20#?.png", path: "C:\\work\\result%20#?.png" },
  { value: "file:///tmp/a%2520%23%3F.png", path: "/tmp/a%20#?.png", fileUrl: "file:///tmp/a%2520%23%3F.png" },
  {
    value: "file:///C:/work/a%2520%23%3F.png",
    path: "/C:/work/a%20#?.png",
    fileUrl: "file:///C:/work/a%2520%23%3F.png",
  },
  { value: "https://example.com/file.png", path: null },
  { value: "See **this** file", path: null },
])(
  "classifies a whole output value without rewriting literal filenames: $value",
  ({ value, path, fileUrl }) => {
    const renderFile = vi.fn<MarkdownLocalFiles["render"]>((_target, fallback) => <span>{fallback}</span>);
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown localFiles={{ render: renderFile }} value={value} />
      </MarkdownLinkProvider>,
    );
    expect(renderFile.mock.calls.map(([target]) => target)).toEqual(
      path === null ? [] : [{ kind: "file", path, ...(fileUrl === undefined ? {} : { fileUrl }) }],
    );
  },
);

it("offers parsed local Markdown destinations to opt-in rendering without exposing local image sources", () => {
  const renderFile = vi.fn<MarkdownLocalFiles["render"]>((_target, fallback) => <span>{fallback}</span>);
  render(
    <MarkdownLinkProvider openExternal={vi.fn()}>
      <StaticMarkdown
        localFiles={{ render: renderFile }}
        value={
          "[file](<../a%20b.txt>) ![photo](./a%2520%23%3F.png) [escaped](../a\\(b\\).txt) [absolute](/work/link/../a%2520%23%3F.txt)"
        }
      />
    </MarkdownLinkProvider>,
  );
  expect(renderFile.mock.calls.map(([target]) => target)).toEqual([
    { kind: "file", path: "../a b.txt" },
    { kind: "file", path: "./a%20#?.png" },
    { kind: "file", path: "../a(b).txt" },
    { kind: "file", path: "/work/link/../a%20#?.txt" },
  ]);
  expect(screen.queryByRole("img")).toBeNull();
});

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
