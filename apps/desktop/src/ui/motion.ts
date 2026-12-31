import { useEffect, useState } from "react";
import { spring } from "motion/react";
import { prefersReducedMotion } from "@app/ui-kit";
export {
  prefersReducedMotion,
  useReducedMotion,
  useSystemReducedMotion,
  ReducedMotionContext,
} from "@app/ui-kit";

const motionFastVarName = "--motion-fast";
const fallbackMotionFastMs = 140;

export const quickSpring = spring({ keyframes: [0, 1], stiffness: 620, damping: 40, mass: 0.65 }).toString();

export const shimmerMotion = {
  durationVarName: "--motion-shimmer-duration",
  fallbackDurationMs: 1000,
  ease: "linear",
} as const;

export type OpacityExitPhase = "hidden" | "visible" | "exiting";

export function useOpacityExit(
  visible: boolean,
  {
    durationVarName = motionFastVarName,
    fallbackDurationMs = fallbackMotionFastMs,
  }: Readonly<{
    durationVarName?: string | undefined;
    fallbackDurationMs?: number | undefined;
  }> = {},
): OpacityExitPhase {
  const [phase, setPhase] = useState<OpacityExitPhase>(() => (visible ? "visible" : "hidden"));
  const [previousVisible, setPreviousVisible] = useState(visible);
  if (previousVisible !== visible) {
    setPreviousVisible(visible);
    setPhase(visible ? "visible" : prefersReducedMotion() ? "hidden" : "exiting");
  }
  useEffect(() => {
    if (phase !== "exiting") {
      return undefined;
    }
    const timer = window.setTimeout(
      () => {
        setPhase("hidden");
      },
      motionDurationFromCSSVar(durationVarName, fallbackDurationMs),
    );
    return () => {
      window.clearTimeout(timer);
    };
  }, [durationVarName, fallbackDurationMs, phase]);
  return phase;
}

export function motionDurationFromCSSVar(
  name: string,
  fallbackMs: number,
  reducedMotion = prefersReducedMotion(),
): number {
  if (reducedMotion) {
    return 0;
  }
  const raw = window.getComputedStyle(document.documentElement).getPropertyValue(name);
  return firstDurationMs(raw) ?? fallbackMs;
}

function firstDurationMs(value: string): number | null {
  const token =
    value
      .trim()
      .split(" ")
      .find((part) => part.length > 0) ?? "";
  if (token.endsWith("ms")) {
    const parsed = Number.parseFloat(token.slice(0, -2));
    return Number.isFinite(parsed) ? parsed : null;
  }
  if (token.endsWith("s")) {
    const parsed = Number.parseFloat(token.slice(0, -1));
    return Number.isFinite(parsed) ? parsed * 1000 : null;
  }
  return null;
}
