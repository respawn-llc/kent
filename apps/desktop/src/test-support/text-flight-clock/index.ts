import { vi } from "bun:test";

export function installTextFlightClock() {
  const animations = vi.spyOn(Element.prototype, "animate");
  const animate = animations.getMockImplementation();
  if (animate === undefined) throw new Error("Expected the original animate implementation.");
  vi.useFakeTimers();
  const start = Date.now();
  const clock = vi.spyOn(performance, "now").mockImplementation(() => Date.now() - start);
  animations.mockImplementation(function (this: Element, ...args: Parameters<Element["animate"]>) {
    const animation = animate.apply(this, args);
    if (animation.effect === null) throw new Error("Expected an animation effect.");
    const endTime = Number(animation.effect.getComputedTiming().endTime);
    if (!Number.isFinite(endTime)) throw new Error("Expected a finite animation end time.");
    // Happy DOM schedules WAAPI completion on a timer captured before Bun installs fake timers.
    animation.pause();
    const timer = setTimeout(() => {
      animation.finish();
    }, endTime);
    animation.addEventListener(
      "cancel",
      () => {
        clearTimeout(timer);
      },
      { once: true },
    );
    return animation;
  });
  return {
    async advance(ms: number) {
      vi.advanceTimersByTime(ms);
      await Promise.resolve();
    },
    restore() {
      animations.mockRestore();
      clock.mockRestore();
      vi.useRealTimers();
    },
  };
}
