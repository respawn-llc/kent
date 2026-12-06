import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "bun:test";

import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { WorkflowParameterOutput } from "./WorkflowParameterOutput";

it.each([
  "No migrations or contract changes.",
  "/tmp/report.",
  " ./report.txt",
  "/tmp/report.txt\nFollow-up",
  "![report](/tmp/report.png)",
])("does not inspect Markdown or an incomplete filename: %s", (value) => {
  const base = createTestServices([]);
  const load = vi.fn(base.nativeBridge.files.loadOutputFile);
  render(
    <TestAppProviders
      services={{
        ...base,
        nativeBridge: {
          ...base.nativeBridge,
          capabilities: {
            ...base.nativeBridge.capabilities,
            files: { ...base.nativeBridge.capabilities.files, stat: true },
          },
          files: { ...base.nativeBridge.files, loadOutputFile: load },
        },
      }}
    >
      <WorkflowParameterOutput value={value} />
    </TestAppProviders>,
  );
  expect(load).not.toHaveBeenCalled();
  expect(screen.queryByRole("button")).toBeNull();
});

it("renders a dot-relative value literally", () => {
  render(
    <TestAppProviders services={createTestServices([])}>
      <WorkflowParameterOutput value="./**report**.txt" />
    </TestAppProviders>,
  );
  expect(screen.getByText("./**report**.txt")).toBeInTheDocument();
});

it("retains ordinary Markdown and shows an absolute path as text in a browser", () => {
  const base = createTestServices([]);
  const load = vi.fn(base.nativeBridge.files.loadOutputFile);
  const services = {
    ...base,
    nativeBridge: {
      ...base.nativeBridge,
      files: { ...base.nativeBridge.files, loadOutputFile: load },
    },
  };
  render(
    <TestAppProviders services={services}>
      <WorkflowParameterOutput value={"**Result** [web](https://example.com)"} />
      <WorkflowParameterOutput value="/tmp/a%20#?.png" />
    </TestAppProviders>,
  );
  expect(screen.getByRole("link").getAttribute("href")).toBe("https://example.com/");
  expect(screen.getByText("Result")).toBeInTheDocument();
  expect(screen.getByText("/tmp/a%20#?.png")).toBeInTheDocument();
  expect(load).not.toHaveBeenCalled();
});

it("opens a whole external URL", async () => {
  const base = createTestServices([]);
  const external = vi.fn(async () => undefined);
  const services = {
    ...base,
    nativeBridge: {
      ...base.nativeBridge,
      links: { ...base.nativeBridge.links, openExternal: external },
    },
  };
  render(
    <TestAppProviders services={services}>
      <WorkflowParameterOutput value="https://example.com/review?text=a%20b" />
    </TestAppProviders>,
  );
  const navigation = vi.spyOn(window, "open").mockReturnValue(null);
  try {
    await userEvent.click(screen.getByRole("link"));
    expect(external).toHaveBeenCalledWith("https://example.com/review?text=a%20b");
  } finally {
    navigation.mockRestore();
  }
});

it.each([
  { value: "/tmp/My artifact%20#?.png", target: { exactPath: "/tmp/My artifact%20#?.png" } },
  { value: "/tmp/My artifact.c++", target: { exactPath: "/tmp/My artifact.c++" } },
  { value: "/tmp/My artifact.結果", target: { exactPath: "/tmp/My artifact.結果" } },
  { value: "/tmp/My artifact.png ", target: { exactPath: "/tmp/My artifact.png " } },
  { value: "/tmp/My artifact.png backup", target: { exactPath: "/tmp/My artifact.png backup" } },
  { value: "~/My artifact.png", target: { exactPath: "~/My artifact.png" } },
  { value: "C:\\work\\artifact.png", target: { exactPath: "C:\\work\\artifact.png" } },
  { value: "file:///C:/work/a%2520%23%3F.png", target: { fileUrl: "file:///C:/work/a%2520%23%3F.png" } },
])(
  "loads a visible absolute file without a Task root and keeps its open target after decoder failure: $value",
  async ({ value, target }) => {
    const previous = Object.getOwnPropertyDescriptor(globalThis, "IntersectionObserver");
    const previousEventTarget = Object.getOwnPropertyDescriptor(globalThis, "EventTarget");
    // Happy DOM's exposed EventTarget is not the constructor in its Node prototype chain.
    const nodeParent: unknown = Object.getPrototypeOf(Node.prototype);
    if (nodeParent === null) throw new Error("DOM Node has no EventTarget prototype");
    const domEventTarget: unknown = Object.getOwnPropertyDescriptor(nodeParent, "constructor")?.value;
    if (domEventTarget === undefined) throw new Error("DOM EventTarget constructor is unavailable");
    Object.defineProperty(globalThis, "EventTarget", { configurable: true, value: domEventTarget });
    const observations = new Map<Element, (visible: boolean) => void>();
    Object.defineProperty(globalThis, "IntersectionObserver", {
      configurable: true,
      value: class {
        constructor(
          private readonly notify: (entries: { target: Element; isIntersecting: boolean }[]) => void,
        ) {}
        observe(target: Element) {
          observations.set(target, (isIntersecting) => {
            this.notify([{ target, isIntersecting }]);
          });
        }
        unobserve(target: Element) {
          observations.delete(target);
        }
        disconnect() {
          observations.clear();
        }
      },
    });
    const base = createTestServices([]);
    const load = vi.fn(async () => ({
      kind: "image" as const,
      target,
      url: "blob:artifact",
      release: vi.fn(),
    }));
    const open = vi.fn(async () => undefined);
    const services = {
      ...base,
      nativeBridge: {
        ...base.nativeBridge,
        capabilities: {
          ...base.nativeBridge.capabilities,
          files: { ...base.nativeBridge.capabilities.files, stat: true, open: true },
        },
        files: { ...base.nativeBridge.files, loadOutputFile: load, openDefault: open },
      },
    };
    const view = render(
      <TestAppProviders services={services}>
        <WorkflowParameterOutput value={value} />
      </TestAppProviders>,
    );
    try {
      await waitFor(() => {
        expect(observations.size).toBeGreaterThan(0);
      });
      act(() => {
        for (const show of observations.values()) show(true);
      });
      const image = await screen.findByRole("img");
      act(() => {
        for (const show of observations.values()) show(false);
      });
      expect(screen.getByRole("img")).toBe(image);
      fireEvent.error(image);
      expect(screen.queryByRole("img")).not.toBeInTheDocument();
      await userEvent.click(screen.getByRole("button"));
      await waitFor(() => {
        expect(open).toHaveBeenCalledWith(target);
      });
      expect(load).toHaveBeenCalledWith(target);
      expect(load).toHaveBeenCalledTimes(1);
    } finally {
      view.unmount();
      if (previous === undefined) Reflect.deleteProperty(globalThis, "IntersectionObserver");
      else Object.defineProperty(globalThis, "IntersectionObserver", previous);
      if (previousEventTarget === undefined) Reflect.deleteProperty(globalThis, "EventTarget");
      else Object.defineProperty(globalThis, "EventTarget", previousEventTarget);
    }
  },
);
