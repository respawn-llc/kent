import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MotionConfig } from "motion/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "bun:test";

import { installAnimatedHeightGeometry } from "@/test-support/resize-observer";

import { TranscriptDisclosure, type TranscriptDisclosureIconTone } from "./index";
import { ReducedMotionContext } from "./motion";

type FixtureProps = Readonly<{
  actions?: ReactNode;
  body?: ReactNode;
  defaultExpanded?: boolean;
  iconTone?: TranscriptDisclosureIconTone;
  liveStatus?: ReactNode;
  summary?: ReactNode;
  typeLabel?: ReactNode;
}>;

function DisclosureFixture({
  body = "Full transcript content",
  defaultExpanded = false,
  iconTone = "neutral",
  liveStatus,
  summary = "Compact transcript summary",
  typeLabel = "Context",
  ...props
}: FixtureProps) {
  const actions = Object.prototype.hasOwnProperty.call(props, "actions") ? (
    props.actions
  ) : (
    <button type="button">Copy</button>
  );
  return (
    <TranscriptDisclosure
      actions={actions}
      body={body}
      defaultExpanded={defaultExpanded}
      expandLabel="Expand transcript item"
      icon={<span>!</span>}
      iconTone={iconTone}
      collapseLabel="Collapse transcript item"
      liveStatus={liveStatus}
      summary={summary}
      typeLabel={typeLabel}
    />
  );
}

function renderDisclosure(props: FixtureProps = {}, options: Readonly<{ skipAnimations?: boolean }> = {}) {
  const disclosure = <DisclosureFixture {...props} />;
  return render(
    options.skipAnimations === false ? disclosure : <MotionConfig skipAnimations>{disclosure}</MotionConfig>,
  );
}

function RemountFixture({ mounted }: Readonly<{ mounted: boolean }>) {
  return mounted ? <DisclosureFixture /> : null;
}

