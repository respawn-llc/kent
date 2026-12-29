import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "bun:test";

import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { WorkflowParameterOutput } from "./WorkflowParameterOutput";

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
  { value: "/tmp/My artifact%20#?.png", outcome: "image" },
  { value: "\\\\server\\share\\My artifact.png", outcome: "image" },
  { value: "/tmp/report.pdf", outcome: "preview_failed" },
  { value: "/tmp/missing.txt", outcome: "missing" },
  { value: "**Result**", outcome: "unavailable" },
] as const)("renders the native $outcome outcome for $value once visible", async ({ value, outcome }) => {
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
  const load = vi.fn(async () => {
    if (outcome === "preview_failed") return { kind: outcome, diagnostic: "Preview could not read the file" };
    if (outcome === "image") return { kind: outcome, url: "blob:artifact", release: vi.fn() };
    return { kind: outcome };
  });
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
    expect(load).not.toHaveBeenCalled();
    await act(async () => {
      for (const show of observations.values()) show(true);
    });
    expect(load).toHaveBeenCalledWith(value);
    expect(load).toHaveBeenCalledTimes(1);
    if (outcome === "missing" || outcome === "unavailable") {
      expect(screen.getByText(outcome === "missing" ? value : "Result")).toBeInTheDocument();
      expect(screen.queryByRole("button")).not.toBeInTheDocument();
      return;
    }
    if (outcome === "image") {
      const image = await screen.findByRole("img");
      act(() => {
        for (const show of observations.values()) show(false);
      });
      expect(screen.getByRole("img")).toBe(image);
      fireEvent.error(image);
    }
    const action = await screen.findByRole("button");
    expect(screen.queryByRole("img")).not.toBeInTheDocument();
    await userEvent.click(action);
    await waitFor(() => {
      expect(open).toHaveBeenCalledWith({ parameterValue: value });
    });
    expect(load).toHaveBeenCalledTimes(1);
  } finally {
    view.unmount();
    if (previous === undefined) Reflect.deleteProperty(globalThis, "IntersectionObserver");
    else Object.defineProperty(globalThis, "IntersectionObserver", previous);
    if (previousEventTarget === undefined) Reflect.deleteProperty(globalThis, "EventTarget");
    else Object.defineProperty(globalThis, "EventTarget", previousEventTarget);
  }
});
