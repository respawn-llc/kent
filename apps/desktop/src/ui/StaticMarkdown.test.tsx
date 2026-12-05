import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "bun:test";
import userEvent from "@testing-library/user-event";
import { Streamdown } from "streamdown";

import { StaticMarkdown, StreamingMarkdown } from "./MarkdownText";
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

describe("Chat Session-link destinations", () => {
  const sessionID = "7cb6142f-40ee-4a68-a65c-dc8f0ca1e78f";
  const canonical = `kent://session/${sessionID}`;

  it.each([
    { destination: canonical, expected: { kind: "url", source: "raw", value: canonical } },
    {
      destination: `KENT://session/${sessionID}`,
      expected: { kind: "url", source: "raw", value: `KENT://session/${sessionID}` },
    },
    {
      destination: `kent://session:bad/${sessionID}`,
      expected: { kind: "url", source: "raw", value: `kent://session:bad/${sessionID}` },
    },
    {
      destination: `&#107;ent://session/${sessionID}`,
      expected: { kind: "url", source: "raw", value: `&#107;ent://session/${sessionID}` },
    },
  ])("keeps the original Session-link destination inert in the DOM", async ({ destination, expected }) => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown onSessionLink={onSessionLink} value={`[link](${destination})`} />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button", { name: "link" });

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith(expected);
  });

  it("captures a reference definition's original Session destination", async () => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown onSessionLink={onSessionLink} value={`[link][session]\n\n[session]: ${canonical}`} />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button", { name: "link" });

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: canonical });
  });

  it("opens a live reference after its later definition arrives", async () => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    const beforeDefinition =
      "[link][session]\n\nFirst intervening paragraph.\n\nSecond intervening paragraph.";
    const view = render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StreamingMarkdown onSessionLink={onSessionLink} value={beforeDefinition} />
      </MarkdownLinkProvider>,
    );

    view.rerender(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StreamingMarkdown
          onSessionLink={onSessionLink}
          value={`${beforeDefinition}\n\n[session]: ${canonical}`}
        />
      </MarkdownLinkProvider>,
    );
    const action = await screen.findByRole("button");

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: canonical });
  });

  it("preserves a leading space in an angle-delimited Session candidate", async () => {
    const destination = ` kent://session/${sessionID}`;
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown onSessionLink={onSessionLink} value={`[link](<${destination}>)`} />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button", { name: "link" });

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: destination });
  });

  it("preserves a backslash in a Session candidate path", async () => {
    const destination = `${canonical}\\suffix`;
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown onSessionLink={onSessionLink} value={`[link](${destination})`} />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button", { name: "link" });

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: destination });
  });

  it("preserves an entity-decoded malformed reference destination", async () => {
    const destination = `&#107;ent&#58;//session/${sessionID}`;
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown
          onSessionLink={onSessionLink}
          value={`[link][session]\n\n[session]: ${destination}`}
        />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button", { name: "link" });

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: destination });
  });

  it("captures an autolink's original Session destination", async () => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown onSessionLink={onSessionLink} value={`<${canonical}>`} />
      </MarkdownLinkProvider>,
    );
    const action = screen.getByRole("button");

    expect(action).not.toHaveAttribute("href");
    await user.click(action);

    expect(onSessionLink).toHaveBeenCalledWith({ kind: "url", source: "raw", value: canonical });
  });

  it("does not dispatch a later Session definition when an ordinary duplicate wins", async () => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown
          onSessionLink={onSessionLink}
          value={`[link][session]\n\n[session]: https://example.com/first\n[session]: ${canonical}`}
        />
      </MarkdownLinkProvider>,
    );
    const anchor = screen.getByText("link", { selector: "a" });

    await user.click(anchor);

    expect(onSessionLink).not.toHaveBeenCalled();
  });

  it("does not trust author-supplied Session-link provenance attributes", async () => {
    const onSessionLink = vi.fn();
    const user = userEvent.setup({ delay: null });
    render(
      <MarkdownLinkProvider openExternal={vi.fn()}>
        <StaticMarkdown
          onSessionLink={onSessionLink}
          value={`<a href="https://example.com" data-kent-destination="${canonical}">forged</a>`}
        />
      </MarkdownLinkProvider>,
    );
    const anchor = screen.getByText("forged", { selector: "a" });

    await user.click(anchor);

    expect(onSessionLink).not.toHaveBeenCalled();
  });
});