function getControlledBody(disclosure: HTMLElement): HTMLElement {
  const bodyID = disclosure.getAttribute("aria-controls");
  if (bodyID === null) {
    throw new Error("Disclosure is missing aria-controls.");
  }
  return screen.getByText((_, element) => element?.id === bodyID, {
    selector: "[id]",
  });
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("TranscriptDisclosure", () => {
  it("mounts collapsed by default and exposes no body or durable actions", () => {
    renderDisclosure();

    expect(screen.getByRole("button", { name: "Expand transcript item" })).toHaveAttribute(
      "aria-expanded",
      "false",
    );
    expect(screen.queryByText("Full transcript content")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Copy" })).not.toBeInTheDocument();
  });

  it("mounts expanded when the row type supplies an expanded default", () => {
    renderDisclosure({ defaultExpanded: true });

    expect(screen.getByRole("button", { name: "Collapse transcript item" })).toHaveAttribute(
      "aria-expanded",
      "true",
    );
    expect(screen.getByText("Full transcript content")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Copy" })).toBeInTheDocument();
  });

  it("toggles from the whole disclosure header with pointer and keyboard input", async () => {
    const user = userEvent.setup({ delay: null });
    renderDisclosure();
    const header = screen.getByRole("button", { name: "Expand transcript item" });

    await user.click(header);
    expect(header).toHaveAttribute("aria-expanded", "true");

    await user.keyboard("{Enter}");
    expect(screen.getByRole("button", { name: "Expand transcript item" })).toHaveAttribute(
      "aria-expanded",
      "false",
    );
  });

  it("keeps status and actions independent from disclosure activation", async () => {
    const user = userEvent.setup({ delay: null });
    const onStatus = vi.fn();
    const onAction = vi.fn();

    renderDisclosure({
      actions: (
        <button onClick={onAction} type="button">
          Copy
        </button>
      ),
      defaultExpanded: true,
      liveStatus: (
        <button onClick={onStatus} type="button">
          Streaming
        </button>
      ),
    });

    const disclosure = screen.getByRole("button", { name: "Collapse transcript item" });
    await user.click(screen.getByRole("button", { name: "Streaming" }));
    await user.click(screen.getByRole("button", { name: "Copy" }));

    expect(onStatus).toHaveBeenCalledTimes(1);
    expect(onAction).toHaveBeenCalledTimes(1);
    expect(disclosure).toHaveAttribute("aria-expanded", "true");
  });

  it("keeps live status visible while omitting durable actions when no action slot is supplied", () => {
    renderDisclosure({
      actions: undefined,
      defaultExpanded: true,
      liveStatus: <span>Running</span>,
    });

    expect(screen.getByText("Running")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Copy" })).not.toBeInTheDocument();
  });

  it("accepts every semantic leading-icon tone through the public component", () => {
    const iconTones = ["neutral", "warning", "error", "success"] satisfies TranscriptDisclosureIconTone[];

    render(
      <MotionConfig skipAnimations>
        <div>
          {iconTones.map((iconTone) => (
            <TranscriptDisclosure
              body={`${iconTone} body`}
              collapseLabel={`Collapse ${iconTone}`}
              defaultExpanded={false}
              expandLabel={`Expand ${iconTone}`}
              icon={<span>{`${iconTone} leading icon`}</span>}
              iconTone={iconTone}
              key={iconTone}
              summary={`${iconTone} summary`}
            />
          ))}
        </div>
      </MotionConfig>,
    );

    for (const iconTone of iconTones) {
      expect(screen.getByRole("button", { name: `Expand ${iconTone}` })).toBeInTheDocument();
    }
  });

  it("reveals the body through the disclosure button and connects it for accessibility", async () => {
    const user = userEvent.setup({ delay: null });
    renderDisclosure();
    const header = screen.getByRole("button", { name: "Expand transcript item" });

    expect(header).toHaveAttribute("aria-controls");
    expect(screen.queryByText("Full transcript content")).not.toBeInTheDocument();

    await user.click(header);

    const body = getControlledBody(header);
    expect(header).toHaveAttribute("aria-expanded", "true");
    expect(body).toHaveAttribute("id", header.getAttribute("aria-controls"));
  });

  it("removes the closed body after its exit completes", async () => {
    renderDisclosure({ defaultExpanded: true });
    const disclosure = screen.getByRole("button", { name: "Collapse transcript item" });
    fireEvent.click(disclosure);
    expect(getControlledBody(disclosure)).toHaveAttribute("aria-hidden", "true");
    await act(async () => {
      await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
    });
    expect(screen.queryByText("Full transcript content")).not.toBeInTheDocument();
  });

  it("cancels pending body removal when the row is reopened", async () => {
    vi.useFakeTimers();
    const view = renderDisclosure({ defaultExpanded: true }, { skipAnimations: false });
    const openingAnimations = animationsWithin(view.container).map(async (animation) =>
      animation.finished.catch(ignoreExpectedAnimationCancellation),
    );

    fireEvent.click(screen.getByRole("button", { name: "Collapse transcript item" }));
    const closingAnimations = animationsWithin(view.container).map(async (animation) =>
      animation.finished.catch(ignoreExpectedAnimationCancellation),
    );
    fireEvent.click(screen.getByRole("button", { name: "Expand transcript item" }));
    act(() => {
      vi.advanceTimersByTime(140);
    });
    await Promise.all([...openingAnimations, ...closingAnimations]);

    expect(screen.getByText("Full transcript content")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Collapse transcript item" })).toHaveAttribute(
      "aria-expanded",
      "true",
    );
  });

  it("finishes an active opening when reduced motion changes without remounting the body", async () => {
    // The hook and duration helper read separate globals in Happy DOM.
    const windowMatchMedia = Object.getOwnPropertyDescriptor(window, "matchMedia");
    const globalMatchMedia = Object.getOwnPropertyDescriptor(globalThis, "matchMedia");
    const matchMedia = vi.fn((query: string) => ({
      matches: false,
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }));
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: matchMedia,
    });
    Object.defineProperty(globalThis, "matchMedia", {
      configurable: true,
      value: matchMedia,
    });
    const root = document.documentElement;
    const originalMotionFast = root.style.getPropertyValue("--motion-fast");
    const originalReducedMotion = root.dataset.reducedMotion;
    delete root.dataset.reducedMotion;
    // Keep normal motion enabled so the opening is still in flight after one frame.
    root.style.setProperty("--motion-fast", "140ms");
    const geometry = installAnimatedHeightGeometry(240);
    const disclosure = (reducedMotion: boolean) => (
      <>
        <style>
          {`.transcript-disclosure-shell [data-state="open"] {
            box-sizing: border-box;
            padding-top: 0px;
            padding-bottom: 0px;
          }`}
        </style>
        <ReducedMotionContext value={reducedMotion}>
          <MotionConfig skipAnimations={false}>
            <DisclosureFixture
              body={
                <div data-testid="disclosure-body">
                  <span>First detail line</span>
                  <span>Second detail line</span>
                </div>
              }
            />
          </MotionConfig>
        </ReducedMotionContext>
      </>
    );
    const view = render(disclosure(false));

    try {
      const disclosureButton = screen.getByRole("button", { name: "Expand transcript item" });
      fireEvent.click(disclosureButton);
      await act(async () => {
        await new Promise(requestAnimationFrame);
      });
      const body = screen.getByTestId("disclosure-body");
      const controlledBody = getControlledBody(
        screen.getByRole("button", { name: "Collapse transcript item" }),
      );
      expect(controlledBody.getBoundingClientRect().height).toBeLessThan(240);

      view.rerender(disclosure(true));
      await act(async () => {
        await new Promise(requestAnimationFrame);
      });

      expect(controlledBody.getBoundingClientRect().height).toBe(240);
      expect(body).toBeVisible();
      expect(screen.getByTestId("disclosure-body")).toBe(body);
    } finally {
      view.unmount();
      geometry.restore();
      if (originalMotionFast === "") root.style.removeProperty("--motion-fast");
      else root.style.setProperty("--motion-fast", originalMotionFast);
      if (originalReducedMotion === undefined) delete root.dataset.reducedMotion;
      else root.dataset.reducedMotion = originalReducedMotion;
      if (windowMatchMedia === undefined) Reflect.deleteProperty(window, "matchMedia");
      else Object.defineProperty(window, "matchMedia", windowMatchMedia);
      if (globalMatchMedia === undefined) Reflect.deleteProperty(globalThis, "matchMedia");
      else Object.defineProperty(globalThis, "matchMedia", globalMatchMedia);
    }
  });

  it("resets local expansion when a keyed visible row unmounts and mounts again", async () => {
    const user = userEvent.setup();
    const { rerender } = render(
      <MotionConfig skipAnimations>
        <RemountFixture mounted />
      </MotionConfig>,
    );

    await user.click(screen.getByRole("button", { name: "Expand transcript item" }));
    expect(screen.getByRole("button", { name: "Collapse transcript item" })).toBeInTheDocument();

    rerender(
      <MotionConfig skipAnimations>
        <RemountFixture mounted={false} />
      </MotionConfig>,
    );
    rerender(
      <MotionConfig skipAnimations>
        <RemountFixture mounted />
      </MotionConfig>,
    );

    expect(screen.getByRole("button", { name: "Expand transcript item" })).toHaveAttribute(
      "aria-expanded",
      "false",
    );
    expect(screen.queryByText("Full transcript content")).not.toBeInTheDocument();
  });

  it("removes the body immediately when reduced motion is requested", async () => {
    render(
      <ReducedMotionContext value={true}>
        <MotionConfig skipAnimations={false}>
          <DisclosureFixture body={<div data-testid="disclosure-body" />} defaultExpanded />
        </MotionConfig>
      </ReducedMotionContext>,
    );
    const user = userEvent.setup();

    await user.click(screen.getByRole("button", { name: "Collapse transcript item" }));
    expect(screen.queryByTestId("disclosure-body")).not.toBeInTheDocument();
  });

  it("renders the compact identity in both collapsed and expanded states", async () => {
    const user = userEvent.setup({ delay: null });
    renderDisclosure({ defaultExpanded: true, summary: "Stable compact identity" });

    expect(screen.getByText("Stable compact identity")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Collapse transcript item" }));
    expect(screen.getByText("Stable compact identity")).toBeInTheDocument();
  });
});

function animationsWithin(container: HTMLElement): Animation[] {
  return [container, ...container.querySelectorAll<HTMLElement>("*")].flatMap((element) =>
    element.getAnimations(),
  );
}

function ignoreExpectedAnimationCancellation(error: unknown): void {
  if (error instanceof DOMException && error.name === "AbortError") return;
  throw error;
}
